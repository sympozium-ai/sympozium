package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
	"github.com/sympozium-ai/sympozium/internal/modelgateway"
	"github.com/sympozium-ai/sympozium/internal/modelkey"
)

const (
	defaultModelConnectionProbeTimeout    = 5 * time.Second
	defaultModelConnectionRecheckInterval = 5 * time.Minute
	defaultModelConnectionRetryInterval   = 1 * time.Minute

	maxModelConnectionProbeBodyBytes = 1 << 20 // 1 MiB
	maxDiscoveredModelsStatus        = 128
	maxReportedMissingModels         = 5
	maxConditionMessageLen           = 512

	anthropicAPIVersion      = "2023-06-01"
	anthropicModelsPageLimit = "1000"
)

// ModelConnectionReconciler validates ModelConnection resources and records
// Reachable, Compatible, and Ready conditions on status so misconfigured
// provider endpoints, credentials, or model names surface in kubectl and the
// API/console before a run fails.
type ModelConnectionReconciler struct {
	client.Client
	// APIReader bypasses the watch cache when reading Secrets so newly created
	// or updated credentials are observed immediately without caching all
	// cluster Secrets. Falls back to Client when nil.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Log       logr.Logger

	// AllowPrivateOrigins lists operator-approved exact private origins
	// (scheme://host[:port], lowercased without trailing slash) that the
	// reconciler may probe, mirroring SYMPOZIUM_PRIVATE_ORIGINS /
	// modelGateway.privateOrigins.
	AllowPrivateOrigins map[string]bool

	// ProbeTimeout bounds a single provider probe request (default 5s).
	ProbeTimeout time.Duration
	// RecheckInterval controls periodic re-verification of ready connections
	// (default 5m).
	RecheckInterval time.Duration
	// RetryInterval controls periodic retries for unreachable or failing
	// connections (default 1m).
	RetryInterval time.Duration

	// Now returns the current time for LastCheckedTime; defaults to time.Now.
	Now func() time.Time
	// NewHTTPClient builds the probe HTTP client; defaults to
	// modelgateway.ClientForEndpoint.
	NewHTTPClient func(endpoint string, allowPrivate bool, timeout time.Duration) (*http.Client, error)
}

// ParsePrivateOriginsEnv parses SYMPOZIUM_PRIVATE_ORIGINS (a JSON string array
// or comma-separated list of exact origins) into a normalized lookup map.
func ParsePrivateOriginsEnv(raw string) map[string]bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var origins []string
	if strings.HasPrefix(raw, "[") {
		if err := json.Unmarshal([]byte(raw), &origins); err != nil {
			return nil
		}
	} else {
		origins = strings.Split(raw, ",")
	}
	out := make(map[string]bool, len(origins))
	for _, o := range origins {
		o = normalizeOriginKey(o)
		if o != "" {
			out[o] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeOriginKey(origin string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(origin), "/"))
}

// +kubebuilder:rbac:groups=sympozium.ai,resources=modelconnections,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=sympozium.ai,resources=modelconnections/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get

type modelConnectionOutcome struct {
	ready          metav1.Condition
	reachable      metav1.Condition
	compatible     metav1.Condition
	discovered     []string
	requeue        time.Duration
	preserveStatus bool
}

func (r *ModelConnectionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithValues("modelconnection", req.NamespacedName)

	var connection sympoziumv1alpha1.ModelConnection
	if err := r.Get(ctx, req.NamespacedName, &connection); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if connection.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}

	outcome, err := r.evaluate(ctx, &connection)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.updateStatus(ctx, &connection, outcome); err != nil {
		return ctrl.Result{}, err
	}

	if outcome.preserveStatus {
		log.V(1).Info("ModelConnection probe rate-limited; preserving previous status")
	} else if outcome.ready.Status != metav1.ConditionTrue {
		log.V(1).Info("ModelConnection validation did not pass", "reason", outcome.ready.Reason, "message", outcome.ready.Message)
	}
	if outcome.requeue > 0 {
		return ctrl.Result{RequeueAfter: outcome.requeue}, nil
	}
	return ctrl.Result{}, nil
}

func (r *ModelConnectionReconciler) evaluate(ctx context.Context, connection *sympoziumv1alpha1.ModelConnection) (modelConnectionOutcome, error) {
	spec := connection.Spec
	if spec.Disabled {
		msg := "connection is disabled via spec.disabled"
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "Disabled", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionUnknown, "Disabled", msg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "Disabled", msg),
		}, nil
	}

	if err := spec.Validate(); err != nil {
		msg := truncateMessage(err.Error())
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "InvalidSpec", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionFalse, "InvalidSpec", msg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionFalse, "InvalidSpec", msg),
		}, nil
	}

	origin, err := sympoziumv1alpha1.ModelEndpointOriginInsecure(spec.Endpoint, spec.AllowInsecure)
	if err != nil {
		msg := truncateMessage(err.Error())
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "InvalidSpec", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionFalse, "InvalidSpec", msg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionFalse, "InvalidSpec", msg),
		}, nil
	}

	// Never transmit a Kubernetes Secret over plain HTTP, matching modelconnection.Resolve.
	if spec.SecretRef != "" && !strings.HasPrefix(strings.ToLower(origin), "https://") {
		msg := "a Secret-backed model connection requires an HTTPS endpoint"
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "InvalidSpec", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionFalse, "InvalidSpec", msg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionFalse, "InvalidSpec", msg),
		}, nil
	}

	var credential []byte
	if spec.SecretRef != "" {
		cred, failure, err := r.resolveCredential(ctx, connection.Namespace, spec, origin)
		if err != nil {
			return modelConnectionOutcome{}, err
		}
		if failure != nil {
			return *failure, nil
		}
		credential = cred
	}

	probeURL, err := modelConnectionProbeURL(spec)
	if err != nil {
		msg := truncateMessage(err.Error())
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "InvalidSpec", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionFalse, "InvalidSpec", msg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionFalse, "InvalidSpec", msg),
		}, nil
	}

	hasPriorReady := meta.FindStatusCondition(connection.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition) != nil
	return r.probeEndpoint(ctx, spec, origin, probeURL, credential, hasPriorReady), nil
}

func (r *ModelConnectionReconciler) resolveCredential(
	ctx context.Context,
	namespace string,
	spec sympoziumv1alpha1.ModelConnectionSpec,
	origin string,
) ([]byte, *modelConnectionOutcome, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var secret corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: spec.SecretRef}, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			msg := fmt.Sprintf("referenced Secret %q not found in namespace %q", spec.SecretRef, namespace)
			out := modelConnectionOutcome{
				ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "SecretNotFound", msg),
				reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionUnknown, "SecretNotFound", msg),
				compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "SecretNotFound", msg),
				requeue:    r.retryInterval(),
			}
			return nil, &out, nil
		}
		return nil, nil, err
	}

	secretKey := spec.CredentialSecretKey()
	credential := secret.Data[secretKey]
	if secret.DeletionTimestamp != nil || len(credential) == 0 {
		msg := fmt.Sprintf("Secret %q is deleting or missing non-empty key %q", spec.SecretRef, secretKey)
		out := modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "SecretKeyMissing", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionUnknown, "SecretKeyMissing", msg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "SecretKeyMissing", msg),
			requeue:    r.retryInterval(),
		}
		return nil, &out, nil
	}

	// Enforce the same origin-pinning contract as internal/modelkey and the
	// model gateway so a connection cannot steer an existing namespace Secret
	// to an unrelated or unapproved host during controller probing.
	if pinned := modelkey.PinnedOrigin(&secret); pinned != "" {
		if !modelkey.PinnedTo(&secret, origin) {
			msg := fmt.Sprintf("Secret %q is pinned to origin %q and cannot be sent to %q", spec.SecretRef, pinned, origin)
			out := modelConnectionOutcome{
				ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "CredentialOriginMismatch", msg),
				reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionUnknown, "CredentialOriginMismatch", msg),
				compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "CredentialOriginMismatch", msg),
				requeue:    r.retryInterval(),
			}
			return nil, &out, nil
		}
		return credential, nil, nil
	}

	wellKnown := modelkey.WellKnownOrigin(spec.Provider)
	if wellKnown == "" || !strings.EqualFold(origin, wellKnown) {
		msg := fmt.Sprintf("Secret %q is not pinned to origin %q; pin it with annotation %q before probing custom endpoints", spec.SecretRef, origin, modelkey.OriginAnnotation)
		out := modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "CredentialUnpinned", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionUnknown, "CredentialUnpinned", msg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "CredentialUnpinned", msg),
			requeue:    r.retryInterval(),
		}
		return nil, &out, nil
	}

	return credential, nil, nil
}

func (r *ModelConnectionReconciler) probeEndpoint(
	ctx context.Context,
	spec sympoziumv1alpha1.ModelConnectionSpec,
	origin string,
	probeURL string,
	credential []byte,
	hasPriorReady bool,
) modelConnectionOutcome {
	allowPrivate := r.isPrivateOriginAllowed(origin) && (spec.AllowInsecure || strings.HasPrefix(strings.ToLower(origin), "https://"))
	timeout := r.probeTimeout()
	httpClient, err := r.httpClient(probeURL, allowPrivate, timeout)
	if err != nil {
		if modelgateway.Reason(err) == modelgateway.ReasonDestination {
			return r.privateOriginDeniedOutcome(origin)
		}
		msg := truncateMessage(fmt.Sprintf("failed to build probe client for %s: %v", probeURL, err))
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "EndpointUnreachable", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionFalse, "EndpointUnreachable", msg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "EndpointUnreachable", msg),
			requeue:    r.retryInterval(),
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, probeURL, nil)
	if err != nil {
		msg := truncateMessage(fmt.Sprintf("failed to construct probe request for %s: %v", probeURL, err))
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "InvalidSpec", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionFalse, "InvalidSpec", msg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionFalse, "InvalidSpec", msg),
		}
	}
	req.Header.Set("Accept", "application/json")
	switch spec.Protocol {
	case "openai-chat":
		if len(credential) > 0 {
			req.Header.Set("Authorization", "Bearer "+string(credential))
		}
	case "anthropic-messages":
		if len(credential) > 0 {
			req.Header.Set("x-api-key", string(credential))
		}
		req.Header.Set("anthropic-version", anthropicAPIVersion)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		if modelgateway.Reason(err) == modelgateway.ReasonDestination {
			return r.privateOriginDeniedOutcome(origin)
		}
		msg := truncateMessage(fmt.Sprintf("failed to reach %s: %v", probeURL, err))
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "EndpointUnreachable", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionFalse, "EndpointUnreachable", msg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "EndpointUnreachable", msg),
			requeue:    r.retryInterval(),
		}
	}
	defer resp.Body.Close()

	// Never echo provider error bodies or headers into status messages or logs:
	// upstream proxies can echo request credentials in error payloads.
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		reachMsg := fmt.Sprintf("endpoint answered HTTP %d", resp.StatusCode)
		compatMsg := fmt.Sprintf("provider rejected credentials (HTTP %d)", resp.StatusCode)
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "AuthenticationFailed", compatMsg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionTrue, "Reachable", reachMsg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionFalse, "AuthenticationFailed", compatMsg),
			requeue:    r.retryInterval(),
		}
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented:
		reachMsg := fmt.Sprintf("endpoint answered HTTP %d", resp.StatusCode)
		compatMsg := fmt.Sprintf("models discovery endpoint %s returned HTTP %d; verify spec.endpoint and spec.protocol", probeURL, resp.StatusCode)
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "ModelsEndpointUnavailable", compatMsg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionTrue, "Reachable", reachMsg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionFalse, "ModelsEndpointUnavailable", compatMsg),
			requeue:    r.retryInterval(),
		}
	case resp.StatusCode == http.StatusTooManyRequests:
		if hasPriorReady {
			return modelConnectionOutcome{
				preserveStatus: true,
				requeue:        r.retryInterval(),
			}
		}
		reachMsg := "endpoint answered HTTP 429"
		msg := "provider rate-limited the validation probe (HTTP 429)"
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionUnknown, "ProviderRateLimited", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionTrue, "Reachable", reachMsg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "ProviderRateLimited", msg),
			requeue:    r.retryInterval(),
		}
	case resp.StatusCode >= 500:
		msg := fmt.Sprintf("provider returned HTTP %d from %s", resp.StatusCode, probeURL)
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "ProviderError", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionFalse, "ProviderError", msg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "ProviderError", msg),
			requeue:    r.retryInterval(),
		}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		reachMsg := fmt.Sprintf("endpoint answered HTTP %d", resp.StatusCode)
		compatMsg := fmt.Sprintf("provider returned unexpected HTTP %d from %s", resp.StatusCode, probeURL)
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "UnexpectedStatus", compatMsg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionTrue, "Reachable", reachMsg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionFalse, "UnexpectedStatus", compatMsg),
			requeue:    r.retryInterval(),
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxModelConnectionProbeBodyBytes+1))
	if err != nil {
		msg := truncateMessage(fmt.Sprintf("failed reading probe response from %s: %v", probeURL, err))
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "EndpointUnreachable", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionFalse, "EndpointUnreachable", msg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "EndpointUnreachable", msg),
			requeue:    r.retryInterval(),
		}
	}
	if len(body) > maxModelConnectionProbeBodyBytes {
		reachMsg := fmt.Sprintf("endpoint answered HTTP %d", resp.StatusCode)
		compatMsg := fmt.Sprintf("models response from %s exceeded %d bytes", probeURL, maxModelConnectionProbeBodyBytes)
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "IncompatibleResponse", compatMsg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionTrue, "Reachable", reachMsg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionFalse, "IncompatibleResponse", compatMsg),
			requeue:    r.retryInterval(),
		}
	}

	parsed, ok := parseAdvertisedModels(body)
	if !ok {
		reachMsg := fmt.Sprintf("endpoint answered HTTP %d", resp.StatusCode)
		compatMsg := fmt.Sprintf("endpoint %s returned HTTP %d without a valid models JSON list (expected \"data\" or \"models\" array)", probeURL, resp.StatusCode)
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "IncompatibleResponse", compatMsg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionTrue, "Reachable", reachMsg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionFalse, "IncompatibleResponse", compatMsg),
			requeue:    r.retryInterval(),
		}
	}

	discovered := parsed.sorted
	if len(discovered) > maxDiscoveredModelsStatus {
		discovered = discovered[:maxDiscoveredModelsStatus]
	}

	var missing []string
	for _, want := range spec.Models {
		if !parsed.contains(want) {
			missing = append(missing, want)
		}
	}

	reachMsg := fmt.Sprintf("endpoint %s responded with HTTP %d", probeURL, resp.StatusCode)
	if len(missing) == 0 {
		msg := fmt.Sprintf("verified %d configured model(s) against %d advertised by endpoint", len(spec.Models), len(parsed.sorted))
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionTrue, "Verified", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionTrue, "Reachable", reachMsg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionTrue, "Verified", msg),
			discovered: discovered,
			requeue:    r.recheckInterval(),
		}
	}

	if parsed.hasMore {
		msg := fmt.Sprintf("endpoint speaks %s models API but returned a paginated list (has_more=true); %d configured model(s) did not appear in the first page", spec.Protocol, len(missing))
		return modelConnectionOutcome{
			ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionTrue, "ModelsListTruncated", msg),
			reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionTrue, "Reachable", reachMsg),
			compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionTrue, "ModelsListTruncated", msg),
			discovered: discovered,
			requeue:    r.recheckInterval(),
		}
	}

	reported := missing
	extra := ""
	if len(reported) > maxReportedMissingModels {
		extra = fmt.Sprintf(" (and %d more)", len(reported)-maxReportedMissingModels)
		reported = reported[:maxReportedMissingModels]
	}
	msg := truncateMessage(fmt.Sprintf("configured model(s) not listed by endpoint: %s%s; aliases or proxy-served models may still work", strings.Join(reported, ", "), extra))
	return modelConnectionOutcome{
		ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionTrue, "ModelNotAdvertised", msg),
		reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionTrue, "Reachable", reachMsg),
		compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionFalse, "ModelNotFound", msg),
		discovered: discovered,
		requeue:    r.recheckInterval(),
	}
}

func (r *ModelConnectionReconciler) privateOriginDeniedOutcome(origin string) modelConnectionOutcome {
	msg := fmt.Sprintf("endpoint origin %q resolves to a private or disallowed address; approve it in SYMPOZIUM_PRIVATE_ORIGINS (modelGateway.privateOrigins) to allow probing", origin)
	return modelConnectionOutcome{
		ready:      cond(sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "PrivateOriginNotApproved", msg),
		reachable:  cond(sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionFalse, "PrivateOriginNotApproved", msg),
		compatible: cond(sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "PrivateOriginNotApproved", msg),
		requeue:    r.retryInterval(),
	}
}

func (r *ModelConnectionReconciler) updateStatus(
	ctx context.Context,
	connection *sympoziumv1alpha1.ModelConnection,
	outcome modelConnectionOutcome,
) error {
	now := metav1.NewTime(r.now().UTC())
	connection.Status.LastCheckedTime = &now
	if outcome.preserveStatus {
		return r.Status().Update(ctx, connection)
	}

	connection.Status.ObservedGeneration = connection.Generation
	connection.Status.DiscoveredModels = outcome.discovered

	for _, c := range []metav1.Condition{outcome.reachable, outcome.compatible, outcome.ready} {
		c.ObservedGeneration = connection.Generation
		meta.SetStatusCondition(&connection.Status.Conditions, c)
	}

	return r.Status().Update(ctx, connection)
}

func (r *ModelConnectionReconciler) isPrivateOriginAllowed(origin string) bool {
	if len(r.AllowPrivateOrigins) == 0 {
		return false
	}
	norm := normalizeOriginKey(origin)
	if r.AllowPrivateOrigins[norm] {
		return true
	}
	for configured, permit := range r.AllowPrivateOrigins {
		if permit && normalizeOriginKey(configured) == norm {
			return true
		}
	}
	return false
}

func (r *ModelConnectionReconciler) httpClient(endpoint string, allowPrivate bool, timeout time.Duration) (*http.Client, error) {
	if r.NewHTTPClient != nil {
		return r.NewHTTPClient(endpoint, allowPrivate, timeout)
	}
	return modelgateway.ClientForEndpoint(endpoint, allowPrivate, timeout)
}

func (r *ModelConnectionReconciler) probeTimeout() time.Duration {
	if r.ProbeTimeout > 0 {
		return r.ProbeTimeout
	}
	return defaultModelConnectionProbeTimeout
}

func (r *ModelConnectionReconciler) recheckInterval() time.Duration {
	if r.RecheckInterval > 0 {
		return r.RecheckInterval
	}
	return defaultModelConnectionRecheckInterval
}

func (r *ModelConnectionReconciler) retryInterval() time.Duration {
	if r.RetryInterval > 0 {
		return r.RetryInterval
	}
	return defaultModelConnectionRetryInterval
}

func (r *ModelConnectionReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// SetupWithManager sets up the controller with the Manager.
func (r *ModelConnectionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&sympoziumv1alpha1.ModelConnection{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

func cond(condType string, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{
		Type:    condType,
		Status:  status,
		Reason:  reason,
		Message: truncateMessage(message),
	}
}

func truncateMessage(msg string) string {
	runes := []rune(msg)
	if len(runes) <= maxConditionMessageLen {
		return msg
	}
	return string(runes[:maxConditionMessageLen-3]) + "..."
}

// modelConnectionProbeURL derives the models discovery endpoint (GET .../models)
// from a ModelConnection's endpoint and protocol.
func modelConnectionProbeURL(spec sympoziumv1alpha1.ModelConnectionSpec) (string, error) {
	u, err := url.Parse(spec.Endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return "", fmt.Errorf("invalid endpoint URL")
	}

	var rawQuery string
	p := strings.TrimRight(u.Path, "/")
	switch spec.Protocol {
	case "anthropic-messages":
		p = strings.TrimSuffix(p, "/messages")
		rawQuery = "limit=" + anthropicModelsPageLimit
	case "openai-chat":
		for _, suffix := range []string{"/chat/completions", "/completions", "/responses"} {
			if strings.HasSuffix(p, suffix) {
				p = strings.TrimSuffix(p, suffix)
				break
			}
		}
	default:
		return "", fmt.Errorf("unsupported protocol %q", spec.Protocol)
	}

	if p == "" {
		p = "/v1"
	}
	if !strings.HasSuffix(p, "/models") {
		p += "/models"
	}

	return (&url.URL{
		Scheme:   strings.ToLower(u.Scheme),
		Host:     u.Host,
		Path:     p,
		RawQuery: rawQuery,
	}).String(), nil
}

type advertisedModels struct {
	sorted       []string
	set          map[string]struct{}
	ollamaFormat bool
	hasMore      bool
}

func (a advertisedModels) contains(model string) bool {
	if _, ok := a.set[model]; ok {
		return true
	}
	if a.ollamaFormat {
		if _, ok := a.set[model+":latest"]; ok {
			return true
		}
	}
	return false
}

func parseAdvertisedModels(body []byte) (advertisedModels, bool) {
	var payload struct {
		Data *[]struct {
			ID string `json:"id"`
		} `json:"data"`
		Models *[]struct {
			Name string `json:"name"`
		} `json:"models"`
		HasMore bool `json:"has_more"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return advertisedModels{}, false
	}
	if payload.Data == nil && payload.Models == nil {
		return advertisedModels{}, false
	}

	set := make(map[string]struct{})
	ollamaFormat := false
	if payload.Data != nil {
		for _, item := range *payload.Data {
			if sympoziumv1alpha1.ValidModelIdentifier(item.ID) {
				set[item.ID] = struct{}{}
			}
		}
	} else {
		ollamaFormat = true
		for _, item := range *payload.Models {
			if sympoziumv1alpha1.ValidModelIdentifier(item.Name) {
				set[item.Name] = struct{}{}
			}
		}
	}

	sorted := make([]string, 0, len(set))
	for name := range set {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)

	return advertisedModels{
		sorted:       sorted,
		set:          set,
		ollamaFormat: ollamaFormat,
		hasMore:      payload.HasMore,
	}, true
}
