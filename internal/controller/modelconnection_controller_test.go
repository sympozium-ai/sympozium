package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
	"github.com/sympozium-ai/sympozium/internal/modelkey"
)

func newModelConnectionScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := sympoziumv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add v1alpha1 scheme: %v", err)
	}
	return scheme
}

func newModelConnectionTestReconciler(t *testing.T, objs ...client.Object) (*ModelConnectionReconciler, client.Client) {
	t.Helper()
	scheme := newModelConnectionScheme(t)
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sympoziumv1alpha1.ModelConnection{}).
		WithObjects(objs...).
		Build()
	fixedNow := time.Date(2026, 12, 12, 1, 30, 0, 0, time.UTC)
	r := &ModelConnectionReconciler{
		Client:    cl,
		APIReader: cl,
		Scheme:    scheme,
		Log:       logr.Discard(),
		Now:       func() time.Time { return fixedNow },
	}
	return r, cl
}

type mcRoundTripFunc func(*http.Request) (*http.Response, error)

func (f mcRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func assertCondition(t *testing.T, conditions []metav1.Condition, condType string, wantStatus metav1.ConditionStatus, wantReason string) metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(conditions, condType)
	if c == nil {
		t.Fatalf("missing condition %q in %+v", condType, conditions)
	}
	if c.Status != wantStatus || c.Reason != wantReason {
		t.Fatalf("condition %q = (status=%s, reason=%q, msg=%q), want (status=%s, reason=%q)",
			condType, c.Status, c.Reason, c.Message, wantStatus, wantReason)
	}
	return *c
}

func TestModelConnectionProbeURL(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
		endpoint string
		want     string
		wantErr  bool
	}{
		{
			name:     "openai full chat completions",
			protocol: "openai-chat",
			endpoint: "https://api.openai.com/v1/chat/completions",
			want:     "https://api.openai.com/v1/models",
		},
		{
			name:     "openai base v1",
			protocol: "openai-chat",
			endpoint: "https://api.openai.com/v1",
			want:     "https://api.openai.com/v1/models",
		},
		{
			name:     "openrouter prefixed path",
			protocol: "openai-chat",
			endpoint: "https://openrouter.ai/api/v1/chat/completions",
			want:     "https://openrouter.ai/api/v1/models",
		},
		{
			name:     "deepseek root chat completions",
			protocol: "openai-chat",
			endpoint: "https://api.deepseek.com/chat/completions",
			want:     "https://api.deepseek.com/v1/models",
		},
		{
			name:     "gemini openai compatible endpoint",
			protocol: "openai-chat",
			endpoint: "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions",
			want:     "https://generativelanguage.googleapis.com/v1beta/openai/models",
		},
		{
			name:     "openai responses endpoint",
			protocol: "openai-chat",
			endpoint: "https://api.openai.com/v1/responses/",
			want:     "https://api.openai.com/v1/models",
		},
		{
			name:     "anthropic full messages",
			protocol: "anthropic-messages",
			endpoint: "https://api.anthropic.com/v1/messages",
			want:     "https://api.anthropic.com/v1/models?limit=1000",
		},
		{
			name:     "anthropic base v1",
			protocol: "anthropic-messages",
			endpoint: "https://api.anthropic.com/v1/",
			want:     "https://api.anthropic.com/v1/models?limit=1000",
		},
		{
			name:     "already ends in models",
			protocol: "openai-chat",
			endpoint: "https://proxy.example/v1/models",
			want:     "https://proxy.example/v1/models",
		},
		{
			name:     "unsupported protocol",
			protocol: "unknown",
			endpoint: "https://api.openai.com/v1",
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := modelConnectionProbeURL(sympoziumv1alpha1.ModelConnectionSpec{
				Protocol: tc.protocol,
				Endpoint: tc.endpoint,
			})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("probeURL = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParsePrivateOriginsEnv(t *testing.T) {
	if got := ParsePrivateOriginsEnv(""); got != nil {
		t.Fatalf("empty = %v, want nil", got)
	}
	if got := ParsePrivateOriginsEnv("[bad-json"); got != nil {
		t.Fatalf("invalid json = %v, want nil", got)
	}
	gotJSON := ParsePrivateOriginsEnv(`["http://Ollama.Default.Svc:11434/", "https://vllm.local:8443"]`)
	if !gotJSON["http://ollama.default.svc:11434"] || !gotJSON["https://vllm.local:8443"] || len(gotJSON) != 2 {
		t.Fatalf("json parsed = %v", gotJSON)
	}
	gotCSV := ParsePrivateOriginsEnv(" http://127.0.0.1:8080/ , https://10.0.0.5:8443 ")
	if !gotCSV["http://127.0.0.1:8080"] || !gotCSV["https://10.0.0.5:8443"] || len(gotCSV) != 2 {
		t.Fatalf("csv parsed = %v", gotCSV)
	}
}

func TestModelConnectionReconciler_OpenAIVerified(t *testing.T) {
	var seenAuth, seenPath string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data": []map[string]string{
				{"id": "gpt-4o-mini"},
				{"id": "gpt-4o"},
			},
		})
	}))
	defer srv.Close()

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "openai-key",
			Namespace:   "default",
			Annotations: map[string]string{modelkey.OriginAnnotation: srv.URL},
		},
		Data: map[string][]byte{"OPENAI_API_KEY": []byte("sk-test-token")},
	}
	conn := &sympoziumv1alpha1.ModelConnection{
		ObjectMeta: metav1.ObjectMeta{Name: "my-openai", Namespace: "default", Generation: 3},
		Spec: sympoziumv1alpha1.ModelConnectionSpec{
			Provider:  "openai",
			Protocol:  "openai-chat",
			Endpoint:  srv.URL + "/v1/chat/completions",
			SecretRef: "openai-key",
			Models:    []string{"gpt-4o"},
		},
	}

	r, cl := newModelConnectionTestReconciler(t, secret, conn)
	r.AllowPrivateOrigins = map[string]bool{srv.URL: true}
	r.NewHTTPClient = func(_ string, allowPrivate bool, _ time.Duration) (*http.Client, error) {
		if !allowPrivate {
			t.Fatalf("expected allowPrivate=true for approved origin %s", srv.URL)
		}
		return srv.Client(), nil
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "my-openai"}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter != defaultModelConnectionRecheckInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, defaultModelConnectionRecheckInterval)
	}
	if seenPath != "/v1/models" {
		t.Fatalf("probe path = %q, want /v1/models", seenPath)
	}
	if seenAuth != "Bearer sk-test-token" {
		t.Fatalf("Authorization = %q, want Bearer token", seenAuth)
	}

	var got sympoziumv1alpha1.ModelConnection
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "my-openai"}, &got); err != nil {
		t.Fatalf("get updated connection: %v", err)
	}
	if got.Status.ObservedGeneration != 3 {
		t.Fatalf("ObservedGeneration = %d, want 3", got.Status.ObservedGeneration)
	}
	if got.Status.LastCheckedTime == nil {
		t.Fatalf("expected LastCheckedTime to be set")
	}
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionTrue, "Verified")
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionTrue, "Reachable")
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionTrue, "Verified")
	if len(got.Status.DiscoveredModels) != 2 || got.Status.DiscoveredModels[0] != "gpt-4o" || got.Status.DiscoveredModels[1] != "gpt-4o-mini" {
		t.Fatalf("DiscoveredModels = %v, want [gpt-4o gpt-4o-mini]", got.Status.DiscoveredModels)
	}
}

func TestModelConnectionReconciler_AnthropicHeadersAndPagination(t *testing.T) {
	var seenAPIKey, seenVersion, seenPath, seenLimit string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAPIKey = r.Header.Get("x-api-key")
		seenVersion = r.Header.Get("anthropic-version")
		seenPath = r.URL.Path
		seenLimit = r.URL.Query().Get("limit")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":     []map[string]string{{"id": "claude-sonnet-4-5"}},
			"has_more": true,
		})
	}))
	defer srv.Close()

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "anthropic-key",
			Namespace:   "default",
			Annotations: map[string]string{modelkey.OriginAnnotation: srv.URL},
		},
		Data: map[string][]byte{"ANTHROPIC_API_KEY": []byte("sk-ant-test")},
	}
	conn := &sympoziumv1alpha1.ModelConnection{
		ObjectMeta: metav1.ObjectMeta{Name: "my-anthropic", Namespace: "default", Generation: 1},
		Spec: sympoziumv1alpha1.ModelConnectionSpec{
			Provider:  "anthropic",
			Protocol:  "anthropic-messages",
			Endpoint:  srv.URL + "/v1/messages",
			SecretRef: "anthropic-key",
			Models:    []string{"claude-opus-4-5"}, // absent from truncated page 1
		},
	}

	r, cl := newModelConnectionTestReconciler(t, secret, conn)
	r.AllowPrivateOrigins = map[string]bool{srv.URL: true}
	r.NewHTTPClient = func(_ string, _ bool, _ time.Duration) (*http.Client, error) { return srv.Client(), nil }

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "my-anthropic"}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter != defaultModelConnectionRecheckInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, defaultModelConnectionRecheckInterval)
	}
	if seenPath != "/v1/models" || seenLimit != anthropicModelsPageLimit || seenAPIKey != "sk-ant-test" || seenVersion != anthropicAPIVersion {
		t.Fatalf("got path=%q limit=%q key=%q version=%q", seenPath, seenLimit, seenAPIKey, seenVersion)
	}

	var got sympoziumv1alpha1.ModelConnection
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "my-anthropic"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionTrue, "ModelsListTruncated")
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionTrue, "Reachable")
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionTrue, "ModelsListTruncated")
}

func TestModelConnectionReconciler_OllamaLatestAlias(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[{"name":"llama3:latest"},{"name":"qwen3:8b"}]}`)
	}))
	defer srv.Close()

	conn := &sympoziumv1alpha1.ModelConnection{
		ObjectMeta: metav1.ObjectMeta{Name: "local-ollama", Namespace: "default", Generation: 1},
		Spec: sympoziumv1alpha1.ModelConnectionSpec{
			Provider:      "ollama",
			Protocol:      "openai-chat",
			Endpoint:      srv.URL + "/v1/chat/completions",
			AllowInsecure: true,
			Models:        []string{"llama3", "qwen3:8b"},
		},
	}

	r, cl := newModelConnectionTestReconciler(t, conn)
	r.AllowPrivateOrigins = map[string]bool{srv.URL: true}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "local-ollama"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var got sympoziumv1alpha1.ModelConnection
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "local-ollama"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionTrue, "Verified")
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionTrue, "Verified")
}

func TestModelConnectionReconciler_ModelNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"gpt-4o-mini"}]}`)
	}))
	defer srv.Close()

	conn := &sympoziumv1alpha1.ModelConnection{
		ObjectMeta: metav1.ObjectMeta{Name: "missing-model", Namespace: "default", Generation: 2},
		Spec: sympoziumv1alpha1.ModelConnectionSpec{
			Provider:      "llama-server",
			Protocol:      "openai-chat",
			Endpoint:      srv.URL + "/v1/chat/completions",
			AllowInsecure: true,
			Models:        []string{"gpt-4o-mini", "nonexistent-model"},
		},
	}

	r, cl := newModelConnectionTestReconciler(t, conn)
	r.AllowPrivateOrigins = map[string]bool{srv.URL: true}

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "missing-model"}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter != defaultModelConnectionRecheckInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, defaultModelConnectionRecheckInterval)
	}

	var got sympoziumv1alpha1.ModelConnection
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "missing-model"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	ready := assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionTrue, "ModelNotAdvertised")
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionTrue, "Reachable")
	compat := assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionFalse, "ModelNotFound")
	if !strings.Contains(ready.Message, "nonexistent-model") || !strings.Contains(compat.Message, "nonexistent-model") {
		t.Fatalf("expected missing model name in messages, got ready=%q compat=%q", ready.Message, compat.Message)
	}
	if len(got.Status.DiscoveredModels) != 1 || got.Status.DiscoveredModels[0] != "gpt-4o-mini" {
		t.Fatalf("DiscoveredModels = %v, want [gpt-4o-mini]", got.Status.DiscoveredModels)
	}
}

func TestModelConnectionReconciler_HTTPFailureModesDoNotEchoBody(t *testing.T) {
	const leakedSentinel = "SECRET-SENTINEL-NEVER-ECHO"
	cases := []struct {
		name            string
		statusCode      int
		body            string
		wantReadyStatus metav1.ConditionStatus
		wantReady       string
		wantReach       metav1.ConditionStatus
		wantReachReas   string
		wantCompat      metav1.ConditionStatus
		wantCompatReas  string
	}{
		{
			name:           "401 unauthorized",
			statusCode:     http.StatusUnauthorized,
			body:           `{"error":"bad key ` + leakedSentinel + `"}`,
			wantReady:      "AuthenticationFailed",
			wantReach:      metav1.ConditionTrue,
			wantReachReas:  "Reachable",
			wantCompat:     metav1.ConditionFalse,
			wantCompatReas: "AuthenticationFailed",
		},
		{
			name:           "403 forbidden",
			statusCode:     http.StatusForbidden,
			body:           leakedSentinel,
			wantReady:      "AuthenticationFailed",
			wantReach:      metav1.ConditionTrue,
			wantReachReas:  "Reachable",
			wantCompat:     metav1.ConditionFalse,
			wantCompatReas: "AuthenticationFailed",
		},
		{
			name:           "404 wrong models route",
			statusCode:     http.StatusNotFound,
			body:           "not found " + leakedSentinel,
			wantReady:      "ModelsEndpointUnavailable",
			wantReach:      metav1.ConditionTrue,
			wantReachReas:  "Reachable",
			wantCompat:     metav1.ConditionFalse,
			wantCompatReas: "ModelsEndpointUnavailable",
		},
		{
			name:            "429 rate limited",
			statusCode:      http.StatusTooManyRequests,
			body:            leakedSentinel,
			wantReadyStatus: metav1.ConditionUnknown,
			wantReady:       "ProviderRateLimited",
			wantReach:       metav1.ConditionTrue,
			wantReachReas:   "Reachable",
			wantCompat:      metav1.ConditionUnknown,
			wantCompatReas:  "ProviderRateLimited",
		},
		{
			name:           "502 provider error",
			statusCode:     http.StatusBadGateway,
			body:           leakedSentinel,
			wantReady:      "ProviderError",
			wantReach:      metav1.ConditionFalse,
			wantReachReas:  "ProviderError",
			wantCompat:     metav1.ConditionUnknown,
			wantCompatReas: "ProviderError",
		},
		{
			name:           "200 html login page",
			statusCode:     http.StatusOK,
			body:           "<html><body>Sign in " + leakedSentinel + "</body></html>",
			wantReady:      "IncompatibleResponse",
			wantReach:      metav1.ConditionTrue,
			wantReachReas:  "Reachable",
			wantCompat:     metav1.ConditionFalse,
			wantCompatReas: "IncompatibleResponse",
		},
		{
			name:           "200 non-models json",
			statusCode:     http.StatusOK,
			body:           `{"status":"ok","note":"` + leakedSentinel + `"}`,
			wantReady:      "IncompatibleResponse",
			wantReach:      metav1.ConditionTrue,
			wantReachReas:  "Reachable",
			wantCompat:     metav1.ConditionFalse,
			wantCompatReas: "IncompatibleResponse",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.statusCode)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			conn := &sympoziumv1alpha1.ModelConnection{
				ObjectMeta: metav1.ObjectMeta{Name: "test-conn", Namespace: "default", Generation: 1},
				Spec: sympoziumv1alpha1.ModelConnectionSpec{
					Provider:      "llama-server",
					Protocol:      "openai-chat",
					Endpoint:      srv.URL + "/v1/chat/completions",
					AllowInsecure: true,
					Models:        []string{"m1"},
				},
			}
			r, cl := newModelConnectionTestReconciler(t, conn)
			r.AllowPrivateOrigins = map[string]bool{srv.URL: true}

			res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "test-conn"}})
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if res.RequeueAfter != defaultModelConnectionRetryInterval {
				t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, defaultModelConnectionRetryInterval)
			}

			var got sympoziumv1alpha1.ModelConnection
			if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "test-conn"}, &got); err != nil {
				t.Fatalf("get: %v", err)
			}
			wantReadyStatus := tc.wantReadyStatus
			if wantReadyStatus == "" {
				wantReadyStatus = metav1.ConditionFalse
			}
			assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, wantReadyStatus, tc.wantReady)
			assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReachableCondition, tc.wantReach, tc.wantReachReas)
			assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionCompatibleCondition, tc.wantCompat, tc.wantCompatReas)
			for _, c := range got.Status.Conditions {
				if strings.Contains(c.Message, leakedSentinel) {
					t.Fatalf("condition %q leaked upstream response body: %q", c.Type, c.Message)
				}
			}
		})
	}
}

func TestModelConnectionReconciler_RateLimitPreservesPreviousStatus(t *testing.T) {
	var statusCode atomic.Int32
	statusCode.Store(http.StatusOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := int(statusCode.Load())
		w.WriteHeader(code)
		if code == http.StatusOK {
			_, _ = io.WriteString(w, `{"data":[{"id":"gpt-4o"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"error":"rate limited"}`)
	}))
	defer srv.Close()

	conn := &sympoziumv1alpha1.ModelConnection{
		ObjectMeta: metav1.ObjectMeta{Name: "rl-conn", Namespace: "default", Generation: 2},
		Spec: sympoziumv1alpha1.ModelConnectionSpec{
			Provider:      "llama-server",
			Protocol:      "openai-chat",
			Endpoint:      srv.URL + "/v1/chat/completions",
			AllowInsecure: true,
			Models:        []string{"gpt-4o"},
		},
	}

	t1 := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)
	now := t1

	r, cl := newModelConnectionTestReconciler(t, conn)
	r.AllowPrivateOrigins = map[string]bool{srv.URL: true}
	r.Now = func() time.Time { return now }

	key := types.NamespacedName{Namespace: "default", Name: "rl-conn"}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("initial Reconcile: %v", err)
	}

	var before sympoziumv1alpha1.ModelConnection
	if err := cl.Get(context.Background(), key, &before); err != nil {
		t.Fatalf("get after initial reconcile: %v", err)
	}
	readyBefore := assertCondition(t, before.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionTrue, "Verified")
	if before.Status.LastCheckedTime == nil || !before.Status.LastCheckedTime.Time.Equal(t1) {
		t.Fatalf("initial LastCheckedTime = %v, want %v", before.Status.LastCheckedTime, t1)
	}

	statusCode.Store(http.StatusTooManyRequests)
	now = t2

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("429 Reconcile: %v", err)
	}
	if res.RequeueAfter != defaultModelConnectionRetryInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, defaultModelConnectionRetryInterval)
	}

	var after sympoziumv1alpha1.ModelConnection
	if err := cl.Get(context.Background(), key, &after); err != nil {
		t.Fatalf("get after 429 reconcile: %v", err)
	}
	readyAfter := assertCondition(t, after.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionTrue, "Verified")
	assertCondition(t, after.Status.Conditions, sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionTrue, "Reachable")
	assertCondition(t, after.Status.Conditions, sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionTrue, "Verified")
	if !readyAfter.LastTransitionTime.Equal(&readyBefore.LastTransitionTime) {
		t.Fatalf("Ready LastTransitionTime changed from %v to %v on 429", readyBefore.LastTransitionTime, readyAfter.LastTransitionTime)
	}
	if after.Status.ObservedGeneration != 2 {
		t.Fatalf("ObservedGeneration = %d, want 2", after.Status.ObservedGeneration)
	}
	if len(after.Status.DiscoveredModels) != 1 || after.Status.DiscoveredModels[0] != "gpt-4o" {
		t.Fatalf("DiscoveredModels = %v, want [gpt-4o]", after.Status.DiscoveredModels)
	}
	if after.Status.LastCheckedTime == nil || !after.Status.LastCheckedTime.Time.Equal(t2) {
		t.Fatalf("LastCheckedTime after 429 = %v, want %v", after.Status.LastCheckedTime, t2)
	}
}

func TestModelConnectionReconciler_EndpointUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	origin := "http://" + addr
	conn := &sympoziumv1alpha1.ModelConnection{
		ObjectMeta: metav1.ObjectMeta{Name: "dead-conn", Namespace: "default", Generation: 1},
		Spec: sympoziumv1alpha1.ModelConnectionSpec{
			Provider:      "llama-server",
			Protocol:      "openai-chat",
			Endpoint:      origin + "/v1/chat/completions",
			AllowInsecure: true,
			Models:        []string{"m1"},
		},
	}
	r, cl := newModelConnectionTestReconciler(t, conn)
	r.AllowPrivateOrigins = map[string]bool{origin: true}
	r.ProbeTimeout = 2 * time.Second

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "dead-conn"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var got sympoziumv1alpha1.ModelConnection
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "dead-conn"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "EndpointUnreachable")
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionFalse, "EndpointUnreachable")
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "EndpointUnreachable")
}

func TestModelConnectionReconciler_PrivateOriginBlockedUnlessApproved(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"local-m"}]}`)
	}))
	defer srv.Close()

	conn := &sympoziumv1alpha1.ModelConnection{
		ObjectMeta: metav1.ObjectMeta{Name: "private-conn", Namespace: "default", Generation: 1},
		Spec: sympoziumv1alpha1.ModelConnectionSpec{
			Provider:      "llama-server",
			Protocol:      "openai-chat",
			Endpoint:      srv.URL + "/v1/chat/completions",
			AllowInsecure: true,
			Models:        []string{"local-m"},
		},
	}

	// Default reconciler has no approved private origins: modelgateway.ClientForEndpoint refuses.
	r, cl := newModelConnectionTestReconciler(t, conn)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "private-conn"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 hits when private origin is unapproved, got %d", hits.Load())
	}

	var got sympoziumv1alpha1.ModelConnection
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "private-conn"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "PrivateOriginNotApproved")
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionFalse, "PrivateOriginNotApproved")
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "PrivateOriginNotApproved")

	// Approving the origin permits the default modelgateway.ClientForEndpoint to probe it.
	r.AllowPrivateOrigins = map[string]bool{srv.URL: true}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "private-conn"}}); err != nil {
		t.Fatalf("Reconcile after approval: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 hit after origin approval, got %d", hits.Load())
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "private-conn"}, &got); err != nil {
		t.Fatalf("get after approval: %v", err)
	}
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionTrue, "Verified")
}

func TestModelConnectionReconciler_SecretValidationAndPinning(t *testing.T) {
	var hits atomic.Int32
	noNetworkClient := func(_ string, _ bool, _ time.Duration) (*http.Client, error) {
		return &http.Client{
			Transport: mcRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				hits.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-4o"}]}`)),
				}, nil
			}),
		}, nil
	}

	t.Run("missing secret does not probe", func(t *testing.T) {
		hits.Store(0)
		conn := &sympoziumv1alpha1.ModelConnection{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", Generation: 1},
			Spec: sympoziumv1alpha1.ModelConnectionSpec{
				Provider: "openai", Protocol: "openai-chat",
				Endpoint: "https://api.openai.com/v1/chat/completions", SecretRef: "missing", Models: []string{"gpt-4o"},
			},
		}
		r, cl := newModelConnectionTestReconciler(t, conn)
		r.NewHTTPClient = noNetworkClient
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "c"}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 probe hits, got %d", hits.Load())
		}
		var got sympoziumv1alpha1.ModelConnection
		_ = cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "c"}, &got)
		assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "SecretNotFound")
	})

	t.Run("missing key in secret does not probe", func(t *testing.T) {
		hits.Store(0)
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "empty-key", Namespace: "default"},
			Data:       map[string][]byte{"OTHER_KEY": []byte("x")},
		}
		conn := &sympoziumv1alpha1.ModelConnection{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", Generation: 1},
			Spec: sympoziumv1alpha1.ModelConnectionSpec{
				Provider: "openai", Protocol: "openai-chat",
				Endpoint: "https://api.openai.com/v1/chat/completions", SecretRef: "empty-key", Models: []string{"gpt-4o"},
			},
		}
		r, cl := newModelConnectionTestReconciler(t, secret, conn)
		r.NewHTTPClient = noNetworkClient
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "c"}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 probe hits, got %d", hits.Load())
		}
		var got sympoziumv1alpha1.ModelConnection
		_ = cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "c"}, &got)
		assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "SecretKeyMissing")
	})

	t.Run("secret pinned to different origin refuses probe", func(t *testing.T) {
		hits.Store(0)
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "pinned-elsewhere",
				Namespace:   "default",
				Annotations: map[string]string{modelkey.OriginAnnotation: "https://api.openai.com"},
			},
			Data: map[string][]byte{"OPENAI_API_KEY": []byte("sk-live")},
		}
		conn := &sympoziumv1alpha1.ModelConnection{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", Generation: 1},
			Spec: sympoziumv1alpha1.ModelConnectionSpec{
				Provider: "custom", Protocol: "openai-chat",
				Endpoint: "https://other.example/v1/chat/completions", SecretRef: "pinned-elsewhere", Models: []string{"gpt-4o"},
			},
		}
		r, cl := newModelConnectionTestReconciler(t, secret, conn)
		r.NewHTTPClient = noNetworkClient
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "c"}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 probe hits on origin mismatch, got %d", hits.Load())
		}
		var got sympoziumv1alpha1.ModelConnection
		_ = cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "c"}, &got)
		assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "CredentialOriginMismatch")
	})

	t.Run("unpinned secret on custom origin refuses probe", func(t *testing.T) {
		hits.Store(0)
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "unpinned", Namespace: "default"},
			Data:       map[string][]byte{"OPENAI_API_KEY": []byte("sk-live")},
		}
		conn := &sympoziumv1alpha1.ModelConnection{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", Generation: 1},
			Spec: sympoziumv1alpha1.ModelConnectionSpec{
				Provider: "openai", Protocol: "openai-chat",
				Endpoint: "https://custom-gateway.example/v1/chat/completions", SecretRef: "unpinned", Models: []string{"gpt-4o"},
			},
		}
		r, cl := newModelConnectionTestReconciler(t, secret, conn)
		r.NewHTTPClient = noNetworkClient
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "c"}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 probe hits for unpinned secret on custom origin, got %d", hits.Load())
		}
		var got sympoziumv1alpha1.ModelConnection
		_ = cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "c"}, &got)
		assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "CredentialUnpinned")
	})

	t.Run("unpinned secret allowed for well-known provider origin", func(t *testing.T) {
		hits.Store(0)
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "wellknown-key", Namespace: "default"},
			Data:       map[string][]byte{"OPENAI_API_KEY": []byte("sk-live")},
		}
		conn := &sympoziumv1alpha1.ModelConnection{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", Generation: 1},
			Spec: sympoziumv1alpha1.ModelConnectionSpec{
				Provider: "openai", Protocol: "openai-chat",
				Endpoint: "https://api.openai.com/v1/chat/completions", SecretRef: "wellknown-key", Models: []string{"gpt-4o"},
			},
		}
		r, cl := newModelConnectionTestReconciler(t, secret, conn)
		r.NewHTTPClient = noNetworkClient
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "c"}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 1 probe hit, got %d", hits.Load())
		}
		var got sympoziumv1alpha1.ModelConnection
		_ = cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "c"}, &got)
		assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionTrue, "Verified")
	})
}

func TestModelConnectionReconciler_DisabledAndInvalidSpec(t *testing.T) {
	t.Run("disabled clears stale status and skips probe", func(t *testing.T) {
		conn := &sympoziumv1alpha1.ModelConnection{
			ObjectMeta: metav1.ObjectMeta{Name: "disabled-conn", Namespace: "default", Generation: 4},
			Spec: sympoziumv1alpha1.ModelConnectionSpec{
				Provider: "openai", Protocol: "openai-chat",
				Endpoint: "https://api.openai.com/v1/chat/completions", Models: []string{"gpt-4o"}, Disabled: true,
			},
			Status: sympoziumv1alpha1.ModelConnectionStatus{
				DiscoveredModels: []string{"stale-model"},
			},
		}
		r, cl := newModelConnectionTestReconciler(t, conn)
		r.NewHTTPClient = func(string, bool, time.Duration) (*http.Client, error) {
			t.Fatalf("disabled connection must not build HTTP client")
			return nil, nil
		}
		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "disabled-conn"}})
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if res.RequeueAfter != 0 {
			t.Fatalf("RequeueAfter = %v, want 0", res.RequeueAfter)
		}
		var got sympoziumv1alpha1.ModelConnection
		_ = cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "disabled-conn"}, &got)
		assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "Disabled")
		assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReachableCondition, metav1.ConditionUnknown, "Disabled")
		assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionCompatibleCondition, metav1.ConditionUnknown, "Disabled")
		if len(got.Status.DiscoveredModels) != 0 {
			t.Fatalf("expected DiscoveredModels cleared, got %v", got.Status.DiscoveredModels)
		}
	})

	t.Run("secret over plain HTTP rejected as InvalidSpec", func(t *testing.T) {
		conn := &sympoziumv1alpha1.ModelConnection{
			ObjectMeta: metav1.ObjectMeta{Name: "http-secret", Namespace: "default", Generation: 1},
			Spec: sympoziumv1alpha1.ModelConnectionSpec{
				Provider: "openai", Protocol: "openai-chat",
				Endpoint: "http://internal:8080/v1/chat/completions", AllowInsecure: true,
				SecretRef: "my-key", Models: []string{"m1"},
			},
		}
		r, cl := newModelConnectionTestReconciler(t, conn)
		r.NewHTTPClient = func(string, bool, time.Duration) (*http.Client, error) {
			t.Fatalf("secret over plain HTTP must never probe")
			return nil, nil
		}
		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "http-secret"}})
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if res.RequeueAfter != 0 {
			t.Fatalf("RequeueAfter = %v, want 0", res.RequeueAfter)
		}
		var got sympoziumv1alpha1.ModelConnection
		_ = cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "http-secret"}, &got)
		assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionFalse, "InvalidSpec")
	})
}

func TestModelConnectionReconciler_LargeCatalogMatchesFullSetAndCapsStatus(t *testing.T) {
	items := make([]map[string]string, 0, 150)
	for i := 0; i < 149; i++ {
		items = append(items, map[string]string{"id": fmt.Sprintf("model-%03d", i)})
	}
	items = append(items, map[string]string{"id": "zzz-target-model"})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": items})
	}))
	defer srv.Close()

	conn := &sympoziumv1alpha1.ModelConnection{
		ObjectMeta: metav1.ObjectMeta{Name: "big-catalog", Namespace: "default", Generation: 1},
		Spec: sympoziumv1alpha1.ModelConnectionSpec{
			Provider: "openrouter", Protocol: "openai-chat",
			Endpoint: srv.URL + "/api/v1/chat/completions", AllowInsecure: true,
			Models: []string{"zzz-target-model"},
		},
	}

	r, cl := newModelConnectionTestReconciler(t, conn)
	r.AllowPrivateOrigins = map[string]bool{srv.URL: true}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "big-catalog"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var got sympoziumv1alpha1.ModelConnection
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "big-catalog"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	assertCondition(t, got.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition, metav1.ConditionTrue, "Verified")
	if len(got.Status.DiscoveredModels) != maxDiscoveredModelsStatus {
		t.Fatalf("DiscoveredModels len = %d, want %d", len(got.Status.DiscoveredModels), maxDiscoveredModelsStatus)
	}
}
