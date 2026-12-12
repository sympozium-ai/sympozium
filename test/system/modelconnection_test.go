//go:build system

package system_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
)

func TestModelConnectionCRDPrintColumnsAndStatusSubresource(t *testing.T) {
	var crd apiextensionsv1.CustomResourceDefinition
	if err := k8sClient.Get(testCtx, client.ObjectKey{Name: "modelconnections.sympozium.ai"}, &crd); err != nil {
		t.Fatalf("get ModelConnection CRD: %v", err)
	}
	if len(crd.Spec.Versions) == 0 {
		t.Fatal("ModelConnection CRD has no versions")
	}
	v := crd.Spec.Versions[0]
	if v.Subresources == nil || v.Subresources.Status == nil {
		t.Fatal("ModelConnection CRD must enable status subresource")
	}
	cols := map[string]string{}
	for _, col := range v.AdditionalPrinterColumns {
		cols[col.Name] = col.JSONPath
	}
	for _, want := range []string{"Provider", "Protocol", "Ready", "Reason", "Age"} {
		if cols[want] == "" {
			t.Errorf("missing printer column %q in %v", want, cols)
		}
	}
}

func TestModelConnectionReconciledAndSurfacedViaAPI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"qwen3-8b"},{"id":"llama3"}]}`)
	}))
	defer srv.Close()
	allowTestModelConnectionOrigin(t, srv.URL)

	ns := createTestNamespace(t)
	name := "sys-mc-verified"

	body := map[string]any{
		"name": name,
		"spec": map[string]any{
			"provider":      "llama-server",
			"protocol":      "openai-chat",
			"endpoint":      srv.URL + "/v1/chat/completions",
			"allowInsecure": true,
			"models":        []string{"qwen3-8b"},
		},
	}
	rec := httpDo(t, http.MethodPost, fmt.Sprintf("/api/v1/model-connections?namespace=%s", ns), body)
	requireStatus(t, rec, http.StatusCreated)

	t.Cleanup(func() {
		var mc sympoziumv1alpha1.ModelConnection
		if err := k8sClient.Get(testCtx, client.ObjectKey{Namespace: ns, Name: name}, &mc); err == nil {
			_ = k8sClient.Delete(testCtx, &mc)
		}
	})

	// Wait for ModelConnectionReconciler to mark the connection Ready=True.
	pollUntil(t, 15*time.Second, 200*time.Millisecond, func() bool {
		var mc sympoziumv1alpha1.ModelConnection
		if err := k8sClient.Get(testCtx, client.ObjectKey{Namespace: ns, Name: name}, &mc); err != nil {
			return false
		}
		c := meta.FindStatusCondition(mc.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition)
		return c != nil && c.Status == metav1.ConditionTrue && c.Reason == "Verified"
	})

	// Verify GET /api/v1/model-connections surfaces the status conditions and discoveredModels.
	listRec := httpDo(t, http.MethodGet, fmt.Sprintf("/api/v1/model-connections?namespace=%s", ns), nil)
	requireStatus(t, listRec, http.StatusOK)
	var listed []sympoziumv1alpha1.ModelConnection
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode listed model connections: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("listed %d connections, want 1", len(listed))
	}
	ready := meta.FindStatusCondition(listed[0].Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition)
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != "Verified" {
		t.Fatalf("API Ready condition = %+v, want True/Verified", ready)
	}
	if len(listed[0].Status.DiscoveredModels) != 2 {
		t.Fatalf("API DiscoveredModels = %v, want 2 models", listed[0].Status.DiscoveredModels)
	}

	// Updating spec.models to an unlisted model must trigger re-reconciliation:
	// Compatible flips to False (ModelNotFound) while Ready stays True
	// (ModelNotAdvertised) so aliases and proxy-served models are not marked
	// unavailable.
	var current sympoziumv1alpha1.ModelConnection
	if err := k8sClient.Get(testCtx, client.ObjectKey{Namespace: ns, Name: name}, &current); err != nil {
		t.Fatalf("get connection for update: %v", err)
	}
	current.Spec.Models = []string{"not-served-model"}
	if err := k8sClient.Update(testCtx, &current); err != nil {
		t.Fatalf("update connection spec: %v", err)
	}

	pollUntil(t, 15*time.Second, 200*time.Millisecond, func() bool {
		var mc sympoziumv1alpha1.ModelConnection
		if err := k8sClient.Get(testCtx, client.ObjectKey{Namespace: ns, Name: name}, &mc); err != nil {
			return false
		}
		ready := meta.FindStatusCondition(mc.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition)
		reach := meta.FindStatusCondition(mc.Status.Conditions, sympoziumv1alpha1.ModelConnectionReachableCondition)
		compat := meta.FindStatusCondition(mc.Status.Conditions, sympoziumv1alpha1.ModelConnectionCompatibleCondition)
		return ready != nil && ready.Status == metav1.ConditionTrue && ready.Reason == "ModelNotAdvertised" &&
			reach != nil && reach.Status == metav1.ConditionTrue &&
			compat != nil && compat.Status == metav1.ConditionFalse && compat.Reason == "ModelNotFound"
	})
}

func TestModelConnectionPrivateOriginBlockedByDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"secret-local"}]}`)
	}))
	defer srv.Close()
	// Deliberately do NOT call allowTestModelConnectionOrigin.

	ns := createTestNamespace(t)
	name := "sys-mc-unapproved-private"

	body := map[string]any{
		"name": name,
		"spec": map[string]any{
			"provider":      "llama-server",
			"protocol":      "openai-chat",
			"endpoint":      srv.URL + "/v1/chat/completions",
			"allowInsecure": true,
			"models":        []string{"secret-local"},
		},
	}
	rec := httpDo(t, http.MethodPost, fmt.Sprintf("/api/v1/model-connections?namespace=%s", ns), body)
	requireStatus(t, rec, http.StatusCreated)

	t.Cleanup(func() {
		var mc sympoziumv1alpha1.ModelConnection
		if err := k8sClient.Get(testCtx, client.ObjectKey{Namespace: ns, Name: name}, &mc); err == nil {
			_ = k8sClient.Delete(testCtx, &mc)
		}
	})

	pollUntil(t, 15*time.Second, 200*time.Millisecond, func() bool {
		var mc sympoziumv1alpha1.ModelConnection
		if err := k8sClient.Get(testCtx, client.ObjectKey{Namespace: ns, Name: name}, &mc); err != nil {
			return false
		}
		ready := meta.FindStatusCondition(mc.Status.Conditions, sympoziumv1alpha1.ModelConnectionReadyCondition)
		return ready != nil && ready.Status == metav1.ConditionFalse && ready.Reason == "PrivateOriginNotApproved"
	})
}
