package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
	"github.com/sympozium-ai/sympozium/internal/controller/taskmodes"
)

func requireCondition(t *testing.T, conds []metav1.Condition, condType string, wantStatus metav1.ConditionStatus, wantReason string) *metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(conds, condType)
	if c == nil {
		t.Fatalf("missing condition %q in %+v", condType, conds)
	}
	if c.Status != wantStatus {
		t.Errorf("condition %q status = %q, want %q (reason=%q message=%q)", condType, c.Status, wantStatus, c.Reason, c.Message)
	}
	if c.Reason != wantReason {
		t.Errorf("condition %q reason = %q, want %q (message=%q)", condType, c.Reason, wantReason, c.Message)
	}
	if strings.TrimSpace(c.Message) == "" {
		t.Errorf("condition %q message is empty", condType)
	}
	return c
}

func newRunningHarnessFixture(name string, pod *corev1.Pod, job *batchv1.Job) (*sympoziumv1alpha1.AgentRun, *batchv1.Job, *corev1.Pod) {
	now := metav1.NewTime(time.Now().Add(-30 * time.Second))
	run := harnessModeRun(nil)
	run.Name = name
	run.Namespace = "default"
	run.Status.Phase = sympoziumv1alpha1.AgentRunPhaseRunning
	run.Status.StartedAt = &now
	run.Status.JobName = name
	run.Status.PodName = name + "-pod"
	run.Status.HarnessImageDigest = "sha256:" + strings.Repeat("a", 64)
	run.Status.HarnessRuntimeRef = "test-runtime"
	run.Status.HarnessContractVersion = taskmodes.HarnessContractVersion

	if job == nil {
		job = &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		}
	}
	if pod == nil {
		pod = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name + "-pod",
				Namespace: "default",
				Labels:    map[string]string{"sympozium.ai/agent-run": name},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "agent"}, {Name: "ipc-bridge"}},
			},
		}
	}
	return run, job, pod
}

func harnessAllowedAgent(run *sympoziumv1alpha1.AgentRun, policyName string) *sympoziumv1alpha1.Agent {
	agent := parityAgent()
	agent.Spec.PolicyRef = policyName
	agent.Spec.AuthRefs = []sympoziumv1alpha1.SecretRef{{
		Provider: run.Spec.Model.Provider,
		Secret:   run.Spec.Model.AuthSecretRef,
	}}
	return agent
}

func TestHarnessDiagnostics_PolicyDenied(t *testing.T) {
	t.Run("disabled-policy", func(t *testing.T) {
		agent := parityAgent()
		agent.Spec.PolicyRef = "disabled"
		policy := &sympoziumv1alpha1.SympoziumPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "disabled", Namespace: "default"},
		}
		run := harnessModeRun(nil)
		r := newAgentRunTestReconciler(t, run, agent, policy)

		if _, err := r.reconcilePending(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcilePending: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseFailed {
			t.Fatalf("phase = %q, want Failed", stored.Status.Phase)
		}
		c := requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonPolicyDenied)
		if !strings.Contains(c.Message, "SympoziumPolicy") {
			t.Errorf("message = %q, want policy recovery guidance", c.Message)
		}
	})

	t.Run("undeclared-model-credential-refusal", func(t *testing.T) {
		agent := parityAgent()
		agent.Spec.PolicyRef = "allow-harness"
		agent.Spec.AuthRefs = nil
		policy := policyWithRegistries("allow-harness", "ghcr.io/acme/")
		run := harnessModeRun(nil)
		r := newAgentRunTestReconciler(t, run, agent, policy)

		if _, err := r.reconcilePending(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcilePending: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		requireCondition(t, stored.Status.Conditions, conditionModelKeyAuthorized, metav1.ConditionFalse, string(RefusalModelKeyNotGranted))
		c := requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonPolicyDenied)
		if !strings.Contains(c.Message, "Agent.spec.authRefs") {
			t.Errorf("message = %q, want authRefs recovery guidance", c.Message)
		}
	})

	t.Run("lifecycle-rbac-isolation-refusal", func(t *testing.T) {
		policy := policyWithRegistries("allow-harness", "ghcr.io/acme/")
		rbac := []sympoziumv1alpha1.RBACRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}}
		run := harnessModeRun(nil)
		agent := harnessAllowedAgent(run, "allow-harness")
		agent.Spec.Agents.Default.Lifecycle = &sympoziumv1alpha1.LifecycleHooks{RBAC: rbac}
		run.Spec.Lifecycle = &sympoziumv1alpha1.LifecycleHooks{RBAC: rbac}
		r := newAgentRunTestReconciler(t, run, agent, policy)

		if _, err := r.reconcilePending(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcilePending: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if !strings.Contains(stored.Status.Error, "cannot be combined with lifecycle RBAC") {
			t.Fatalf("status.error = %q, want lifecycle RBAC isolation refusal", stored.Status.Error)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonPolicyDenied)
	})

	t.Run("remote-mcp-rejected-in-buildJob", func(t *testing.T) {
		policy := policyWithRegistries("allow-harness", "ghcr.io/acme/")
		run := harnessModeRun(nil)
		agent := harnessAllowedAgent(run, "allow-harness")
		agent.Spec.MCPServers = []sympoziumv1alpha1.MCPServerRef{{
			Name: "github-mcp", URL: "http://mcp-github:8080",
		}}
		r := newAgentRunTestReconciler(t, run, agent, policy)

		if _, err := r.reconcilePending(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcilePending: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseFailed {
			t.Fatalf("phase = %q, want Failed", stored.Status.Phase)
		}
		if !strings.Contains(stored.Status.Error, "remote MCP credentials") {
			t.Fatalf("status.error = %q, want remote MCP credentials rejection", stored.Status.Error)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonPolicyDenied)
	})
}

func TestHarnessDiagnostics_PreflightFailed(t *testing.T) {
	t.Run("missing-inherited-agentruntime", func(t *testing.T) {
		agent := parityAgent()
		agent.Spec.PolicyRef = "allow-harness"
		agent.Spec.RuntimeRef = "missing-runtime"
		policy := policyWithRegistries("allow-harness", "ghcr.io/acme/")
		run := parityRun()
		r := newAgentRunTestReconciler(t, run, agent, policy)

		if _, err := r.reconcilePending(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcilePending: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseFailed {
			t.Fatalf("phase = %q, want Failed", stored.Status.Phase)
		}
		c := requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonPreflightFailed)
		if !strings.Contains(c.Message, "AgentRuntime") {
			t.Errorf("message = %q, want AgentRuntime preflight guidance", c.Message)
		}
	})

	t.Run("unsupported-capability-in-buildJob", func(t *testing.T) {
		policy := policyWithRegistries("allow-harness", "ghcr.io/acme/")
		run := harnessModeRun(nil)
		agent := harnessAllowedAgent(run, "allow-harness")
		run.Spec.SystemPrompt = "strict reviewer"
		r := newAgentRunTestReconciler(t, run, agent, policy)

		if _, err := r.reconcilePending(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcilePending: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if !strings.Contains(stored.Status.Error, "does not support [persona]") {
			t.Fatalf("status.error = %q, want persona capability mismatch", stored.Status.Error)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonPreflightFailed)
	})

	t.Run("digest-changed-between-attempts", func(t *testing.T) {
		agent := parityAgent()
		agent.Spec.PolicyRef = "allow-harness"
		agent.Spec.RuntimeRef = "my-harness"
		policy := policyWithRegistries("allow-harness")
		runtime := runtimeSpec(runtimeTestImage, "resume")
		runtime.Name = "my-harness"
		runtime.Namespace = "default"
		runtime.Spec.ContractVersion = taskmodes.HarnessContractVersion
		runtime.Status.Conditions = []metav1.Condition{{
			Type: sympoziumv1alpha1.AgentRuntimeReadyCondition, Status: metav1.ConditionTrue, Reason: "Ready",
		}}
		run := parityRun()
		run.Status.JobName = run.Name
		run.Status.Attempt = 2
		run.Status.HarnessImageDigest = "sha256:" + strings.Repeat("b", 64)
		run.Status.HarnessCapabilities = []string{"resume"}
		r := newAgentRunTestReconciler(t, run, agent, policy, runtime)

		if _, err := r.reconcilePending(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcilePending: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonPreflightFailed)
	})

	t.Run("prerun-init-container-failed", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("preflight-init-run", nil, nil)
		job.Status.Failed = 1
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{
			Name: "prerun-check",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 2, Reason: "Error", Message: "preflight hook rejected repo state",
			}},
		}}
		r := newAgentRunTestReconciler(t, run, job, pod)

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonPreflightFailed)
	})
}

func TestHarnessDiagnostics_ImagePullAndRecovery(t *testing.T) {
	run, job, pod := newRunningHarnessFixture("img-pull-run", nil, nil)
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "agent",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
			Reason:  "ImagePullBackOff",
			Message: "Back-off pulling image ghcr.io/acme/my-harness@sha256:aaa",
		}},
	}}
	r := newAgentRunTestReconciler(t, run, job, pod)

	// 1. Running pod stuck in ImagePullBackOff surfaces ImagePullFailed immediately.
	if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
		t.Fatalf("reconcileRunning: %v", err)
	}
	var stored sympoziumv1alpha1.AgentRun
	if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseRunning {
		t.Fatalf("phase = %q, want Running while waiting on image pull", stored.Status.Phase)
	}
	c := requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonImagePullFailed)
	if !strings.Contains(c.Message, "imagePullSecrets") {
		t.Errorf("message = %q, want imagePullSecrets guidance", c.Message)
	}

	// 2. Once the agent container starts running, HarnessFailure transitions to False/Recovered.
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  "agent",
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
	if err := r.Client.Status().Update(context.Background(), pod); err != nil {
		t.Fatalf("update pod status: %v", err)
	}
	if _, err := r.reconcileRunning(context.Background(), logr.Discard(), &stored); err != nil {
		t.Fatalf("reconcileRunning recovery: %v", err)
	}
	if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
		t.Fatalf("get recovered run: %v", err)
	}
	requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionFalse, sympoziumv1alpha1.HarnessReasonRecovered)

	// 3. Timeout while stuck in ErrImagePull preserves ImagePullFailed as root cause.
	run2, job2, pod2 := newRunningHarnessFixture("img-pull-timeout-run", nil, nil)
	old := metav1.NewTime(time.Now().Add(-15 * time.Minute))
	run2.Status.StartedAt = &old
	pod2.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "agent",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
			Reason:  "ErrImagePull",
			Message: "manifest unknown",
		}},
	}}
	r2 := newAgentRunTestReconciler(t, run2, job2, pod2)
	if _, err := r2.reconcileRunning(context.Background(), logr.Discard(), run2); err != nil {
		t.Fatalf("reconcileRunning timeout: %v", err)
	}
	var stored2 sympoziumv1alpha1.AgentRun
	if err := r2.Client.Get(context.Background(), client.ObjectKeyFromObject(run2), &stored2); err != nil {
		t.Fatalf("get timed-out run: %v", err)
	}
	if stored2.Status.Phase != sympoziumv1alpha1.AgentRunPhaseFailed {
		t.Fatalf("phase = %q, want Failed", stored2.Status.Phase)
	}
	requireCondition(t, stored2.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonImagePullFailed)
}

func TestHarnessDiagnostics_AdapterStartupFailed(t *testing.T) {
	t.Run("create-container-config-error-while-running", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("startup-config-run", nil, nil)
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "agent",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason:  "CreateContainerConfigError",
				Message: "secret missing-key not found",
			}},
		}}
		r := newAgentRunTestReconciler(t, run, job, pod)

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		c := requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonAdapterStartupFailed)
		if !strings.Contains(c.Message, "UID 1000") {
			t.Errorf("message = %q, want adapter startup guidance", c.Message)
		}
	})

	t.Run("oom-killed-on-failed-job", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("startup-oom-run", nil, nil)
		job.Status.Failed = 1
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "agent",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 137, Reason: "OOMKilled",
			}},
		}}
		r := newAgentRunTestReconciler(t, run, job, pod)

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		c := requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonAdapterStartupFailed)
		if !strings.Contains(c.Message, "OOM-killed") || !strings.Contains(c.Message, "AgentRuntime.spec.resources") {
			t.Errorf("message = %q, want OOMKilled and resources guidance", c.Message)
		}
	})

	t.Run("oom-killed-while-printing-marker-is-not-masked-as-invalid-result", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("startup-oom-truncated-marker", nil, nil)
		job.Status.Failed = 1
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "agent",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 137, Reason: "OOMKilled",
			}},
		}}
		r := newAgentRunTestReconciler(t, run, job, pod)
		r.Clientset = &podLogs{
			Interface: kubefake.NewSimpleClientset(),
			byPod:     map[string]string{pod.Name: resultMarkerStart + `{"status":"success","response":"partial`},
		}

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		c := requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonAdapterStartupFailed)
		if !strings.Contains(c.Message, "OOM-killed") {
			t.Errorf("message = %q, want OOM-killed cause", c.Message)
		}
		if strings.Contains(stored.Status.Error, "invalid result") {
			t.Errorf("status.error = %q, must not blame invalid result when pod was OOM-killed", stored.Status.Error)
		}
	})

	t.Run("exit-137-without-oom-reason-does-not-claim-oom-killed", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("startup-sigkill-137", nil, nil)
		job.Status.Failed = 1
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "agent",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 137, Reason: "Error",
			}},
		}}
		r := newAgentRunTestReconciler(t, run, job, pod)
		r.Clientset = &podLogs{
			Interface: kubefake.NewSimpleClientset(),
			byPod:     map[string]string{pod.Name: resultMarkerStart + `{"status":"success","response":"cut off`},
		}

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		c := requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonAdapterStartupFailed)
		if !strings.Contains(c.Message, "exit code 137") {
			t.Errorf("message = %q, want exit code 137 detail", c.Message)
		}
		if strings.Contains(strings.ToLower(c.Message), "oom") {
			t.Errorf("message = %q, must not claim OOM when terminated reason is not OOMKilled", c.Message)
		}
	})
}

func TestHarnessDiagnostics_MCPInitializationFailed(t *testing.T) {
	t.Run("skill-tools-sidecar-crashloop-while-running", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("mcp-crash-run", nil, nil)
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{
			Name: skillToolsContainerName,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason:  "CrashLoopBackOff",
				Message: "failed to load sidecar-tools manifest",
			}},
		}}
		r := newAgentRunTestReconciler(t, run, job, pod)

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		c := requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonMCPInitFailed)
		if !strings.Contains(c.Message, "skill-tools") || !strings.Contains(c.Message, "MCP_CONFIG_PATH") {
			t.Errorf("message = %q, want MCP initialization guidance", c.Message)
		}
	})

	t.Run("skill-tools-unready-at-timeout", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("mcp-timeout-run", nil, nil)
		old := metav1.NewTime(time.Now().Add(-15 * time.Minute))
		run.Status.StartedAt = &old
		started := false
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{
			Name:    skillToolsContainerName,
			Started: &started,
			State:   corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}
		r := newAgentRunTestReconciler(t, run, job, pod)

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonMCPInitFailed)
	})

	t.Run("controller-reserved-sympozium-mcp-prefix", func(t *testing.T) {
		cond := classifyHarnessErrorCondition(`mcpServer "sympozium-custom" uses the reserved "sympozium" name prefix, which Sympozium uses for the servers it injects itself (e.g. "sympozium-skills"); rename it`)
		if cond.Reason != sympoziumv1alpha1.HarnessReasonMCPInitFailed {
			t.Fatalf("reason = %q, want %q", cond.Reason, sympoziumv1alpha1.HarnessReasonMCPInitFailed)
		}
	})
}

func TestHarnessDiagnostics_AdapterErrorFixedReason(t *testing.T) {
	cases := []struct {
		name     string
		exitZero bool
		errText  string
	}{
		{
			name:    "failed-job-mentioning-sympozium-skills",
			errText: "model error while reading sympozium-skills output at http://127.0.0.1:8771/",
		},
		{
			name:    "failed-job-mentioning-denied-by-policy",
			errText: "upstream provider returned 403: request denied by policy",
		},
		{
			name:     "exit-0-error-mentioning-contract-version",
			exitZero: true,
			errText:  "unsupported SYMPOZIUM_HARNESS_CONTRACT_VERSION v2",
		},
		{
			name:     "exit-0-error-mentioning-denied-by-policy",
			exitZero: true,
			errText:  "harness exited 1: tool output said denied by policy while calling sympozium-skills",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run, job, pod := newRunningHarnessFixture("adapter-err-"+tc.name, nil, nil)
			if tc.exitZero {
				job.Status.Succeeded = 1
			} else {
				job.Status.Failed = 1
			}
			r := newAgentRunTestReconciler(t, run, job, pod)
			r.Clientset = &podLogs{
				Interface: kubefake.NewSimpleClientset(),
				byPod: map[string]string{
					pod.Name: resultMarkerStart + `{"status":"error","error":` + `"` + tc.errText + `"` + `}` + resultMarkerEnd,
				},
			}

			if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
				t.Fatalf("reconcileRunning: %v", err)
			}
			var stored sympoziumv1alpha1.AgentRun
			if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
				t.Fatalf("get run: %v", err)
			}
			if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseFailed {
				t.Fatalf("phase = %q, want Failed", stored.Status.Phase)
			}
			if stored.Status.Error != tc.errText {
				t.Errorf("status.error = %q, want %q", stored.Status.Error, tc.errText)
			}
			requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonAdapterError)
		})
	}

	t.Run("lingering-sidecars-exit-0-error-uses-fixed-reason", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("sidecar-exit0-adapter-err", nil, nil)
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "k8s-ops"})
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: "agent", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
			{Name: "ipc-bridge", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			{Name: "k8s-ops", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
		}
		r := newAgentRunTestReconciler(t, run, job, pod)
		r.Clientset = &podLogs{
			Interface: kubefake.NewSimpleClientset(),
			byPod: map[string]string{
				pod.Name: resultMarkerStart + `{"status":"error","error":"denied by policy while calling sympozium-skills"}` + resultMarkerEnd,
			},
		}

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseFailed {
			t.Fatalf("phase = %q, want Failed", stored.Status.Phase)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonAdapterError)
	})
}

func TestHarnessDiagnostics_InvalidResult(t *testing.T) {
	cases := []struct {
		name string
		logs string
	}{
		{name: "missing-marker", logs: "adapter finished normally without marker\n"},
		{name: "unclosed-marker", logs: resultMarkerStart + `{"status":"success","response":"hi"}`},
		{name: "malformed-json", logs: resultMarkerStart + `{not-valid-json` + resultMarkerEnd},
		{name: "unrecognized-status", logs: resultMarkerStart + `{"status":"ok","response":"hi"}` + resultMarkerEnd},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run, job, pod := newRunningHarnessFixture("invalid-result-"+tc.name, nil, nil)
			job.Status.Succeeded = 1
			r := newAgentRunTestReconciler(t, run, job, pod)
			r.Clientset = &podLogs{
				Interface: kubefake.NewSimpleClientset(),
				byPod:     map[string]string{pod.Name: tc.logs},
			}

			if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
				t.Fatalf("reconcileRunning: %v", err)
			}
			var stored sympoziumv1alpha1.AgentRun
			if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
				t.Fatalf("get run: %v", err)
			}
			if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseFailed {
				t.Fatalf("phase = %q, want Failed when harness ignores result contract", stored.Status.Phase)
			}
			c := requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonInvalidResult)
			if !strings.Contains(c.Message, "__SYMPOZIUM_RESULT__") {
				t.Errorf("message = %q, want result-contract guidance", c.Message)
			}
		})
	}

	t.Run("failed-job-with-malformed-marker", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("failed-bad-marker", nil, nil)
		job.Status.Failed = 1
		r := newAgentRunTestReconciler(t, run, job, pod)
		r.Clientset = &podLogs{
			Interface: kubefake.NewSimpleClientset(),
			byPod:     map[string]string{pod.Name: resultMarkerStart + `{"status":"error"` + resultMarkerEnd},
		}

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonInvalidResult)
	})

	t.Run("exit-0-with-error-status-marker-fails", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("exit0-error-marker", nil, nil)
		job.Status.Succeeded = 1
		r := newAgentRunTestReconciler(t, run, job, pod)
		r.Clientset = &podLogs{
			Interface: kubefake.NewSimpleClientset(),
			byPod:     map[string]string{pod.Name: resultMarkerStart + `{"status":"error","error":"model call failed"}` + resultMarkerEnd},
		}

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseFailed {
			t.Fatalf("phase = %q, want Failed when adapter reports status=error", stored.Status.Phase)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonAdapterError)
	})

	t.Run("lingering-sidecars-exit0-missing-marker", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("sidecar-missing-marker", nil, nil)
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "k8s-ops"})
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: "agent", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
			{Name: "ipc-bridge", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			{Name: "k8s-ops", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
		}
		r := newAgentRunTestReconciler(t, run, job, pod)
		r.Clientset = &podLogs{
			Interface: kubefake.NewSimpleClientset(),
			byPod:     map[string]string{pod.Name: "plain stdout without marker"},
		}

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseFailed {
			t.Fatalf("phase = %q, want Failed", stored.Status.Phase)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonInvalidResult)
	})

	t.Run("postrun-preserves-invalid-result-category", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("postrun-invalid-result", nil, nil)
		run.Spec.Lifecycle = &sympoziumv1alpha1.LifecycleHooks{
			PostRun: []sympoziumv1alpha1.LifecycleHookContainer{{Name: "notify", Image: "busybox:1.36"}},
		}
		job.Status.Succeeded = 1
		r := newAgentRunTestReconciler(t, run, job, pod)
		r.Clientset = &podLogs{
			Interface: kubefake.NewSimpleClientset(),
			byPod:     map[string]string{pod.Name: "no marker printed"},
		}

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var mid sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &mid); err != nil {
			t.Fatalf("get mid run: %v", err)
		}
		if mid.Status.Phase != sympoziumv1alpha1.AgentRunPhasePostRunning || mid.Status.PostRunJobName == "" {
			t.Fatalf("mid phase=%q postRunJob=%q, want PostRunning", mid.Status.Phase, mid.Status.PostRunJobName)
		}
		requireCondition(t, mid.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonInvalidResult)

		var postJob batchv1.Job
		if err := r.Client.Get(context.Background(), client.ObjectKey{Namespace: mid.Namespace, Name: mid.Status.PostRunJobName}, &postJob); err != nil {
			t.Fatalf("get postRun Job: %v", err)
		}
		postJob.Status.Succeeded = 1
		if err := r.Client.Status().Update(context.Background(), &postJob); err != nil {
			t.Fatalf("update postRun Job: %v", err)
		}
		if _, err := r.reconcilePostRunning(context.Background(), logr.Discard(), &mid); err != nil {
			t.Fatalf("reconcilePostRunning: %v", err)
		}
		var final sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &final); err != nil {
			t.Fatalf("get final run: %v", err)
		}
		if final.Status.Phase != sympoziumv1alpha1.AgentRunPhaseFailed {
			t.Fatalf("final phase = %q, want Failed", final.Status.Phase)
		}
		requireCondition(t, final.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonInvalidResult)
	})
}

func TestHarnessDiagnostics_Timeout(t *testing.T) {
	t.Run("controller-watchdog-timeout", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("timeout-watchdog-run", nil, nil)
		old := metav1.NewTime(time.Now().Add(-15 * time.Minute))
		run.Status.StartedAt = &old
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:  "agent",
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}
		r := newAgentRunTestReconciler(t, run, job, pod)

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseFailed || stored.Status.Error != "timeout" {
			t.Fatalf("phase=%q error=%q, want Failed/timeout", stored.Status.Phase, stored.Status.Error)
		}
		c := requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonTimeout)
		if !strings.Contains(c.Message, "spec.timeout") {
			t.Errorf("message = %q, want spec.timeout guidance", c.Message)
		}
	})

	t.Run("job-deadline-exceeded", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("timeout-deadline-run", nil, nil)
		job.Status.Failed = 1
		job.Status.Conditions = []batchv1.JobCondition{{
			Type:   batchv1.JobFailed,
			Status: corev1.ConditionTrue,
			Reason: "DeadlineExceeded",
		}}
		r := newAgentRunTestReconciler(t, run, job, pod)

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonTimeout)
	})

	t.Run("job-deadline-exceeded-with-sigkill-137-and-truncated-marker", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("timeout-deadline-sigkill", nil, nil)
		job.Status.Failed = 1
		job.Status.Conditions = []batchv1.JobCondition{{
			Type:   batchv1.JobFailed,
			Status: corev1.ConditionTrue,
			Reason: "DeadlineExceeded",
		}}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "agent",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 137, Reason: "Error",
			}},
		}}
		r := newAgentRunTestReconciler(t, run, job, pod)
		r.Clientset = &podLogs{
			Interface: kubefake.NewSimpleClientset(),
			byPod:     map[string]string{pod.Name: resultMarkerStart + `{"status":"success","response":"cut`},
		}

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonTimeout)
	})
}

func TestHarnessDiagnostics_MetricsAvailability(t *testing.T) {
	t.Run("unavailable-metrics-sets-condition-false", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("metrics-absent-run", nil, nil)
		// Also include a prior transient startup failure to verify completion clears it.
		run.Status.Conditions = []metav1.Condition{{
			Type:               sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition,
			Status:             metav1.ConditionTrue,
			Reason:             sympoziumv1alpha1.HarnessReasonImagePullFailed,
			Message:            "transient pull error",
			LastTransitionTime: metav1.Now(),
		}}
		job.Status.Succeeded = 1
		r := newAgentRunTestReconciler(t, run, job, pod)
		r.Clientset = &podLogs{
			Interface: kubefake.NewSimpleClientset(),
			byPod:     map[string]string{pod.Name: resultMarkerStart + `{"status":"success","response":"done without metrics"}` + resultMarkerEnd},
		}

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseSucceeded {
			t.Fatalf("phase = %q, want Succeeded", stored.Status.Phase)
		}
		if stored.Status.TokenUsage != nil {
			t.Errorf("tokenUsage = %+v, want nil when adapter omitted metrics", stored.Status.TokenUsage)
		}
		c := requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessMetricsCondition, metav1.ConditionFalse, sympoziumv1alpha1.HarnessReasonMetricsUnavailable)
		if !strings.Contains(c.Message, "status.tokenUsage") {
			t.Errorf("message = %q, want tokenUsage guidance", c.Message)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition, metav1.ConditionFalse, sympoziumv1alpha1.HarnessReasonRecovered)
	})

	t.Run("reported-metrics-sets-condition-true", func(t *testing.T) {
		run, job, pod := newRunningHarnessFixture("metrics-present-run", nil, nil)
		job.Status.Succeeded = 1
		r := newAgentRunTestReconciler(t, run, job, pod)
		r.Clientset = &podLogs{
			Interface: kubefake.NewSimpleClientset(),
			byPod:     map[string]string{pod.Name: harnessResultLog(t, "done with metrics", 42)},
		}

		if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
			t.Fatalf("reconcileRunning: %v", err)
		}
		var stored sympoziumv1alpha1.AgentRun
		if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
			t.Fatalf("get run: %v", err)
		}
		if stored.Status.Phase != sympoziumv1alpha1.AgentRunPhaseSucceeded {
			t.Fatalf("phase = %q, want Succeeded", stored.Status.Phase)
		}
		if stored.Status.TokenUsage == nil || stored.Status.TokenUsage.TotalTokens != 42 {
			t.Fatalf("tokenUsage = %+v, want 42 total tokens", stored.Status.TokenUsage)
		}
		requireCondition(t, stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessMetricsCondition, metav1.ConditionTrue, sympoziumv1alpha1.HarnessReasonMetricsReported)
		if c := meta.FindStatusCondition(stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition); c != nil {
			t.Errorf("unexpected HarnessFailure condition on clean run: %+v", c)
		}
	})
}

func TestHarnessDiagnostics_NonHarnessRunsUnaffected(t *testing.T) {
	now := metav1.NewTime(time.Now().Add(-15 * time.Minute))
	run := parityRun()
	run.Name = "native-run-timeout"
	run.Status.Phase = sympoziumv1alpha1.AgentRunPhaseRunning
	run.Status.StartedAt = &now
	run.Status.JobName = run.Name
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: run.Name, Namespace: run.Namespace}}
	r := newAgentRunTestReconciler(t, run, job)

	if _, err := r.reconcileRunning(context.Background(), logr.Discard(), run); err != nil {
		t.Fatalf("reconcileRunning: %v", err)
	}
	var stored sympoziumv1alpha1.AgentRun
	if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(run), &stored); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if c := meta.FindStatusCondition(stored.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition); c != nil {
		t.Errorf("non-harness failed run should not carry HarnessFailure condition: %+v", c)
	}

	// Non-harness success without metrics also stays untouched.
	run2 := parityRun()
	run2.Name = "native-run-ok"
	run2.Status.Phase = sympoziumv1alpha1.AgentRunPhaseRunning
	run2.Status.JobName = run2.Name
	run2.Status.PodName = run2.Name + "-pod"
	job2 := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: run2.Name, Namespace: run2.Namespace},
		Status:     batchv1.JobStatus{Succeeded: 1},
	}
	r2 := newAgentRunTestReconciler(t, run2, job2)
	r2.Clientset = &podLogs{
		Interface: kubefake.NewSimpleClientset(),
		byPod:     map[string]string{run2.Status.PodName: "plain output"},
	}
	if _, err := r2.reconcileRunning(context.Background(), logr.Discard(), run2); err != nil {
		t.Fatalf("reconcileRunning native ok: %v", err)
	}
	var stored2 sympoziumv1alpha1.AgentRun
	if err := r2.Client.Get(context.Background(), client.ObjectKeyFromObject(run2), &stored2); err != nil {
		t.Fatalf("get native ok run: %v", err)
	}
	if stored2.Status.Phase != sympoziumv1alpha1.AgentRunPhaseSucceeded {
		t.Fatalf("native run phase = %q, want Succeeded", stored2.Status.Phase)
	}
	if c := meta.FindStatusCondition(stored2.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessMetricsCondition); c != nil {
		t.Errorf("non-harness run should not carry HarnessMetrics condition: %+v", c)
	}
}
