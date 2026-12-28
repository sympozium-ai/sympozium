package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
	"github.com/sympozium-ai/sympozium/internal/controller"
)

func newInstanceTestServer(t *testing.T) (*Server, *runtime.Scheme) {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := sympoziumv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add sympozium scheme: %v", err)
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sympoziumv1alpha1.Agent{}).
		Build()

	return NewServer(cl, nil, nil, logr.Discard()), scheme
}

func TestCreateAgentNativeToolDefaultsRoundTrip(t *testing.T) {
	srv, _ := newInstanceTestServer(t)
	body := `{"name":"native-wizard","provider":"deepseek","model":"deepseek-chat","runtimeRef":"native","skills":[],"execution":{"backend":"celln","executionLifecycle":"enduring","provider":"deepseek","model":"deepseek-chat","cellnSelection":{"runtimeRef":"native","toolRefs":[{"name":"workspace-read","revision":"v1"}]},"enduring":{"leaseSeconds":600,"maxTurns":8,"maxModelRequests":24,"maxOutputTokens":8192}}}`
	rec := httptest.NewRecorder()
	srv.buildMux(nil, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents?namespace=default", bytes.NewBufferString(body)))
	if rec.Code >= 300 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var agent sympoziumv1alpha1.Agent
	if err := srv.client.Get(context.Background(), types.NamespacedName{Name: "native-wizard", Namespace: "default"}, &agent); err != nil {
		t.Fatal(err)
	}
	if agent.Spec.Execution == nil || agent.Spec.Execution.CellnSelection.ToolRefs[0].Revision != "v1" || agent.Spec.Memory.Enabled || len(agent.Spec.Skills) != 0 || len(agent.Spec.AuthRefs) != 0 {
		t.Fatalf("native defaults not preserved: %+v", agent.Spec)
	}
	var secrets corev1.SecretList
	if err := srv.client.List(context.Background(), &secrets); err != nil || len(secrets.Items) != 0 {
		t.Fatalf("native wizard created credentials: %v, count=%d", err, len(secrets.Items))
	}
	var sessions sympoziumv1alpha1.HarnessSessionList
	if err := srv.client.List(context.Background(), &sessions); err != nil || len(sessions.Items) != 0 {
		t.Fatalf("native wizard created OCI session: %v, count=%d", err, len(sessions.Items))
	}
	// A plain request must inherit the saved plane, lifecycle and exact tools.
	rec = httptest.NewRecorder()
	srv.buildMux(nil, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/runs?namespace=default", bytes.NewBufferString(`{"agentRef":"native-wizard","task":"Read the workspace"}`)))
	if rec.Code >= 300 {
		t.Fatalf("run: %d %s", rec.Code, rec.Body.String())
	}
	var run sympoziumv1alpha1.AgentRun
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	if run.Spec.Backend != "celln" || run.Spec.ExecutionLifecycle != "enduring" || run.Spec.CellnSelection == nil || run.Spec.CellnSelection.ToolRefs[0].Revision != "v1" {
		t.Fatalf("run lost wizard defaults: %+v", run.Spec)
	}
}

func TestCreateAgentInvalidNativeSkillsDoesNotWriteSecret(t *testing.T) {
	srv, _ := newInstanceTestServer(t)
	rec := httptest.NewRecorder()
	srv.buildMux(nil, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents?namespace=default", bytes.NewBufferString(`{"name":"invalid-native","provider":"deepseek","model":"deepseek-chat","apiKey":"test-not-a-real-key","skills":[{"skillPackRef":"k8s-ops"}],"execution":{"backend":"celln","cellnSelection":{"toolRefs":[]}}}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400: %d %s", rec.Code, rec.Body.String())
	}
	var secrets corev1.SecretList
	if err := srv.client.List(context.Background(), &secrets); err != nil || len(secrets.Items) != 0 {
		t.Fatalf("invalid request wrote credentials: %v, count=%d", err, len(secrets.Items))
	}
}

// TestCreateAgent_ProviderSecretKeyIsInjected pins the writer (providerEnvKey)
// to the injector (the controller's auth secret allowlist): a credential the
// apiserver stores under a key the controller does not mount never reaches the
// agent container, and the provider answers 401 (#627).
func TestCreateAgent_ProviderSecretKeyIsInjected(t *testing.T) {
	for _, provider := range []string{"openai", "anthropic", "azure-openai", "custom", "ollama", "openrouter", "trustedrouter", "mistral", "groq", "deepseek", "google"} {
		t.Run(provider, func(t *testing.T) {
			srv, _ := newInstanceTestServer(t)
			body, _ := json.Marshal(CreateInstanceRequest{
				Name:     "keyed-" + provider,
				Provider: provider,
				Model:    "some-model",
				BaseURL:  "https://models.example.com/v1",
				APIKey:   "test-not-a-real-key",
			})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents?namespace=default", bytes.NewReader(body))
			rec := httptest.NewRecorder()
			srv.buildMux(nil, nil).ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			var inst sympoziumv1alpha1.Agent
			if err := srv.client.Get(req.Context(), types.NamespacedName{Name: "keyed-" + provider, Namespace: "default"}, &inst); err != nil {
				t.Fatal(err)
			}
			if len(inst.Spec.AuthRefs) != 1 {
				t.Fatalf("AuthRefs = %#v, want the auto-created credentials secret", inst.Spec.AuthRefs)
			}
			var secret corev1.Secret
			if err := srv.client.Get(req.Context(), types.NamespacedName{Name: inst.Spec.AuthRefs[0].Secret, Namespace: "default"}, &secret); err != nil {
				t.Fatalf("get credentials secret: %v", err)
			}
			// The fake client does not convert stringData to data on persist.
			keys := map[string]string{}
			for k, v := range secret.Data {
				keys[k] = string(v)
			}
			for k, v := range secret.StringData {
				keys[k] = v
			}
			if len(keys) != 1 {
				t.Fatalf("secret keys = %v, want exactly one", keys)
			}
			for k, v := range keys {
				if !controller.IsAllowedAuthSecretKey(k) {
					t.Errorf("secret key %q is not mounted by the controller, the agent would run without its credential", k)
				}
				if v != "test-not-a-real-key" {
					t.Errorf("secret[%q] = %q, want the submitted API key", k, v)
				}
			}
		})
	}
}

func TestInstallDefaultRuntimes(t *testing.T) {
	policy := &sympoziumv1alpha1.SympoziumPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "harness-examples", Namespace: "sympozium-system", Labels: map[string]string{"sympozium.ai/harness-example": "true"}},
		Spec:       sympoziumv1alpha1.SympoziumPolicySpec{HarnessPolicy: &sympoziumv1alpha1.HarnessPolicySpec{Enabled: true}},
	}
	runtime := &sympoziumv1alpha1.AgentRuntime{
		ObjectMeta: metav1.ObjectMeta{Name: "pi-v0-84-4", Namespace: "sympozium-system", Labels: map[string]string{"sympozium.ai/harness-example": "true"}},
		Spec:       sympoziumv1alpha1.AgentRuntimeSpec{Image: "ghcr.io/sympozium-ai/harness-adapters/pi@sha256:1234", ContractVersion: "v1alpha2", Session: &sympoziumv1alpha1.AgentRuntimeSession{Protocol: "openai-chat", Port: 8080}},
	}
	oneShot := &sympoziumv1alpha1.AgentRuntime{
		ObjectMeta: metav1.ObjectMeta{Name: "hermes-oneshot", Namespace: "sympozium-system", Labels: map[string]string{"sympozium.ai/harness-example": "true"}},
		Spec:       sympoziumv1alpha1.AgentRuntimeSpec{Image: "ghcr.io/sympozium-ai/harness-adapters/hermes@sha256:5678", ContractVersion: "v1alpha1"},
	}
	srv, cl := newTestServer(t, policy, runtime, oneShot)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/runtimes/install-defaults?namespace=team-a", nil)
	rec := httptest.NewRecorder()
	srv.buildMux(nil, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var response InstallDefaultRuntimesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Copied) != 2 {
		t.Fatalf("copied = %v, want policy and runtime", response.Copied)
	}
	var installed sympoziumv1alpha1.AgentRuntime
	if err := cl.Get(context.Background(), types.NamespacedName{Name: runtime.Name, Namespace: "team-a"}, &installed); err != nil {
		t.Fatalf("get installed runtime: %v", err)
	}
	if installed.Spec.Image != runtime.Spec.Image {
		t.Fatalf("image = %q, want %q", installed.Spec.Image, runtime.Spec.Image)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: oneShot.Name, Namespace: "team-a"}, &sympoziumv1alpha1.AgentRuntime{}); err == nil {
		t.Fatal("one-shot runtime was copied by the persistent default installer")
	}

	// Installation is idempotent and must not replace namespaced objects.
	rec = httptest.NewRecorder()
	srv.buildMux(nil, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("second status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.AlreadyPresent) != 2 {
		t.Fatalf("alreadyPresent = %v, want policy and runtime", response.AlreadyPresent)
	}
}

func TestCreateInstance_AutoStartsPersistentHarnessSession(t *testing.T) {
	srv, _ := newInstanceTestServer(t)
	runtime := &sympoziumv1alpha1.AgentRuntime{ObjectMeta: metav1.ObjectMeta{Name: "pi-session", Namespace: "default"}, Spec: sympoziumv1alpha1.AgentRuntimeSpec{ContractVersion: "v1alpha2", Session: &sympoziumv1alpha1.AgentRuntimeSession{Protocol: "openai-chat", Port: 8080}}}
	if err := srv.client.Create(t.Context(), runtime); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(CreateInstanceRequest{Name: "persistent-agent", Provider: "lm-studio", Model: "local", BaseURL: "http://model.local/v1", RuntimeRef: runtime.Name})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents?namespace=default", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	srv.buildMux(nil, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var session sympoziumv1alpha1.HarnessSession
	if err := srv.client.Get(t.Context(), types.NamespacedName{Name: "persistent-agent-chat", Namespace: "default"}, &session); err != nil {
		t.Fatalf("get auto-created session: %v", err)
	}
	if session.Spec.AgentRef != "persistent-agent" || session.Spec.RuntimeRef != runtime.Name || session.Spec.DesiredState != "running" {
		t.Fatalf("unexpected session: %#v", session.Spec)
	}
	if len(session.OwnerReferences) != 1 || session.OwnerReferences[0].Kind != "Agent" || session.OwnerReferences[0].Name != "persistent-agent" {
		t.Fatalf("auto-created session is not owned by its Agent: %#v", session.OwnerReferences)
	}
}

func TestCreateInstance_NoHardcodedOTLPEndpoint(t *testing.T) {
	srv, _ := newInstanceTestServer(t)

	body, _ := json.Marshal(CreateInstanceRequest{
		Name:       "test-adhoc",
		Provider:   "lm-studio",
		Model:      "qwen/qwen3.5-35b-a3b",
		RuntimeRef: "pi-v0-84-4",
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents?namespace=default", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.buildMux(nil, nil).ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201, body = %s", rec.Code, rec.Body.String())
	}

	// Retrieve the created instance from the fake client and verify.
	var inst sympoziumv1alpha1.Agent
	if err := srv.client.Get(req.Context(), types.NamespacedName{Name: "test-adhoc", Namespace: "default"}, &inst); err != nil {
		t.Fatalf("failed to get created instance: %v", err)
	}

	if inst.Spec.Observability == nil {
		t.Fatal("expected Observability spec to be set")
	}
	if !inst.Spec.Observability.Enabled {
		t.Error("expected Observability.Enabled = true")
	}
	if inst.Spec.Observability.OTLPEndpoint != "" {
		t.Errorf("expected empty OTLPEndpoint (should not be hardcoded), got %q", inst.Spec.Observability.OTLPEndpoint)
	}
	if inst.Spec.Observability.OTLPProtocol != "" {
		t.Errorf("expected empty OTLPProtocol (should not be hardcoded), got %q", inst.Spec.Observability.OTLPProtocol)
	}
	if inst.Spec.RuntimeRef != "pi-v0-84-4" {
		t.Errorf("RuntimeRef = %q, want Agent-level harness selection preserved", inst.Spec.RuntimeRef)
	}
	if len(inst.Spec.AuthRefs) != 1 || inst.Spec.AuthRefs[0].Provider != "lm-studio" {
		t.Fatalf("AuthRefs = %#v, want scoped local harness compatibility secret", inst.Spec.AuthRefs)
	}
	var secret corev1.Secret
	if err := srv.client.Get(req.Context(), types.NamespacedName{Name: inst.Spec.AuthRefs[0].Secret, Namespace: "default"}, &secret); err != nil {
		t.Fatalf("get harness compatibility secret: %v", err)
	}
	got := string(secret.Data["OPENAI_API_KEY"])
	if got == "" {
		// The controller-runtime fake client does not perform the API server's
		// normal stringData-to-data conversion when a Secret is persisted.
		got = secret.StringData["OPENAI_API_KEY"]
	}
	if got != "local-no-key" {
		t.Errorf("OPENAI_API_KEY = %q, want compatibility value", got)
	}
	if got := secret.Labels["sympozium.ai/credential-kind"]; got != "harness-local-compatibility" {
		t.Errorf("credential-kind label = %q", got)
	}
}

func TestCreateInstance_KeylessBuiltInAgentDoesNotCreateCompatibilitySecret(t *testing.T) {
	srv, _ := newInstanceTestServer(t)
	body, _ := json.Marshal(CreateInstanceRequest{
		Name:     "builtin-local",
		Provider: "lm-studio",
		Model:    "qwen-local",
		BaseURL:  "http://models.local/v1",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents?namespace=default", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	srv.buildMux(nil, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var inst sympoziumv1alpha1.Agent
	if err := srv.client.Get(req.Context(), types.NamespacedName{Name: "builtin-local", Namespace: "default"}, &inst); err != nil {
		t.Fatal(err)
	}
	if len(inst.Spec.AuthRefs) != 0 {
		t.Fatalf("AuthRefs = %#v, built-in keyless Agent must not receive harness compatibility credentials", inst.Spec.AuthRefs)
	}
	var secret corev1.Secret
	err := srv.client.Get(req.Context(), types.NamespacedName{Name: "builtin-local-harness-local-key", Namespace: "default"}, &secret)
	if err == nil {
		t.Fatal("built-in Agent unexpectedly created a harness compatibility Secret")
	}
}

func TestPatchAgent_RuntimeRef(t *testing.T) {
	srv, _ := newInstanceTestServer(t)
	agent := &sympoziumv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "runtime-agent", Namespace: "default"},
		Spec: sympoziumv1alpha1.AgentSpec{Agents: sympoziumv1alpha1.AgentsSpec{
			Default: sympoziumv1alpha1.AgentConfig{Model: "local", BaseURL: "http://llm.local/v1"},
		}},
	}
	if err := srv.client.Create(t.Context(), agent); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/runtime-agent", bytes.NewBufferString(`{"runtimeRef":"reference-v1"}`))
	rec := httptest.NewRecorder()
	srv.buildMux(nil, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got sympoziumv1alpha1.Agent
	if err := srv.client.Get(t.Context(), types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.RuntimeRef != "reference-v1" {
		t.Errorf("runtimeRef = %q, want reference-v1", got.Spec.RuntimeRef)
	}
}
