package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
)

func TestAgentRuntime_CellnReadinessIsIndependent(t *testing.T) {
	for _, tc := range []struct {
		name          string
		image         string
		profile       bool
		wantOCI       bool
		wantOCIReason string
		wantReason    string
	}{
		{"oci only", runtimeTestImage, false, true, "Validated", "NotConfigured"},
		{"dual profile", runtimeTestImage, true, true, "Validated", "VerificationUnavailable"},
		{"celln cannot rescue invalid OCI", "mutable:latest", true, false, "Invalid", "VerificationUnavailable"},
		{"celln only is accepted without an OCI adapter", "", true, false, "NotApplicable", "VerificationUnavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := sympoziumv1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			obj := runtimeSpec(tc.image)
			obj.Name, obj.Namespace, obj.Generation = "runtime", "tenant", 7
			if tc.profile {
				obj.Spec.Celln = &sympoziumv1alpha1.AgentRuntimeCellnProfile{Revision: "v1"}
			}
			// Informational conformance and stale status are not Celln approval.
			obj.Spec.Conformance = &sympoziumv1alpha1.AgentRuntimeConformance{Status: "conformant"}
			obj.Status.Conditions = []metav1.Condition{{Type: "CellnReady", Status: metav1.ConditionTrue, Reason: "Forged", ObservedGeneration: 6, LastTransitionTime: metav1.Now()}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj).WithObjects(obj).Build()
			r := &AgentRuntimeReconciler{Client: c, Scheme: scheme, Log: logr.Discard()}
			key := types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}
			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
			var got sympoziumv1alpha1.AgentRuntime
			if err := c.Get(context.Background(), key, &got); err != nil {
				t.Fatal(err)
			}
			if meta.IsStatusConditionTrue(got.Status.Conditions, "Ready") != tc.wantOCI {
				t.Fatalf("OCI readiness changed: %+v", got.Status)
			}
			if oci := meta.FindStatusCondition(got.Status.Conditions, "Ready"); oci == nil || oci.Reason != tc.wantOCIReason {
				t.Fatalf("OCI condition reason = %+v, want %q", oci, tc.wantOCIReason)
			}
			cond := meta.FindStatusCondition(got.Status.Conditions, "CellnReady")
			if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != tc.wantReason || cond.ObservedGeneration != 7 {
				t.Fatalf("Celln condition did not fail closed at current generation: %+v", cond)
			}
		})
	}
}

const runtimeTestImage = "ghcr.io/acme/my-harness@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func runtimeSpec(image string, capabilities ...string) *sympoziumv1alpha1.AgentRuntime {
	return &sympoziumv1alpha1.AgentRuntime{
		Spec: sympoziumv1alpha1.AgentRuntimeSpec{
			Image:        image,
			Capabilities: capabilities,
		},
	}
}

func TestAgentRuntime_Validate_AcceptsDigestPinned(t *testing.T) {
	r := &AgentRuntimeReconciler{}
	digest, reason := r.validate(runtimeSpec(runtimeTestImage, "persona", "toolFilter"))
	if reason != "" {
		t.Fatalf("validate returned reason %q, want empty", reason)
	}
	if digest != "sha256:"+strings.Repeat("a", 64) {
		t.Fatalf("validate returned digest %q", digest)
	}
}

func TestAgentRuntime_Validate_RejectsUnpinnedImage(t *testing.T) {
	r := &AgentRuntimeReconciler{}
	for _, image := range []string{"ghcr.io/acme/my-harness:v1", "ghcr.io/acme/my-harness"} {
		if _, reason := r.validate(runtimeSpec(image)); reason == "" {
			t.Fatalf("validate(%q) accepted an unpinned image", image)
		}
	}
}

func TestAgentRuntime_Validate_AcceptsCellnNativeWithoutImage(t *testing.T) {
	runtime := runtimeSpec("")
	runtime.Spec.Celln = &sympoziumv1alpha1.AgentRuntimeCellnProfile{Revision: "v1"}
	digest, reason := (&AgentRuntimeReconciler{}).validate(runtime)
	if reason != "" || digest != "" {
		t.Fatalf("validate(celln-native) = (%q, %q), want (\"\", \"\")", digest, reason)
	}
}

func TestAgentRuntime_Validate_RejectsEmptyImageWithoutCelln(t *testing.T) {
	if _, reason := (&AgentRuntimeReconciler{}).validate(runtimeSpec("")); reason == "" {
		t.Fatal("validate(empty image without spec.celln) accepted; want rejection")
	}
}

func TestAgentRuntime_Validate_RejectsUnsupportedCapability(t *testing.T) {
	r := &AgentRuntimeReconciler{}
	for _, capability := range []string{"subagents", "outputSchema", "nonsense"} {
		if _, reason := r.validate(runtimeSpec(runtimeTestImage, capability)); reason == "" {
			t.Fatalf("validate(capability %q) accepted; want rejection", capability)
		}
	}
}

func TestAgentRuntime_Validate_AllowsSupportedCapabilities(t *testing.T) {
	r := &AgentRuntimeReconciler{}
	if _, reason := r.validate(runtimeSpec(runtimeTestImage, "persona", "toolFilter", "resume")); reason != "" {
		t.Fatalf("validate(persona,toolFilter,resume) returned reason %q", reason)
	}
}

// resume is the one-shot adapter's promise to resume its session between gate
// attempts. A v1alpha2 session runtime never
// runs an AgentRun, so declaring it there promises something nothing uses.
func TestAgentRuntime_Validate_RejectsResumeOnASessionRuntime(t *testing.T) {
	runtime := runtimeSpec(runtimeTestImage, "resume")
	runtime.Spec.ContractVersion = "v1alpha2"
	runtime.Spec.Session = &sympoziumv1alpha1.AgentRuntimeSession{Protocol: "openai-chat", Port: 8080}
	if _, reason := (&AgentRuntimeReconciler{}).validate(runtime); reason == "" {
		t.Fatal("validate(v1alpha2 + resume) accepted; want rejection")
	}
}

func TestAgentRuntime_Validate_RequiresSessionDescriptorForV1Alpha2(t *testing.T) {
	runtime := runtimeSpec(runtimeTestImage)
	runtime.Spec.ContractVersion = "v1alpha2"
	if _, reason := (&AgentRuntimeReconciler{}).validate(runtime); reason == "" {
		t.Fatal("v1alpha2 without session descriptor was accepted")
	}
	runtime.Spec.Session = &sympoziumv1alpha1.AgentRuntimeSession{Protocol: "openai-chat", Port: 8080}
	if _, reason := (&AgentRuntimeReconciler{}).validate(runtime); reason != "" {
		t.Fatalf("v1alpha2 session descriptor rejected: %s", reason)
	}
}

func TestAgentRuntime_Validate_HomeSizeLimit(t *testing.T) {
	r := &AgentRuntimeReconciler{}

	for _, raw := range []string{"64Mi", "512Mi", "2Gi"} {
		qty := resource.MustParse(raw)
		rt := runtimeSpec(runtimeTestImage, "persona")
		rt.Spec.HomeSizeLimit = &qty
		if _, reason := r.validate(rt); reason != "" {
			t.Fatalf("validate(homeSizeLimit=%s) rejected: %s", raw, reason)
		}
	}

	for _, raw := range []string{"0", "0Mi", "-256Mi"} {
		qty := resource.MustParse(raw)
		rt := runtimeSpec(runtimeTestImage, "persona")
		rt.Spec.HomeSizeLimit = &qty
		if _, reason := r.validate(rt); reason == "" {
			t.Fatalf("validate(homeSizeLimit=%s) accepted non-positive size; want rejection", raw)
		}
	}
}
