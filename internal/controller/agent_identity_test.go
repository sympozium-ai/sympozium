package controller

import (
	"context"
	stderrors "errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
		name := agentRBACName("skill", "inspector", agent.Name)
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
	if len(roles.Items) != 2 || !names[agentRBACName("skill", "inspector", "docs")] || !names[agentRBACName("lifecycle", "docs")] || names["sympozium-lifecycle-run"] {
		t.Fatalf("roles = %v, want the Agent's skill and lifecycle Roles and no per-run one", names)
	}

	clusterName := agentRBACName("cluster-skill", "default", "docs", "inspector")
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
	if err := r.Get(ctx, types.NamespacedName{Name: agentRBACName("skill", "inspector", "docs"), Namespace: "default"}, &rbacv1.Role{}); !errors.IsNotFound(err) {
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
		ObjectMeta: metav1.ObjectMeta{Name: agentRBACName("skill", "inspector", "docs"), Namespace: "default"},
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
