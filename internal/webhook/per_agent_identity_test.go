package webhook

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sympoziumv1alpha1 "github.com/sympozium-ai/sympozium/api/v1alpha1"
)

// Run-only RBAC is refused at admission, not just skipped by the controller,
// for an Agent whose runs share one ServiceAccount.
func TestPolicyEnforcer_PerAgentRefusesRunOnlyRBAC(t *testing.T) {
	scheme := newTestScheme(t)
	configMapRule := sympoziumv1alpha1.RBACRule{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}}

	for name, tc := range map[string]struct {
		mode        string
		declared    bool
		mutate      func(*sympoziumv1alpha1.AgentRun)
		wantAllowed bool
		wantMessage string
	}{
		"canary on PerAgent": {
			mode:        sympoziumv1alpha1.ServiceAccountModePerAgent,
			mutate:      func(r *sympoziumv1alpha1.AgentRun) { r.Spec.CanaryMode = true },
			wantMessage: "canaryMode",
		},
		"run-level lifecycle RBAC on PerAgent": {
			mode: sympoziumv1alpha1.ServiceAccountModePerAgent,
			mutate: func(r *sympoziumv1alpha1.AgentRun) {
				r.Spec.Lifecycle = &sympoziumv1alpha1.LifecycleHooks{RBAC: []sympoziumv1alpha1.RBACRule{configMapRule}}
			},
			wantMessage: "run-level RBAC",
		},
		"lifecycle RBAC the Agent declares": {
			mode:     sympoziumv1alpha1.ServiceAccountModePerAgent,
			declared: true,
			mutate: func(r *sympoziumv1alpha1.AgentRun) {
				r.Spec.Lifecycle = &sympoziumv1alpha1.LifecycleHooks{RBAC: []sympoziumv1alpha1.RBACRule{configMapRule}}
			},
			wantAllowed: true,
		},
		"canary on PerRun": {
			mode:        sympoziumv1alpha1.ServiceAccountModePerRun,
			mutate:      func(r *sympoziumv1alpha1.AgentRun) { r.Spec.CanaryMode = true },
			wantAllowed: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			instance := newTestInstance("inst", "default", "")
			instance.Spec.Identity = &sympoziumv1alpha1.AgentIdentitySpec{ServiceAccount: &sympoziumv1alpha1.AgentServiceAccountSpec{Mode: tc.mode}}
			if tc.declared {
				instance.Spec.Agents.Default.Lifecycle = &sympoziumv1alpha1.LifecycleHooks{RBAC: []sympoziumv1alpha1.RBACRule{configMapRule}}
			}
			run := newCapabilityRunFor("inst")
			tc.mutate(run)

			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build()
			pe := &PolicyEnforcer{Client: cl, Log: logr.Discard(), Decoder: decoderFor(t, scheme)}
			resp := pe.Handle(context.Background(), admissionCreateRequest(t, run))

			if resp.Allowed != tc.wantAllowed {
				t.Fatalf("allowed = %v (%v), want %v", resp.Allowed, resp.Result, tc.wantAllowed)
			}
			if tc.wantMessage != "" && (resp.Result == nil || !strings.Contains(resp.Result.Message, tc.wantMessage)) {
				t.Fatalf("message = %v, want it to mention %q", resp.Result, tc.wantMessage)
			}
		})
	}
}

func newCapabilityRunFor(agent string) *sympoziumv1alpha1.AgentRun {
	run := &sympoziumv1alpha1.AgentRun{}
	run.Name, run.Namespace = "r", "default"
	run.Spec.AgentRef = agent
	run.Spec.Task = sympoziumv1alpha1.NewStringTask("x")
	return run
}
