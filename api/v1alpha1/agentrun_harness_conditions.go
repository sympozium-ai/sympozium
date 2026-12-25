package v1alpha1

const (
	// AgentRunHarnessDiagnosticCondition surfaces a stable, harness-specific
	// failure category and recovery guidance on one-shot harness AgentRuns.
	// Status is True while a startup fault is observed or when the run fails
	// in harness mode, and False once a previously observed startup stall
	// recovers or completes.
	AgentRunHarnessDiagnosticCondition = "HarnessFailure"

	// AgentRunHarnessMetricsCondition reports whether a completed one-shot
	// harness AgentRun reported real token usage metrics. External adapters
	// omit metrics when unavailable rather than reporting zeros: Status is
	// False with Reason HarnessReasonMetricsUnavailable in that case, and True
	// with Reason HarnessReasonMetricsReported when token usage was recorded.
	AgentRunHarnessMetricsCondition = "HarnessMetrics"
)

// Stable condition reasons for one-shot harness AgentRun diagnostics.
const (
	// HarnessReasonPolicyDenied indicates admission/controller policy, model
	// credential, or isolation boundary refusal before workload creation.
	HarnessReasonPolicyDenied = "PolicyDenied"

	// HarnessReasonImagePullFailed indicates the adapter image could not be
	// pulled (ImagePullBackOff, ErrImagePull, InvalidImageName).
	HarnessReasonImagePullFailed = "ImagePullFailed"

	// HarnessReasonPreflightFailed indicates runtime resolution, contract,
	// capability, task-mode, or preRun validation failed before execution.
	HarnessReasonPreflightFailed = "PreflightFailed"

	// HarnessReasonAdapterStartupFailed indicates the adapter container failed
	// to start or exited abnormally without completing the result contract.
	HarnessReasonAdapterStartupFailed = "AdapterStartupFailed"

	// HarnessReasonAdapterError indicates the adapter ran and reported an error
	// through the result contract (status: "error") or its container logs.
	HarnessReasonAdapterError = "AdapterError"

	// HarnessReasonMCPInitFailed indicates the SkillPack MCP sidecar or
	// controller-managed MCP configuration failed to initialize.
	HarnessReasonMCPInitFailed = "MCPInitializationFailed"

	// HarnessReasonInvalidResult indicates the adapter finished without a valid
	// __SYMPOZIUM_RESULT__ JSON payload.
	HarnessReasonInvalidResult = "InvalidResult"

	// HarnessReasonTimeout indicates the one-shot harness run exceeded its
	// timeout or Job active deadline.
	HarnessReasonTimeout = "Timeout"

	// HarnessReasonMetricsUnavailable indicates the adapter completed without
	// reporting token usage metrics.
	HarnessReasonMetricsUnavailable = "MetricsUnavailable"

	// HarnessReasonMetricsReported indicates the adapter reported token usage
	// metrics on completion.
	HarnessReasonMetricsReported = "MetricsReported"

	// HarnessReasonRecovered indicates a previously observed startup stall
	// cleared and the adapter container is running or completed.
	HarnessReasonRecovered = "Recovered"
)
