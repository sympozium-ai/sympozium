package controller

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
	"github.com/sympozium-ai/sympozium/internal/controller/taskmodes"
)

// isHarnessDiagnosticRun reports whether an AgentRun targets one-shot harness
// execution, including before NormalizeHarnessTask resolves an AgentRuntime
// name into a concrete image reference.
func isHarnessDiagnosticRun(agentRun *sympoziumv1alpha1.AgentRun) bool {
	if agentRun == nil {
		return false
	}
	return harnessRun(agentRun) || (agentRun.Spec.Task != nil && agentRun.Spec.Task.GetMode() == taskmodes.Harness)
}

type resultParseStatus int

const (
	resultParseOK resultParseStatus = iota
	resultParseMissingMarker
	resultParseIncompleteMarker
	resultParseInvalidJSON
	resultParseInvalidStatus
)

type parsedAgentResult struct {
	result      string
	errMsg      string
	usage       *sympoziumv1alpha1.TokenUsage
	skipped     bool
	parseStatus resultParseStatus
	parseDetail string
}

func (p parsedAgentResult) hasBrokenMarker() bool {
	switch p.parseStatus {
	case resultParseIncompleteMarker, resultParseInvalidJSON, resultParseInvalidStatus:
		return true
	default:
		return false
	}
}

// harnessFailureCondition builds a stable one-shot harness diagnostic condition
// pairing a fixed reason with concise detail and actionable recovery guidance.
func harnessFailureCondition(reason, detail string) metav1.Condition {
	return metav1.Condition{
		Type:    sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: formatHarnessDiagnosticMessage(reason, detail),
	}
}

func harnessFailureConditionIfHarness(agentRun *sympoziumv1alpha1.AgentRun, reason, detail string) []metav1.Condition {
	if !isHarnessDiagnosticRun(agentRun) {
		return nil
	}
	return []metav1.Condition{harnessFailureCondition(reason, detail)}
}

func harnessMetricsCondition(usage *sympoziumv1alpha1.TokenUsage) metav1.Condition {
	if usage == nil {
		return metav1.Condition{
			Type:   sympoziumv1alpha1.AgentRunHarnessMetricsCondition,
			Status: metav1.ConditionFalse,
			Reason: sympoziumv1alpha1.HarnessReasonMetricsUnavailable,
			Message: "Adapter completed without reporting token usage metrics; " +
				"status.tokenUsage and cost estimation remain absent until the adapter emits real usage counts.",
		}
	}
	return metav1.Condition{
		Type:    sympoziumv1alpha1.AgentRunHarnessMetricsCondition,
		Status:  metav1.ConditionTrue,
		Reason:  sympoziumv1alpha1.HarnessReasonMetricsReported,
		Message: "Adapter reported token usage metrics.",
	}
}

func harnessRecoveryGuidance(reason string) string {
	switch reason {
	case sympoziumv1alpha1.HarnessReasonPolicyDenied:
		return "Check SympoziumPolicy (harnessPolicy.enabled, allowUnmetered, imagePolicy.allowedRegistries), Agent.spec.authRefs, and incompatible isolation or remote MCP settings."
	case sympoziumv1alpha1.HarnessReasonImagePullFailed:
		return "Verify that the digest-pinned adapter image exists for the node architecture and that spec.imagePullSecrets grants registry pull access."
	case sympoziumv1alpha1.HarnessReasonPreflightFailed:
		return "Fix the AgentRuntime or AgentRun spec (verify AgentRuntime is Ready with an @sha256: digest, declared capabilities, supported fields, and preRun hooks) and recreate the run."
	case sympoziumv1alpha1.HarnessReasonAdapterStartupFailed:
		return "Inspect the agent container logs and pod events; verify the image runs as non-root UID 1000 with readOnlyRootFilesystem, writes only under $HOME, /workspace, /ipc/output, or /tmp, has a valid ENTRYPOINT, and increase AgentRuntime.spec.resources if the container ran out of memory."
	case sympoziumv1alpha1.HarnessReasonAdapterError:
		return "Inspect AgentRun status.error and the agent container logs to diagnose the error reported by the adapter or underlying model."
	case sympoziumv1alpha1.HarnessReasonMCPInitFailed:
		return "Inspect the skill-tools init container logs and MCP_CONFIG_PATH (/config/mcp/mcp-servers.json); verify the mcp-bridge image is pullable and no mcpServers entry uses the reserved sympozium* prefix."
	case sympoziumv1alpha1.HarnessReasonInvalidResult:
		return "Update the adapter to emit valid JSON between __SYMPOZIUM_RESULT__ and __SYMPOZIUM_END__ (using a JSON encoder such as jq --arg) with status set to success, error, or skipped, and write $SYMPOZIUM_RESULT_PATH."
	case sympoziumv1alpha1.HarnessReasonTimeout:
		return "Inspect the agent container logs for stalled model or tool calls, or raise spec.timeout on the AgentRun or Agent.spec.runTimeout."
	default:
		return "Inspect the AgentRun status.error and pod logs to diagnose the adapter failure."
	}
}

func formatHarnessDiagnosticMessage(reason, detail string) string {
	detail = strings.TrimSpace(detail)
	guidance := harnessRecoveryGuidance(reason)
	if detail == "" {
		return guidance
	}
	if len(detail) > 512 {
		detail = detail[:509] + "..."
	}
	if strings.HasSuffix(detail, ".") {
		return detail + " " + guidance
	}
	return detail + ". " + guidance
}

// harnessAdapterErrorCondition records an error reported by the adapter itself
// (via a status:"error" result payload or container logs). Adapter output is
// untrusted and always maps to the single fixed HarnessReasonAdapterError
// category rather than letting arbitrary output select another reason.
func harnessAdapterErrorCondition(detail string) metav1.Condition {
	return harnessFailureCondition(sympoziumv1alpha1.HarnessReasonAdapterError, detail)
}

// classifyHarnessErrorCondition classifies a controller-written one-shot
// harness error message into one of the stable harness failure categories.
// Do not pass adapter-reported output here; use harnessAdapterErrorCondition.
func classifyHarnessErrorCondition(errMsg string) metav1.Condition {
	reason := classifyHarnessErrorReason(errMsg)
	return harnessFailureCondition(reason, errMsg)
}

func classifyHarnessErrorReason(errMsg string) string {
	lower := strings.ToLower(strings.TrimSpace(errMsg))
	switch {
	case lower == "":
		return sympoziumv1alpha1.HarnessReasonAdapterStartupFailed
	case isHarnessPolicyError(lower):
		return sympoziumv1alpha1.HarnessReasonPolicyDenied
	case isHarnessImagePullError(lower):
		return sympoziumv1alpha1.HarnessReasonImagePullFailed
	case isHarnessMCPError(lower):
		return sympoziumv1alpha1.HarnessReasonMCPInitFailed
	case isHarnessInvalidResultError(lower):
		return sympoziumv1alpha1.HarnessReasonInvalidResult
	case isHarnessTimeoutError(lower):
		return sympoziumv1alpha1.HarnessReasonTimeout
	case isHarnessPreflightError(lower):
		return sympoziumv1alpha1.HarnessReasonPreflightFailed
	default:
		return sympoziumv1alpha1.HarnessReasonAdapterStartupFailed
	}
}

func isHarnessPolicyError(lower string) bool {
	for _, needle := range []string{
		"policy validation failed",
		"harnesspolicy",
		"allowedregistries",
		"not from an allowed registry",
		"may not run unmetered",
		"disabled by policy",
		"model credential",
		"remote mcp credentials",
		"cannot be combined with lifecycle rbac",
		"host access, host networking",
		"token budget exceeded",
		"concurrency limit reached",
		"sub-agent depth",
		"modelmediation",
		"model mediation",
		"not declared in agent",
		"not allowed by origin",
		"secret is not granted",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isHarnessImagePullError(lower string) bool {
	for _, needle := range []string{
		"imagepullbackoff",
		"errimagepull",
		"invalidimagename",
		"failed to pull image",
		"image cannot be pulled",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isHarnessMCPError(lower string) bool {
	for _, needle := range []string{
		"creating mcp configmap",
		"creating sidecar tools configmap",
		"uses the reserved \"sympozium\" name prefix",
		"reserved \"sympozium\" name prefix",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isHarnessInvalidResultError(lower string) bool {
	for _, needle := range []string{
		"harness adapter exited 0 with",
		"harness adapter produced invalid result",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isHarnessTimeoutError(lower string) bool {
	return lower == "timeout" ||
		strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "timeout") ||
		strings.Contains(lower, "deadlineexceeded") ||
		strings.Contains(lower, "deadline exceeded")
}

func isHarnessPreflightError(lower string) bool {
	for _, needle := range []string{
		"runtime resolution failed",
		"agentruntime",
		"not found while resolving runtime",
		"digest-pinned",
		"must include a sha256 digest",
		"does not support [",
		"uses contract",
		"is session-only",
		"homesizelimit",
		"gate hook validation failed",
		"harness image changed between attempts",
		"task.parameters.args",
		"parameters.prompt",
		"parameters.image",
		"cannot be combined with",
		"unsupported task.mode",
		"dryrun",
		"canarymode",
		"mode: server",
		"preflight",
		"prerun",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isMCPContainerName(name string) bool {
	return name == skillToolsContainerName || name == "mcp-bridge"
}

// diagnoseHarnessPod inspects a one-shot harness pod's init and regular
// container statuses for actionable startup or runtime failures.
// When onTerminal is true (the run failed or timed out), an unready native
// skill-tools sidecar that never passed its startup probe is also diagnosed as
// MCPInitializationFailed; while still running, normal initial startup is not
// flagged until a concrete waiting/termination/restart fault appears.
func (r *AgentRunReconciler) diagnoseHarnessPod(ctx context.Context, agentRun *sympoziumv1alpha1.AgentRun, onTerminal bool) (*metav1.Condition, bool) {
	if agentRun == nil || agentRun.Status.PodName == "" {
		return nil, false
	}
	var pod corev1.Pod
	if err := r.Get(ctx, client.ObjectKey{Namespace: agentRun.Namespace, Name: agentRun.Status.PodName}, &pod); err != nil {
		return nil, false
	}
	return diagnoseHarnessPodStatus(&pod, onTerminal)
}

func diagnoseHarnessPodStatus(pod *corev1.Pod, onTerminal bool) (*metav1.Condition, bool) {
	if pod == nil {
		return nil, false
	}

	// 1. Inspect init containers (including the native skill-tools sidecar and preRun hooks).
	for _, cs := range pod.Status.InitContainerStatuses {
		if isMCPContainerName(cs.Name) {
			if cond := diagnoseMCPContainerStatus(cs, onTerminal); cond != nil {
				return cond, false
			}
			continue
		}
		if cs.State.Waiting != nil {
			switch cs.State.Waiting.Reason {
			case "ImagePullBackOff", "ErrImagePull", "InvalidImageName":
				cond := harnessFailureCondition(
					sympoziumv1alpha1.HarnessReasonImagePullFailed,
					fmt.Sprintf("init container %q image cannot be pulled: %s", cs.Name, firstNonEmpty(cs.State.Waiting.Message, cs.State.Waiting.Reason)),
				)
				return &cond, false
			case "CreateContainerConfigError", "CreateContainerError", "CrashLoopBackOff", "RunContainerError":
				cond := harnessFailureCondition(
					sympoziumv1alpha1.HarnessReasonPreflightFailed,
					fmt.Sprintf("init container %q failed during preflight (%s): %s", cs.Name, cs.State.Waiting.Reason, firstNonEmpty(cs.State.Waiting.Message, cs.State.Waiting.Reason)),
				)
				return &cond, false
			}
		}
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			cond := harnessFailureCondition(
				sympoziumv1alpha1.HarnessReasonPreflightFailed,
				fmt.Sprintf("init container %q exited with code %d (%s)", cs.Name, cs.State.Terminated.ExitCode, firstNonEmpty(cs.State.Terminated.Message, cs.State.Terminated.Reason)),
			)
			return &cond, false
		}
	}

	// 2. Inspect regular containers: MCP sidecars first, then the primary agent container.
	var agentRunning bool
	for _, cs := range pod.Status.ContainerStatuses {
		if isMCPContainerName(cs.Name) {
			if cond := diagnoseMCPContainerStatus(cs, onTerminal); cond != nil {
				return cond, false
			}
			continue
		}
		if cs.Name != "agent" {
			continue
		}
		if cs.State.Waiting != nil {
			switch cs.State.Waiting.Reason {
			case "ImagePullBackOff", "ErrImagePull", "InvalidImageName":
				cond := harnessFailureCondition(
					sympoziumv1alpha1.HarnessReasonImagePullFailed,
					fmt.Sprintf("adapter image cannot be pulled: %s", firstNonEmpty(cs.State.Waiting.Message, cs.State.Waiting.Reason)),
				)
				return &cond, false
			case "CrashLoopBackOff":
				cond := harnessFailureCondition(
					sympoziumv1alpha1.HarnessReasonAdapterStartupFailed,
					fmt.Sprintf("adapter container is crash-looping (%d restarts): %s", cs.RestartCount, firstNonEmpty(cs.State.Waiting.Message, cs.State.Waiting.Reason)),
				)
				return &cond, false
			case "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
				cond := harnessFailureCondition(
					sympoziumv1alpha1.HarnessReasonAdapterStartupFailed,
					fmt.Sprintf("adapter container cannot start (%s): %s", cs.State.Waiting.Reason, firstNonEmpty(cs.State.Waiting.Message, cs.State.Waiting.Reason)),
				)
				return &cond, false
			}
		}
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			term := cs.State.Terminated
			switch {
			case term.Reason == "OOMKilled":
				cond := harnessFailureCondition(
					sympoziumv1alpha1.HarnessReasonAdapterStartupFailed,
					fmt.Sprintf("adapter container was OOM-killed (exit code %d)", term.ExitCode),
				)
				return &cond, false
			case term.ExitCode == 137:
				detail := "adapter container was terminated with exit code 137 (SIGKILL)"
				if extra := firstNonEmpty(term.Message, term.Reason); extra != "" {
					detail = fmt.Sprintf("%s: %s", detail, extra)
				}
				cond := harnessFailureCondition(
					sympoziumv1alpha1.HarnessReasonAdapterStartupFailed,
					detail,
				)
				return &cond, false
			case term.Reason == "StartError" || term.Reason == "ContainerCannotRun" || term.ExitCode == 126 || term.ExitCode == 127:
				cond := harnessFailureCondition(
					sympoziumv1alpha1.HarnessReasonAdapterStartupFailed,
					fmt.Sprintf("adapter entrypoint failed to start (exit code %d: %s)", term.ExitCode, firstNonEmpty(term.Message, term.Reason)),
				)
				return &cond, false
			}
		}
		if cs.State.Running != nil {
			agentRunning = true
		}
	}

	return nil, agentRunning
}

func diagnoseMCPContainerStatus(cs corev1.ContainerStatus, onTerminal bool) *metav1.Condition {
	if cs.State.Waiting != nil {
		switch cs.State.Waiting.Reason {
		case "ImagePullBackOff", "ErrImagePull", "InvalidImageName",
			"CreateContainerConfigError", "CreateContainerError",
			"CrashLoopBackOff", "RunContainerError":
			cond := harnessFailureCondition(
				sympoziumv1alpha1.HarnessReasonMCPInitFailed,
				fmt.Sprintf("%s container failed to initialize (%s): %s", cs.Name, cs.State.Waiting.Reason, firstNonEmpty(cs.State.Waiting.Message, cs.State.Waiting.Reason)),
			)
			return &cond
		}
	}
	if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
		cond := harnessFailureCondition(
			sympoziumv1alpha1.HarnessReasonMCPInitFailed,
			fmt.Sprintf("%s container exited with code %d (%s)", cs.Name, cs.State.Terminated.ExitCode, firstNonEmpty(cs.State.Terminated.Message, cs.State.Terminated.Reason)),
		)
		return &cond
	}
	if cs.State.Running != nil && (cs.Started == nil || !*cs.Started) && (onTerminal || cs.RestartCount > 0) {
		cond := harnessFailureCondition(
			sympoziumv1alpha1.HarnessReasonMCPInitFailed,
			fmt.Sprintf("%s sidecar did not pass its readiness startup probe (%d restarts)", cs.Name, cs.RestartCount),
		)
		return &cond
	}
	return nil
}

func jobFailedByDeadline(job *batchv1.Job) bool {
	if job == nil {
		return false
	}
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue && c.Reason == "DeadlineExceeded" {
			return true
		}
	}
	return false
}

// diagnoseHarnessFailure chooses the most specific failure category for a
// failed one-shot harness run. Pod container states and Job deadlines are
// checked before broken result markers so crashes such as OOMKilled while
// printing a result are not masked as InvalidResult. Errors reported by the
// adapter itself always map to the fixed HarnessReasonAdapterError category.
func (r *AgentRunReconciler) diagnoseHarnessFailure(
	ctx context.Context,
	agentRun *sympoziumv1alpha1.AgentRun,
	job *batchv1.Job,
	parsed parsedAgentResult,
	logsRead bool,
	errMsg string,
) metav1.Condition {
	deadlineExceeded := jobFailedByDeadline(job)
	if podCond, _ := r.diagnoseHarnessPod(ctx, agentRun, true); podCond != nil {
		// When a Job hits activeDeadlineSeconds, kubelet terminates the pod
		// (often via SIGKILL / exit code 137). Preserve Timeout unless the pod
		// recorded a distinct fault such as ImagePullFailed or OOMKilled.
		if !deadlineExceeded || !strings.Contains(podCond.Message, "exit code 137 (SIGKILL)") {
			return *podCond
		}
	}
	if deadlineExceeded {
		return harnessFailureCondition(sympoziumv1alpha1.HarnessReasonTimeout, "Job exceeded its active deadline")
	}
	if logsRead && parsed.hasBrokenMarker() {
		return harnessFailureCondition(sympoziumv1alpha1.HarnessReasonInvalidResult, parsed.parseDetail)
	}
	if parsed.errMsg != "" {
		return harnessAdapterErrorCondition(parsed.errMsg)
	}
	if errMsg != "" && errMsg != "Job failed" {
		return classifyHarnessErrorCondition(errMsg)
	}
	detail := errMsg
	if logsRead && parsed.parseStatus == resultParseMissingMarker {
		detail = fmt.Sprintf("%s (%s)", errMsg, parsed.parseDetail)
	}
	return harnessFailureCondition(sympoziumv1alpha1.HarnessReasonAdapterStartupFailed, detail)
}

// syncHarnessRunningDiagnostic updates the non-terminal HarnessFailure
// condition while a one-shot harness pod is Running so operators can see image
// pull, MCP initialization, or container startup stalls immediately without
// waiting for spec.timeout to expire.
func (r *AgentRunReconciler) syncHarnessRunningDiagnostic(ctx context.Context, log logr.Logger, agentRun *sympoziumv1alpha1.AgentRun) {
	if !isHarnessDiagnosticRun(agentRun) || agentRun.Status.PodName == "" {
		return
	}
	podCond, agentRunning := r.diagnoseHarnessPod(ctx, agentRun, false)
	existing := meta.FindStatusCondition(agentRun.Status.Conditions, sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition)

	var desired *metav1.Condition
	switch {
	case podCond != nil:
		if existing != nil && existing.Status == podCond.Status && existing.Reason == podCond.Reason && existing.Message == podCond.Message {
			return
		}
		desired = podCond
	case agentRunning && existing != nil && existing.Status == metav1.ConditionTrue:
		recovered := metav1.Condition{
			Type:    sympoziumv1alpha1.AgentRunHarnessDiagnosticCondition,
			Status:  metav1.ConditionFalse,
			Reason:  sympoziumv1alpha1.HarnessReasonRecovered,
			Message: "Adapter container is running.",
		}
		desired = &recovered
	default:
		return
	}

	now := metav1.Now()
	if err := r.updateStatusWithRetry(ctx, agentRun, func(ar *sympoziumv1alpha1.AgentRun) {
		c := *desired
		c.LastTransitionTime = now
		c.ObservedGeneration = ar.Generation
		meta.SetStatusCondition(&ar.Status.Conditions, c)
	}); err != nil {
		log.V(1).Info("failed to update running harness diagnostic condition", "err", err)
	}
}

func hasConditionType(marks []metav1.Condition, condType string) bool {
	for _, m := range marks {
		if m.Type == condType {
			return true
		}
	}
	return false
}
