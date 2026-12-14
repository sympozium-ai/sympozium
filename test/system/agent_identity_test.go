//go:build system

package system_test

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
)

func perAgentTestAgent(ns, name string) *sympoziumv1alpha1.Agent {
	return &sympoziumv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: sympoziumv1alpha1.AgentSpec{
			Agents: sympoziumv1alpha1.AgentsSpec{Default: sympoziumv1alpha1.AgentConfig{Model: "test"}},
			Skills: []sympoziumv1alpha1.SkillRef{{SkillPackRef: "inspector"}},
			Identity: &sympoziumv1alpha1.AgentIdentitySpec{ServiceAccount: &sympoziumv1alpha1.AgentServiceAccountSpec{
				Mode:        sympoziumv1alpha1.ServiceAccountModePerAgent,
				Annotations: map[string]string{"azure.workload.identity/client-id": "client"},
			}},
		},
	}
}

func perAgentTestRun(ns, name, agent string) *sympoziumv1alpha1.AgentRun {
	return &sympoziumv1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: sympoziumv1alpha1.AgentRunSpec{
			AgentRef: agent,
			Task:     sympoziumv1alpha1.NewStringTask("say hello"),
			Model: sympoziumv1alpha1.ModelSpec{
				Provider: "lm-studio", BaseURL: "http://fake-lmstudio:1234/v1", Model: "test",
			},
		},
	}
}

// Against a real API server: runs of a PerAgent Agent share its account, which
// survives a run's deletion, and the Agent's deletion removes it together with
// the cluster-scoped RBAC no owner reference could garbage-collect.
func TestPerAgentServiceAccountLifecycle(t *testing.T) {
	ns := createTestNamespace(t)
	const agentName = "sys-peragent"
	const account = "sympozium-agent-" + agentName

	pack := &sympoziumv1alpha1.SkillPack{
		ObjectMeta: metav1.ObjectMeta{Name: "inspector", Namespace: ns},
		Spec: sympoziumv1alpha1.SkillPackSpec{
			Skills: []sympoziumv1alpha1.Skill{{Name: "inspector", Content: "inspect"}},
			Sidecar: &sympoziumv1alpha1.SkillSidecar{
				Image: "tools:latest",
				ClusterRBAC: []sympoziumv1alpha1.RBACRule{
					{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"list"}},
				},
			},
		},
	}
	if err := k8sClient.Create(testCtx, pack); err != nil {
		t.Fatalf("create SkillPack: %v", err)
	}
	agent := perAgentTestAgent(ns, agentName)
	if err := k8sClient.Create(testCtx, agent); err != nil {
		t.Fatalf("create Agent: %v", err)
	}
	for _, name := range []string{"run-a", "run-b"} {
		if err := k8sClient.Create(testCtx, perAgentTestRun(ns, name, agentName)); err != nil {
			t.Fatalf("create AgentRun %s: %v", name, err)
		}
	}

	for _, name := range []string{"run-a", "run-b"} {
		pollUntil(t, 20*time.Second, 200*time.Millisecond, func() bool {
			var run sympoziumv1alpha1.AgentRun
			return k8sClient.Get(testCtx, client.ObjectKey{Namespace: ns, Name: name}, &run) == nil &&
				run.Status.ServiceAccountName == account
		})
	}

	var sa corev1.ServiceAccount
	waitForObject(t, &sa, ns, account)
	if len(sa.OwnerReferences) != 1 || sa.OwnerReferences[0].Kind != "Agent" || sa.OwnerReferences[0].Name != agentName {
		t.Errorf("ServiceAccount owner = %#v, want the Agent", sa.OwnerReferences)
	}
	if sa.Annotations["azure.workload.identity/client-id"] != "client" {
		t.Errorf("annotations = %v", sa.Annotations)
	}

	// The Agent's cluster-scoped grant is bound to the shared account.
	var bindings rbacv1.ClusterRoleBindingList
	pollUntil(t, 10*time.Second, 200*time.Millisecond, func() bool {
		return k8sClient.List(testCtx, &bindings, client.MatchingLabels{"sympozium.ai/agent-identity": agentName, "sympozium.ai/agent-namespace": ns}) == nil &&
			len(bindings.Items) == 1
	})
	if s := bindings.Items[0].Subjects; len(s) != 1 || s[0].Name != account || s[0].Namespace != ns {
		t.Errorf("cluster binding subjects = %v, want only %s", s, account)
	}

	// Deleting one run leaves the account for the other.
	if err := k8sClient.Delete(testCtx, perAgentTestRun(ns, "run-a", agentName)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	assertExists(t, &corev1.ServiceAccount{}, ns, account)

	if err := k8sClient.Delete(testCtx, agent); err != nil {
		t.Fatal(err)
	}
	pollUntil(t, 20*time.Second, 200*time.Millisecond, func() bool {
		err := k8sClient.Get(testCtx, client.ObjectKey{Namespace: ns, Name: account}, &corev1.ServiceAccount{})
		var left rbacv1.ClusterRoleBindingList
		_ = k8sClient.List(testCtx, &left, client.MatchingLabels{"sympozium.ai/agent-identity": agentName, "sympozium.ai/agent-namespace": ns})
		return apierrors.IsNotFound(err) && len(left.Items) == 0
	})
}

// The CRD refuses annotations for an account the controller does not manage.
func TestAgentIdentityAnnotationsNeedPerAgent(t *testing.T) {
	ns := createTestNamespace(t)
	agent := perAgentTestAgent(ns, "sys-annotated")
	agent.Spec.Identity.ServiceAccount.Mode = sympoziumv1alpha1.ServiceAccountModePerRun

	if err := k8sClient.Create(testCtx, agent); err == nil {
		t.Fatal("annotations accepted on a PerRun Agent")
	}
	agent.Spec.Identity.ServiceAccount.Mode = sympoziumv1alpha1.ServiceAccountModePerAgent
	if err := k8sClient.Create(testCtx, agent); err != nil {
		t.Fatalf("annotations refused on a PerAgent Agent: %v", err)
	}
}
