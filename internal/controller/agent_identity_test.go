package controller

import (
	"context"
	stderrors "errors"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
	"github.com/sympozium-ai/sympozium/internal/orchestrator"
)

func perAgentAgent(name string, annotations map[string]string) *sympoziumv1alpha1.Agent {
	return &sympoziumv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name)},
		Spec: sympoziumv1alpha1.AgentSpec{
			Agents: sympoziumv1alpha1.AgentsSpec{Default: sympoziumv1alpha1.AgentConfig{Model: "m"}},
			Identity: &sympoziumv1alpha1.AgentIdentitySpec{ServiceAccount: &sympoziumv1alpha1.AgentServiceAccountSpec{
				Mode: sympoziumv1alpha1.ServiceAccountModePerAgent, Annotations: annotations,
			}},
		},
	}
}

func perRunAgent(name string) *sympoziumv1alpha1.Agent {
	a := perAgentAgent(name, nil)
	a.Spec.Identity = nil
	return a
}

func identityRun(name, agent string) *sympoziumv1alpha1.AgentRun {
	run := newTestRun()
	run.Name = name
	run.UID = types.UID("uid-" + name)
	run.Spec.AgentRef = agent
	return run
}

func getServiceAccount(t *testing.T, r *AgentRunReconciler, name string) *corev1.ServiceAccount {
	t.Helper()
	var sa corev1.ServiceAccount
	if err := r.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, &sa); err != nil {
		t.Fatalf("get ServiceAccount %s: %v", name, err)
	}
	return &sa
}

func ensureAccount(t *testing.T, r *AgentRunReconciler, runs ...*sympoziumv1alpha1.AgentRun) {
	t.Helper()
	for _, run := range runs {
		if err := r.ensureAgentServiceAccount(context.Background(), run); err != nil {
			t.Fatalf("ensure service account for %s: %v", run.Name, err)
		}
	}
}

func rbacSkillPack(name string, rbac, clusterRBAC []sympoziumv1alpha1.RBACRule) *sympoziumv1alpha1.SkillPack {
	return &sympoziumv1alpha1.SkillPack{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: sympoziumv1alpha1.SkillPackSpec{Sidecar: &sympoziumv1alpha1.SkillSidecar{
			Image: "tools:latest", RBAC: rbac, ClusterRBAC: clusterRBAC,
		}},
	}
}

var (
	podsAndSecrets = sympoziumv1alpha1.RBACRule{APIGroups: []string{""}, Resources: []string{"pods", "secrets"}, Verbs: []string{"get"}}
	podsOnly       = sympoziumv1alpha1.RBACRule{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}
)

func TestPerAgentRunsAndSubagentsShareTheAgentsServiceAccount(t *testing.T) {
	agent := perAgentAgent("docs", map[string]string{"azure.workload.identity/client-id": "agent-client"})
	other := perAgentAgent("other", nil)
	template := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name: legacyAgentServiceAccountName, Namespace: "default",
		Annotations: map[string]string{"azure.workload.identity/client-id": "template-client", "team": "platform"},
	}}
	parent := identityRun("parent", "docs")
	second := identityRun("second", "docs")
	foreign := identityRun("foreign", "other")
	r := newAgentRunTestReconciler(t, agent, other, template, parent, second, foreign)

	// A spawn_subagents child, created the way the spawn router creates it.
	spawner := orchestrator.Spawner{Client: r.Client, Log: r.Log}
	spawned, err := spawner.Spawn(context.Background(), orchestrator.SpawnRequest{
		ParentRunName: "parent", InstanceName: "docs", Namespace: "default", Task: "scan a repo", ChildIndex: 1,
	})
	if err != nil {
		t.Fatalf("spawn sub-agent: %v", err)
	}
	child := &sympoziumv1alpha1.AgentRun{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: spawned.RunName, Namespace: "default"}, child); err != nil {
		t.Fatal(err)
	}

	ensureAccount(t, r, parent, child, second, foreign)

	const want = "sympozium-agent-docs"
	for _, run := range []*sympoziumv1alpha1.AgentRun{parent, child, second} {
		if got := agentRunServiceAccountName(run); got != want {
			t.Errorf("run %s uses %q, want the Agent's %q", run.Name, got, want)
		}
	}
	if got := agentRunServiceAccountName(foreign); got != "sympozium-agent-other" {
		t.Errorf("run of another Agent uses %q, want its own Agent's account", got)
	}

	sa := getServiceAccount(t, r, want)
	if len(sa.OwnerReferences) != 1 || sa.OwnerReferences[0].UID != agent.UID || sa.OwnerReferences[0].Kind != "Agent" {
		t.Errorf("owner = %#v, want the Agent", sa.OwnerReferences)
	}
	if sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken {
		t.Error("shared account must not automount a token")
	}
	if sa.Annotations["azure.workload.identity/client-id"] != "agent-client" || sa.Annotations["team"] != "platform" {
		t.Errorf("annotations = %v, want the Agent's to win over the template's, which still apply", sa.Annotations)
	}

	// Deleting one run leaves the shared account for the others.
	if err := r.Delete(context.Background(), parent); err != nil {
		t.Fatal(err)
	}
	getServiceAccount(t, r, want)
	if agentRunServiceAccountName(second) != want {
		t.Error("another run lost the shared account")
	}
}

func TestDelegatedRunUsesItsTargetAgentsIdentityNeverTheDelegators(t *testing.T) {
	lead := perAgentAgent("lead", nil)
	perRunTarget := perRunAgent("worker")
	perAgentTarget := perAgentAgent("reviewer", nil)
	pack := &sympoziumv1alpha1.Ensemble{
		ObjectMeta: metav1.ObjectMeta{Name: "team", Namespace: "default"},
		Spec: sympoziumv1alpha1.EnsembleSpec{
			AgentConfigs: []sympoziumv1alpha1.AgentConfigSpec{{Name: "lead"}, {Name: "worker"}, {Name: "reviewer"}},
			Relationships: []sympoziumv1alpha1.AgentConfigRelationship{
				{Source: "lead", Target: "worker", Type: "delegation"},
				{Source: "lead", Target: "reviewer", Type: "delegation"},
			},
		},
		Status: sympoziumv1alpha1.EnsembleStatus{InstalledAgentConfigs: []sympoziumv1alpha1.InstalledAgentConfig{
			{Name: "lead", InstanceName: "lead"}, {Name: "worker", InstanceName: "worker"}, {Name: "reviewer", InstanceName: "reviewer"},
		}},
	}
	r := newAgentRunTestReconciler(t, lead, perRunTarget, perAgentTarget, pack)
	spawner := orchestrator.Spawner{Client: r.Client, Log: r.Log}

	// A delegate_to_persona child, created the way the spawn router creates it:
	// its agentRef is the target persona's Agent, not the delegator's.
	delegate := func(target string, index int) *sympoziumv1alpha1.AgentRun {
		t.Helper()
		spawned, err := spawner.Spawn(context.Background(), orchestrator.SpawnRequest{
			ParentRunName: "lead-run", InstanceName: "lead", Namespace: "default", Task: "review it",
			PackName: "team", TargetPersona: target, ChildIndex: index,
		})
		if err != nil {
			t.Fatalf("delegate to %s: %v", target, err)
		}
		child := &sympoziumv1alpha1.AgentRun{}
		if err := r.Get(context.Background(), types.NamespacedName{Name: spawned.RunName, Namespace: "default"}, child); err != nil {
			t.Fatal(err)
		}
		return child
	}
	toWorker, toReviewer := delegate("worker", 1), delegate("reviewer", 2)

	ensureAccount(t, r, toWorker, toReviewer)

	if got := agentRunServiceAccountName(toWorker); got != runServiceAccountName(restrictedRunAccountPrefix, toWorker) {
		t.Errorf("child of a PerRun target uses %q, want its own per-run account", got)
	}
	if got, want := agentRunServiceAccountName(toReviewer), "sympozium-agent-reviewer"; got != want {
		t.Errorf("child of a PerAgent target uses %q, want the target's account %q", got, want)
	}
	var sa corev1.ServiceAccount
	err := r.Get(context.Background(), types.NamespacedName{Name: "sympozium-agent-lead", Namespace: "default"}, &sa)
	if !errors.IsNotFound(err) {
		t.Errorf("the delegating Agent's account was created for its delegates' sake: %v", err)
	}
}

func TestPerAgentAccountClassFollowsSecretAccessPolicy(t *testing.T) {
	trusting := &sympoziumv1alpha1.SympoziumPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "trusting", Namespace: "default"},
		Spec:       sympoziumv1alpha1.SympoziumPolicySpec{SkillPolicy: &sympoziumv1alpha1.SkillPolicySpec{AllowSecretAccess: true}},
	}
	restricted := perAgentAgent("restricted", nil)
	trusted := perAgentAgent("trusted", nil)
	trusted.Spec.PolicyRef = "trusting"
	for _, a := range []*sympoziumv1alpha1.Agent{restricted, trusted} {
		a.Spec.Skills = []sympoziumv1alpha1.SkillRef{{SkillPackRef: "inspector"}}
	}
	pack := rbacSkillPack("inspector", []sympoziumv1alpha1.RBACRule{podsAndSecrets}, nil)
	restrictedRun, trustedRun := identityRun("r1", "restricted"), identityRun("r2", "trusted")
	r := newAgentRunTestReconciler(t, trusting, restricted, trusted, pack, restrictedRun, trustedRun)

	ensureAccount(t, r, restrictedRun, trustedRun)

	if got := agentRunServiceAccountName(restrictedRun); got != "sympozium-agent-restricted" {
		t.Errorf("restricted account = %q", got)
	}
	if got := agentRunServiceAccountName(trustedRun); got != "sympozium-trusted-agent-trusted" {
		t.Errorf("trusted account = %q", got)
	}
	for agent, wantResources := range map[*sympoziumv1alpha1.Agent][]string{
		restricted: {"pods"},
		trusted:    {"pods", "secrets"},
	} {
		var role rbacv1.Role
		name := agentRBACName(agent == trusted, "skill", "inspector", agent.Name)
		if err := r.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, &role); err != nil {
			t.Fatalf("get Role for %s: %v", agent.Name, err)
		}
		if len(role.Rules) != 1 || len(role.Rules[0].Resources) != len(wantResources) {
			t.Errorf("%s Role resources = %v, want %v", agent.Name, role.Rules, wantResources)
		}
		var binding rbacv1.RoleBinding
		if err := r.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, &binding); err != nil {
			t.Fatalf("get RoleBinding for %s: %v", agent.Name, err)
		}
		if want := agentServiceAccountName(agent, agent == trusted); len(binding.Subjects) != 1 || binding.Subjects[0].Name != want {
			t.Errorf("%s binding subjects = %v, want only %s", agent.Name, binding.Subjects, want)
		}
	}

	// A policy change after a run chose its account must not move that run to
	// the other class.
	var stored sympoziumv1alpha1.Agent
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(restricted), &stored); err != nil {
		t.Fatal(err)
	}
	stored.Spec.PolicyRef = "trusting"
	if err := r.Update(context.Background(), &stored); err != nil {
		t.Fatal(err)
	}
	var refusal *identityRefusal
	if err := r.ensureAgentServiceAccount(context.Background(), restrictedRun); !stderrors.As(err, &refusal) {
		t.Fatalf("run kept its restricted account after its Agent became trusted: %v", err)
	}
}

func TestPerAgentRefusesToAdoptAnExistingServiceAccount(t *testing.T) {
	agent := perAgentAgent("docs", nil)
	for name, owner := range map[string][]metav1.OwnerReference{
		"unowned":          nil,
		"owned by another": {{APIVersion: "sympozium.ai/v1alpha1", Kind: "Agent", Name: "docs", UID: "someone-else", Controller: boolPtr(true)}},
	} {
		t.Run(name, func(t *testing.T) {
			squatter := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
				Name: "sympozium-agent-docs", Namespace: "default", OwnerReferences: owner,
				Annotations: map[string]string{"azure.workload.identity/client-id": "attacker"},
			}}
			run := identityRun("run", "docs")
			r := newAgentRunTestReconciler(t, agent, squatter, run)

			err := r.ensureAgentServiceAccount(context.Background(), run)
			var refusal *identityRefusal
			if !stderrors.As(err, &refusal) {
				t.Fatalf("err = %v, want a refusal to adopt", err)
			}
			if got := getServiceAccount(t, r, "sympozium-agent-docs"); got.Annotations["azure.workload.identity/client-id"] != "attacker" || len(got.OwnerReferences) != len(owner) {
				t.Errorf("existing account was modified: %#v", got.ObjectMeta)
			}

			if err := r.failOnIdentityRefusal(context.Background(), run, err); err != nil {
				t.Fatal(err)
			}
			var stored sympoziumv1alpha1.AgentRun
			if err := r.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
				t.Fatal(err)
			}
			if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseFailed {
				t.Errorf("phase = %q, want Failed", stored.Status.Phase)
			}
		})
	}
}

func TestPerAgentRBACBelongsToTheAgentAndIsPruned(t *testing.T) {
	agent := perAgentAgent("docs", nil)
	agent.Spec.Skills = []sympoziumv1alpha1.SkillRef{{SkillPackRef: "inspector"}}
	agent.Spec.Agents.Default.Lifecycle = &sympoziumv1alpha1.LifecycleHooks{RBAC: []sympoziumv1alpha1.RBACRule{
		{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}},
	}}
	pack := rbacSkillPack("inspector", []sympoziumv1alpha1.RBACRule{podsOnly}, []sympoziumv1alpha1.RBACRule{
		{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"list"}},
	})
	run := identityRun("run", "docs")
	run.Spec.Lifecycle = agent.Spec.Agents.Default.Lifecycle.DeepCopy()
	r := newAgentRunTestReconciler(t, agent, pack, run)
	ctx := context.Background()

	ensureAccount(t, r, run)
	// Run-level RBAC is not created for a shared account.
	if err := r.ensureLifecycleRBAC(ctx, r.Log, run); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureSkillRBAC(ctx, r.Log, run, nil); err != nil {
		t.Fatal(err)
	}

	var roles rbacv1.RoleList
	if err := r.List(ctx, &roles, client.InNamespace("default")); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, role := range roles.Items {
		names[role.Name] = true
		if len(role.OwnerReferences) != 1 || role.OwnerReferences[0].UID != agent.UID {
			t.Errorf("Role %s owner = %#v, want the Agent", role.Name, role.OwnerReferences)
		}
	}
	if len(roles.Items) != 2 || !names[agentRBACName(false, "skill", "inspector", "docs")] || !names[agentRBACName(false, "lifecycle", "docs")] || names["sympozium-lifecycle-run"] {
		t.Fatalf("roles = %v, want the Agent's skill and lifecycle Roles and no per-run one", names)
	}

	clusterName := agentRBACName(false, "cluster-skill", "default", "docs", "inspector")
	var clusterBinding rbacv1.ClusterRoleBinding
	if err := r.Get(ctx, types.NamespacedName{Name: clusterName}, &clusterBinding); err != nil {
		t.Fatalf("get ClusterRoleBinding: %v", err)
	}
	if clusterBinding.Annotations[annotationAgentUID] != string(agent.UID) || clusterBinding.Subjects[0].Name != "sympozium-agent-docs" {
		t.Errorf("cluster binding = %#v", clusterBinding.ObjectMeta)
	}

	// Dropping the skill revokes what it granted.
	var stored sympoziumv1alpha1.Agent
	if err := r.Get(ctx, client.ObjectKeyFromObject(agent), &stored); err != nil {
		t.Fatal(err)
	}
	stored.Spec.Skills = nil
	if err := r.Update(ctx, &stored); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureAgentIdentityForRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterName}, &rbacv1.ClusterRole{}); !errors.IsNotFound(err) {
		t.Errorf("ClusterRole for a dropped skill remains: %v", err)
	}
	if err := r.Get(ctx, types.NamespacedName{Name: agentRBACName(false, "skill", "inspector", "docs"), Namespace: "default"}, &rbacv1.Role{}); !errors.IsNotFound(err) {
		t.Errorf("Role for a dropped skill remains: %v", err)
	}

	// Removing the identity takes the cluster-scoped objects with it.
	if err := r.Get(ctx, client.ObjectKeyFromObject(agent), &stored); err != nil {
		t.Fatal(err)
	}
	stored.Spec.Skills = []sympoziumv1alpha1.SkillRef{{SkillPackRef: "inspector"}}
	if err := r.Update(ctx, &stored); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureAgentIdentityForRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if owns, err := hasAgentIdentity(ctx, r.Client, &stored); err != nil || !owns {
		t.Fatalf("hasAgentIdentity = %v, %v before cleanup, want true", owns, err)
	}
	if err := cleanupAgentIdentity(ctx, r.Client, &stored); err != nil {
		t.Fatal(err)
	}
	if owns, err := hasAgentIdentity(ctx, r.Client, &stored); err != nil || owns {
		t.Errorf("hasAgentIdentity = %v, %v after cleanup, want false", owns, err)
	}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterName}, &rbacv1.ClusterRoleBinding{}); !errors.IsNotFound(err) {
		t.Errorf("ClusterRoleBinding remains after cleanup: %v", err)
	}
	if err := r.Get(ctx, types.NamespacedName{Name: "sympozium-agent-docs", Namespace: "default"}, &corev1.ServiceAccount{}); !errors.IsNotFound(err) {
		t.Errorf("ServiceAccount remains after cleanup: %v", err)
	}
}

func TestPerAgentDoesNotOverwriteAnotherOwnersRBAC(t *testing.T) {
	agent := perAgentAgent("docs", nil)
	agent.Spec.Skills = []sympoziumv1alpha1.SkillRef{{SkillPackRef: "inspector"}}
	pack := rbacSkillPack("inspector", []sympoziumv1alpha1.RBACRule{podsOnly}, nil)
	squatter := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: agentRBACName(false, "skill", "inspector", "docs"), Namespace: "default"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"*"}}},
	}
	run := identityRun("run", "docs")
	r := newAgentRunTestReconciler(t, agent, pack, squatter, run)

	var refusal *identityRefusal
	if err := r.ensureAgentServiceAccount(context.Background(), run); !stderrors.As(err, &refusal) {
		t.Fatalf("err = %v, want a refusal to adopt the Role", err)
	}
}

func TestPerAgentRefusesRunOnlyRBAC(t *testing.T) {
	agent := perAgentAgent("docs", nil)
	run := identityRun("canary", "docs")
	run.Spec.CanaryMode = true
	r := newAgentRunTestReconciler(t, agent, run)

	var refusal *identityRefusal
	if err := r.ensureAgentServiceAccount(context.Background(), run); !stderrors.As(err, &refusal) {
		t.Fatalf("canary run on a shared account: %v", err)
	}
	if err := r.ensureCanaryRBAC(context.Background(), run); !stderrors.As(err, &refusal) {
		t.Fatalf("canary RBAC for a shared account: %v", err)
	}
	if err := r.Get(context.Background(), types.NamespacedName{Name: "sympozium-canary-canary"}, &rbacv1.ClusterRoleBinding{}); !errors.IsNotFound(err) {
		t.Errorf("canary binding was created for a shared account: %v", err)
	}
}

func TestPerAgentAccountNamesCannotCollideWithRunAccounts(t *testing.T) {
	agent := perRunAgent("x")
	// A run named like an Agent, or the reverse, still lands on its own prefix.
	run := identityRun("agent-x", "x")
	if got := runServiceAccountName(restrictedRunAccountPrefix, run); isAgentServiceAccountName(got) {
		t.Errorf("run account %q reads as an Agent account", got)
	}
	if got := runServiceAccountName(trustedRunAccountPrefix, run); isAgentServiceAccountName(got) {
		t.Errorf("trusted run account %q reads as an Agent account", got)
	}
	if agentServiceAccountName(agent, false) == agentServiceAccountName(agent, true) {
		t.Error("restricted and trusted accounts share a name")
	}
}

func trustingPolicy() *sympoziumv1alpha1.SympoziumPolicy {
	return &sympoziumv1alpha1.SympoziumPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "trusting", Namespace: "default"},
		Spec:       sympoziumv1alpha1.SympoziumPolicySpec{SkillPolicy: &sympoziumv1alpha1.SkillPolicySpec{AllowSecretAccess: true}},
	}
}

func setRunPhase(t *testing.T, r *AgentRunReconciler, run *sympoziumv1alpha1.AgentRun, phase sympoziumv1alpha1.AgentRunPhase) {
	t.Helper()
	run.Status.Phase = phase
	if err := r.Status().Update(context.Background(), run); err != nil {
		t.Fatalf("set phase of %s: %v", run.Name, err)
	}
}

// A policy change moves the Agent to the other class's account. The two never
// share a Role, the account the Agent left loses its RBAC at once, and it is
// removed when the last run on it has finished.
func TestPolicyChangeKeepsTheTrustClassesApart(t *testing.T) {
	agent := perAgentAgent("docs", nil)
	agent.Spec.Skills = []sympoziumv1alpha1.SkillRef{{SkillPackRef: "inspector"}}
	pack := rbacSkillPack("inspector", []sympoziumv1alpha1.RBACRule{podsAndSecrets}, nil)
	live := identityRun("live", "docs")
	r := newAgentRunTestReconciler(t, trustingPolicy(), agent, pack, live)
	ctx := context.Background()
	const restricted, trusted = "sympozium-agent-docs", "sympozium-trusted-agent-docs"

	ensureAccount(t, r, live)
	setRunPhase(t, r, live, sympoziumv1alpha1.AgentRunPhaseRunning)

	var stored sympoziumv1alpha1.Agent
	if err := r.Get(ctx, client.ObjectKeyFromObject(agent), &stored); err != nil {
		t.Fatal(err)
	}
	stored.Spec.PolicyRef = "trusting"
	if err := r.Update(ctx, &stored); err != nil {
		t.Fatal(err)
	}
	if err := r.agentIdentity().reconcile(ctx, &stored, true); err != nil {
		t.Fatal(err)
	}

	var roles rbacv1.RoleList
	if err := r.List(ctx, &roles, client.InNamespace("default")); err != nil {
		t.Fatal(err)
	}
	if len(roles.Items) != 1 || roles.Items[0].Name != agentRBACName(true, "skill", "inspector", "docs") || !slices.Contains(roles.Items[0].Rules[0].Resources, "secrets") {
		t.Fatalf("roles = %#v, want only the trusted class's, with Secret access", roles.Items)
	}
	var bindings rbacv1.RoleBindingList
	if err := r.List(ctx, &bindings, client.InNamespace("default")); err != nil {
		t.Fatal(err)
	}
	if len(bindings.Items) != 1 || len(bindings.Items[0].Subjects) != 1 || bindings.Items[0].Subjects[0].Name != trusted {
		t.Fatalf("bindings = %#v, want one, for the trusted account only", bindings.Items)
	}

	// The live run's pod still runs as the restricted account.
	getServiceAccount(t, r, restricted)

	setRunPhase(t, r, live, sympoziumv1alpha1.AgentRunPhaseSucceeded)
	if err := r.agentIdentity().reconcile(ctx, &stored, true); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, types.NamespacedName{Name: restricted, Namespace: "default"}, &corev1.ServiceAccount{}); !errors.IsNotFound(err) {
		t.Errorf("the restricted account outlived its last run: %v", err)
	}
	getServiceAccount(t, r, trusted)
}

// Withdrawing Secret access strips the trusted account even when the Agent
// cannot be given a restricted one.
func TestWithdrawnSecretAccessIsRevokedEvenWhenTheRestrictedClassIsRefused(t *testing.T) {
	agent := perAgentAgent("docs", nil)
	agent.Spec.PolicyRef = "trusting"
	agent.Spec.Skills = []sympoziumv1alpha1.SkillRef{{SkillPackRef: "admin"}}
	everything := sympoziumv1alpha1.RBACRule{APIGroups: []string{""}, Resources: []string{"*"}, Verbs: []string{"get"}}
	r := newAgentRunTestReconciler(t, trustingPolicy(), agent, rbacSkillPack("admin", []sympoziumv1alpha1.RBACRule{everything}, nil))
	ctx := context.Background()

	if err := r.agentIdentity().reconcile(ctx, agent, true); err != nil {
		t.Fatal(err)
	}
	name := types.NamespacedName{Name: agentRBACName(true, "skill", "admin", "docs"), Namespace: "default"}
	if err := r.Get(ctx, name, &rbacv1.RoleBinding{}); err != nil {
		t.Fatalf("trusted binding: %v", err)
	}

	var refusal *identityRefusal
	if err := r.agentIdentity().reconcile(ctx, agent, false); !stderrors.As(err, &refusal) {
		t.Fatalf("err = %v, want the restricted class to refuse a rule over every core resource", err)
	}
	if err := r.Get(ctx, name, &rbacv1.RoleBinding{}); !errors.IsNotFound(err) {
		t.Errorf("the trusted account kept its binding: %v", err)
	}
	if err := r.Get(ctx, name, &rbacv1.Role{}); !errors.IsNotFound(err) {
		t.Errorf("the trusted Role remains: %v", err)
	}
}

// The Agent controller keeps the shared account's RBAC in step with the Agent,
// without waiting for a run to start.
func TestAgentControllerReconcilesTheSharedIdentityWithoutARun(t *testing.T) {
	agent := perAgentAgent("docs", nil)
	agent.Spec.Skills = []sympoziumv1alpha1.SkillRef{{SkillPackRef: "inspector"}}
	pack := rbacSkillPack("inspector", []sympoziumv1alpha1.RBACRule{podsOnly}, nil)
	scheme := newAgentRunTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(agent, pack).WithStatusSubresource(&sympoziumv1alpha1.Agent{}).Build()
	r := &AgentReconciler{Client: cl, Scheme: scheme, Log: logr.Discard()}
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(agent)}
	role := types.NamespacedName{Name: agentRBACName(false, "skill", "inspector", "docs"), Namespace: "default"}

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, types.NamespacedName{Name: "sympozium-agent-docs", Namespace: "default"}, &corev1.ServiceAccount{}); err != nil {
		t.Fatalf("shared account: %v", err)
	}
	if err := cl.Get(ctx, role, &rbacv1.RoleBinding{}); err != nil {
		t.Fatalf("skill binding: %v", err)
	}

	var stored sympoziumv1alpha1.Agent
	if err := cl.Get(ctx, req.NamespacedName, &stored); err != nil {
		t.Fatal(err)
	}
	stored.Spec.Skills = nil
	if err := cl.Update(ctx, &stored); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, role, &rbacv1.RoleBinding{}); !errors.IsNotFound(err) {
		t.Errorf("binding for a dropped skill remains: %v", err)
	}
}

// A server-mode run is failed on a refusal like any other run, not requeued.
func TestServerModeRunFailsOnAnIdentityRefusal(t *testing.T) {
	agent := perAgentAgent("docs", nil)
	squatter := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "sympozium-agent-docs", Namespace: "default"}}
	run := identityRun("server", "docs")
	run.Spec.Mode = "server"
	r := newAgentRunTestReconciler(t, agent, squatter, run)

	if _, err := r.reconcilePendingServer(context.Background(), r.Log, run, nil); err != nil {
		t.Fatalf("err = %v, want the run failed rather than retried", err)
	}
	var stored sympoziumv1alpha1.AgentRun
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseFailed {
		t.Errorf("phase = %q, want Failed", stored.Status.Phase)
	}
}

// Deleting a namespace can remove the shared account before the Agent's
// finalizer runs. The cluster-scoped RBAC, which garbage collection cannot
// reach, still goes with the Agent.
func TestAgentDeletionRemovesClusterRBACWhenTheAccountIsAlreadyGone(t *testing.T) {
	agent := perAgentAgent("docs", nil)
	agent.Spec.Skills = []sympoziumv1alpha1.SkillRef{{SkillPackRef: "inspector"}}
	pack := rbacSkillPack("inspector", nil, []sympoziumv1alpha1.RBACRule{podsOnly})
	scheme := newAgentRunTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(agent, pack).WithStatusSubresource(&sympoziumv1alpha1.Agent{}).Build()
	r := &AgentReconciler{Client: cl, Scheme: scheme, Log: logr.Discard()}
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(agent)}
	clusterName := types.NamespacedName{Name: agentRBACName(false, "cluster-skill", "default", "docs", "inspector")}

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, clusterName, &rbacv1.ClusterRoleBinding{}); err != nil {
		t.Fatalf("cluster binding: %v", err)
	}

	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "sympozium-agent-docs", Namespace: "default"}}
	if err := cl.Delete(ctx, account); err != nil {
		t.Fatalf("delete the shared account: %v", err)
	}
	var stored sympoziumv1alpha1.Agent
	if err := cl.Get(ctx, req.NamespacedName, &stored); err != nil {
		t.Fatal(err)
	}
	if err := cl.Delete(ctx, &stored); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}

	if err := cl.Get(ctx, clusterName, &rbacv1.ClusterRole{}); !errors.IsNotFound(err) {
		t.Errorf("ClusterRole outlived the Agent: %v", err)
	}
	if err := cl.Get(ctx, clusterName, &rbacv1.ClusterRoleBinding{}); !errors.IsNotFound(err) {
		t.Errorf("ClusterRoleBinding outlived the Agent: %v", err)
	}
	if err := cl.Get(ctx, req.NamespacedName, &sympoziumv1alpha1.Agent{}); !errors.IsNotFound(err) {
		t.Errorf("the Agent's finalizer was not released: %v", err)
	}
}

var everyCoreResource = sympoziumv1alpha1.RBACRule{APIGroups: []string{""}, Resources: []string{"*"}, Verbs: []string{"get"}}

// A skill the restricted class refuses does not keep a dropped skill's grant
// bound, and does not cost the skills listed after it theirs.
func TestARefusedSkillDoesNotBlockThePruneOfADroppedSkill(t *testing.T) {
	agent := perAgentAgent("docs", nil)
	agent.Spec.Skills = []sympoziumv1alpha1.SkillRef{{SkillPackRef: "inspector"}, {SkillPackRef: "reader"}}
	r := newAgentRunTestReconciler(t, agent,
		rbacSkillPack("inspector", []sympoziumv1alpha1.RBACRule{podsOnly}, []sympoziumv1alpha1.RBACRule{podsOnly}),
		rbacSkillPack("admin", []sympoziumv1alpha1.RBACRule{everyCoreResource}, nil),
		rbacSkillPack("reader", []sympoziumv1alpha1.RBACRule{podsOnly}, nil),
	)
	ctx := context.Background()
	dropped := types.NamespacedName{Name: agentRBACName(false, "skill", "inspector", "docs"), Namespace: "default"}
	droppedCluster := types.NamespacedName{Name: agentRBACName(false, "cluster-skill", "default", "docs", "inspector")}
	kept := types.NamespacedName{Name: agentRBACName(false, "skill", "reader", "docs"), Namespace: "default"}

	if err := r.agentIdentity().reconcile(ctx, agent, false); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, dropped, &rbacv1.RoleBinding{}); err != nil {
		t.Fatalf("binding of the first skill: %v", err)
	}

	agent.Spec.Skills = []sympoziumv1alpha1.SkillRef{{SkillPackRef: "admin"}, {SkillPackRef: "reader"}}
	var refusal *identityRefusal
	if err := r.agentIdentity().reconcile(ctx, agent, false); !stderrors.As(err, &refusal) {
		t.Fatalf("err = %v, want the restricted class to refuse a rule over every core resource", err)
	}
	if err := r.Get(ctx, dropped, &rbacv1.RoleBinding{}); !errors.IsNotFound(err) {
		t.Errorf("the dropped skill's binding remains: %v", err)
	}
	if err := r.Get(ctx, dropped, &rbacv1.Role{}); !errors.IsNotFound(err) {
		t.Errorf("the dropped skill's Role remains: %v", err)
	}
	if err := r.Get(ctx, droppedCluster, &rbacv1.ClusterRoleBinding{}); !errors.IsNotFound(err) {
		t.Errorf("the dropped skill's ClusterRoleBinding remains: %v", err)
	}
	if err := r.Get(ctx, kept, &rbacv1.RoleBinding{}); err != nil {
		t.Errorf("a skill the Agent still lists lost its binding: %v", err)
	}
}

// A SkillPack that starts asking for more than the restricted class can hold
// loses the grant it had: those rules are no longer what it declares.
func TestASkillThatBecomesRefusedLosesItsEarlierGrant(t *testing.T) {
	agent := perAgentAgent("docs", nil)
	agent.Spec.Skills = []sympoziumv1alpha1.SkillRef{{SkillPackRef: "inspector"}}
	pack := rbacSkillPack("inspector", []sympoziumv1alpha1.RBACRule{podsOnly}, nil)
	r := newAgentRunTestReconciler(t, agent, pack)
	ctx := context.Background()
	name := types.NamespacedName{Name: agentRBACName(false, "skill", "inspector", "docs"), Namespace: "default"}

	if err := r.agentIdentity().reconcile(ctx, agent, false); err != nil {
		t.Fatal(err)
	}
	var stored sympoziumv1alpha1.SkillPack
	if err := r.Get(ctx, client.ObjectKeyFromObject(pack), &stored); err != nil {
		t.Fatal(err)
	}
	stored.Spec.Sidecar.RBAC = []sympoziumv1alpha1.RBACRule{everyCoreResource}
	if err := r.Update(ctx, &stored); err != nil {
		t.Fatal(err)
	}

	var refusal *identityRefusal
	if err := r.agentIdentity().reconcile(ctx, agent, false); !stderrors.As(err, &refusal) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if err := r.Get(ctx, name, &rbacv1.RoleBinding{}); !errors.IsNotFound(err) {
		t.Errorf("the skill kept the binding for rules it no longer declares: %v", err)
	}
}

// A binding names an account, not its owner. When the Agent's account is
// deleted and someone else creates one of the same name, that account must not
// hold the Agent's RBAC.
func TestAnAccountTheAgentDoesNotOwnLosesTheAgentsRBAC(t *testing.T) {
	agent := perAgentAgent("docs", nil)
	agent.Spec.Skills = []sympoziumv1alpha1.SkillRef{{SkillPackRef: "inspector"}}
	pack := rbacSkillPack("inspector", []sympoziumv1alpha1.RBACRule{podsOnly}, []sympoziumv1alpha1.RBACRule{podsOnly})
	r := newAgentRunTestReconciler(t, agent, pack)
	ctx := context.Background()
	const account = "sympozium-agent-docs"
	binding := types.NamespacedName{Name: agentRBACName(false, "skill", "inspector", "docs"), Namespace: "default"}
	clusterBinding := types.NamespacedName{Name: agentRBACName(false, "cluster-skill", "default", "docs", "inspector")}

	if err := r.agentIdentity().reconcile(ctx, agent, false); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, binding, &rbacv1.RoleBinding{}); err != nil {
		t.Fatalf("binding: %v", err)
	}

	if err := r.Delete(ctx, getServiceAccount(t, r, account)); err != nil {
		t.Fatal(err)
	}
	squatter := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: account, Namespace: "default"}}
	if err := r.Create(ctx, squatter); err != nil {
		t.Fatal(err)
	}

	var refusal *identityRefusal
	if err := r.agentIdentity().reconcile(ctx, agent, false); !stderrors.As(err, &refusal) {
		t.Fatalf("err = %v, want a refusal to adopt the account", err)
	}
	if err := r.Get(ctx, binding, &rbacv1.RoleBinding{}); !errors.IsNotFound(err) {
		t.Errorf("the Agent's RoleBinding still names an account it does not own: %v", err)
	}
	if err := r.Get(ctx, clusterBinding, &rbacv1.ClusterRoleBinding{}); !errors.IsNotFound(err) {
		t.Errorf("the Agent's ClusterRoleBinding still names an account it does not own: %v", err)
	}
	if got := getServiceAccount(t, r, account); len(got.OwnerReferences) != 0 {
		t.Errorf("the other account was taken over: %#v", got.OwnerReferences)
	}
}
