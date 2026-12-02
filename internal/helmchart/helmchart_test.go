package helmchart

import (
	"encoding/base64"
	"io"
	"strings"
	"testing"
	"unicode"

	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

func TestDefaultPostgresMCPServerStartsSuspended(t *testing.T) {
	ch, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	values, err := chartutil.ToRenderValues(ch, map[string]any{}, chartutil.ReleaseOptions{
		Name:      "sympozium",
		Namespace: "test-system",
		IsInstall: true,
	}, chartutil.DefaultCapabilities)
	if err != nil {
		t.Fatalf("ToRenderValues() error = %v", err)
	}

	rendered, err := engine.Render(ch, values)
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	manifest, ok := rendered["sympozium/templates/default-mcp-servers.yaml"]
	if !ok {
		t.Fatal("default MCP server manifest was not rendered")
	}

	decoder := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		var object struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Suspended bool `json:"suspended"`
			} `json:"spec"`
		}
		if err := decoder.Decode(&object); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("decode rendered manifest: %v", err)
		}
		if object.Kind == "MCPServer" && object.Metadata.Name == "postgres" {
			if !object.Spec.Suspended {
				t.Fatal("default postgres MCPServer must be suspended until DATABASE_URI is configured")
			}
			return
		}
	}

	t.Fatal("rendered chart does not contain the default postgres MCPServer")
}

func renderChart(t *testing.T, overrides map[string]any) map[string]string {
	t.Helper()
	ch, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	values, err := chartutil.ToRenderValues(ch, overrides, chartutil.ReleaseOptions{
		Name:      "sympozium",
		Namespace: "sympozium-system",
		IsInstall: true,
	}, chartutil.DefaultCapabilities)
	if err != nil {
		t.Fatalf("ToRenderValues() error = %v", err)
	}
	rendered, err := engine.Render(ch, values)
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	return rendered
}

func TestChannelNATSAuthChartWiring(t *testing.T) {
	rendered := renderChart(t, map[string]any{})

	// 1. nats-auth-secret generates a letter-prefixed channel-password.
	var authSecret corev1.Secret
	if err := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(rendered["sympozium/templates/nats-auth-secret.yaml"]), 4096).Decode(&authSecret); err != nil {
		t.Fatalf("decode nats-auth-secret: %v", err)
	}
	for _, key := range []string{"control-password", "bridge-password", "channel-password"} {
		raw, ok := authSecret.Data[key]
		if !ok || len(raw) == 0 {
			t.Fatalf("nats-auth-secret missing %q", key)
		}
		if !unicode.IsLetter(rune(raw[0])) {
			t.Errorf("nats-auth-secret[%q] must start with a letter for bare $VAR in nats.conf, got %q", key, base64.StdEncoding.EncodeToString(raw))
		}
	}

	// 2. nats-config defines the subject-scoped sympozium-channel user.
	var natsConfig corev1.ConfigMap
	if err := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(rendered["sympozium/templates/nats-config.yaml"]), 4096).Decode(&natsConfig); err != nil {
		t.Fatalf("decode nats-config: %v", err)
	}
	conf := natsConfig.Data["nats.conf"]
	for _, want := range []string{
		`user: "sympozium-channel"`,
		`password: $NATS_CHANNEL_PASSWORD`,
		`"sympozium.channel.message.received"`,
		`"sympozium.channel.health.update"`,
		`"sympozium.channel.message.send"`,
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("nats.conf missing %q:\n%s", want, conf)
		}
	}

	// 3. nats-deployment injects NATS_CHANNEL_PASSWORD from sympozium-nats-auth.
	var natsDeploy appsv1.Deployment
	if err := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(rendered["sympozium/templates/nats-deployment.yaml"]), 4096).Decode(&natsDeploy); err != nil {
		t.Fatalf("decode nats-deployment: %v", err)
	}
	var foundNATSEnv bool
	for _, ev := range natsDeploy.Spec.Template.Spec.Containers[0].Env {
		if ev.Name == "NATS_CHANNEL_PASSWORD" && ev.ValueFrom != nil && ev.ValueFrom.SecretKeyRef != nil && ev.ValueFrom.SecretKeyRef.Key == "channel-password" {
			foundNATSEnv = true
		}
	}
	if !foundNATSEnv {
		t.Fatal("nats Deployment missing NATS_CHANNEL_PASSWORD SecretKeyRef to channel-password")
	}

	// 4. controller-deployment injects NATS_CHANNEL_USERNAME and NATS_CHANNEL_PASSWORD.
	var ctrlDeploy appsv1.Deployment
	if err := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(rendered["sympozium/templates/controller-deployment.yaml"]), 4096).Decode(&ctrlDeploy); err != nil {
		t.Fatalf("decode controller-deployment: %v", err)
	}
	var hasUser, hasPass bool
	for _, ev := range ctrlDeploy.Spec.Template.Spec.Containers[0].Env {
		if ev.Name == "NATS_CHANNEL_USERNAME" && ev.Value == "sympozium-channel" {
			hasUser = true
		}
		if ev.Name == "NATS_CHANNEL_PASSWORD" && ev.ValueFrom != nil && ev.ValueFrom.SecretKeyRef != nil && ev.ValueFrom.SecretKeyRef.Key == "channel-password" {
			hasPass = true
		}
	}
	if !hasUser || !hasPass {
		t.Fatalf("controller Deployment missing channel NATS env (hasUser=%v, hasPass=%v)", hasUser, hasPass)
	}
}

func findNetworkPolicy(t *testing.T, manifest, name string) *networkingv1.NetworkPolicy {
	t.Helper()
	dec := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		var np networkingv1.NetworkPolicy
		if err := dec.Decode(&np); err != nil {
			if err == io.EOF {
				return nil
			}
			t.Fatalf("decode NetworkPolicy: %v", err)
		}
		if np.Kind == "NetworkPolicy" && np.Name == name {
			return &np
		}
	}
}

func TestNATSIngressNetworkPolicy(t *testing.T) {
	t.Run("default cluster-wide selects NATS pod and allows control plane + Sympozium workloads", func(t *testing.T) {
		rendered := renderChart(t, map[string]any{})
		np := findNetworkPolicy(t, rendered["sympozium/templates/network-policies.yaml"], "sympozium-nats-allow-ingress")
		if np == nil {
			t.Fatal("sympozium-nats-allow-ingress NetworkPolicy not rendered")
		}
		if np.Spec.PodSelector.MatchLabels["app.kubernetes.io/component"] != "nats" {
			t.Fatalf("podSelector = %#v, want app.kubernetes.io/component=nats", np.Spec.PodSelector)
		}
		if len(np.Spec.PolicyTypes) != 1 || np.Spec.PolicyTypes[0] != networkingv1.PolicyTypeIngress {
			t.Fatalf("policyTypes = %#v, want [Ingress]", np.Spec.PolicyTypes)
		}
		if len(np.Spec.Ingress) != 2 {
			t.Fatalf("got %d ingress rules, want 2", len(np.Spec.Ingress))
		}
		// Rule 0: sympozium-system namespace on ports 4222 and 8222.
		if got := np.Spec.Ingress[0].From[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]; got != "sympozium-system" {
			t.Errorf("control-plane namespace selector = %q, want sympozium-system", got)
		}
		if len(np.Spec.Ingress[0].Ports) != 2 {
			t.Errorf("control-plane rule ports = %#v, want 4222 and 8222", np.Spec.Ingress[0].Ports)
		}
		// Rule 1: Sympozium workload pods across any namespace (no hardcoded default) on port 4222.
		peer := np.Spec.Ingress[1].From[0]
		if peer.NamespaceSelector == nil || len(peer.NamespaceSelector.MatchLabels) != 0 {
			t.Errorf("cluster-wide workload rule should allow any namespace carrying Sympozium pods, got %#v", peer.NamespaceSelector)
		}
		if peer.PodSelector == nil || len(peer.PodSelector.MatchExpressions) != 1 || peer.PodSelector.MatchExpressions[0].Key != "sympozium.ai/component" {
			t.Errorf("workload rule podSelector = %#v, want sympozium.ai/component In [...]", peer.PodSelector)
		}
	})

	t.Run("controller.watchNamespace scopes workload ingress to watched namespace", func(t *testing.T) {
		rendered := renderChart(t, map[string]any{
			"controller": map[string]any{"watchNamespace": "agents"},
		})
		np := findNetworkPolicy(t, rendered["sympozium/templates/network-policies.yaml"], "sympozium-nats-allow-ingress")
		if np == nil {
			t.Fatal("sympozium-nats-allow-ingress NetworkPolicy not rendered")
		}
		if got := np.Spec.Ingress[1].From[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]; got != "agents" {
			t.Errorf("watched namespace selector = %q, want agents", got)
		}
	})

	t.Run("custom natsAllowedNamespaceSelector overrides default workload namespace selector", func(t *testing.T) {
		rendered := renderChart(t, map[string]any{
			"networkPolicies": map[string]any{
				"natsAllowedNamespaceSelector": map[string]any{
					"matchLabels": map[string]any{"sympozium.ai/agents": "enabled"},
				},
			},
		})
		np := findNetworkPolicy(t, rendered["sympozium/templates/network-policies.yaml"], "sympozium-nats-allow-ingress")
		if np == nil {
			t.Fatal("sympozium-nats-allow-ingress NetworkPolicy not rendered")
		}
		if got := np.Spec.Ingress[1].From[0].NamespaceSelector.MatchLabels["sympozium.ai/agents"]; got != "enabled" {
			t.Errorf("custom namespace selector = %q, want enabled", got)
		}
	})

	t.Run("omitted when nats.enabled=false or networkPolicies.enabled=false", func(t *testing.T) {
		for name, overrides := range map[string]map[string]any{
			"nats disabled":            {"nats": map[string]any{"enabled": false}},
			"networkPolicies disabled": {"networkPolicies": map[string]any{"enabled": false}},
		} {
			rendered := renderChart(t, overrides)
			if np := findNetworkPolicy(t, rendered["sympozium/templates/network-policies.yaml"], "sympozium-nats-allow-ingress"); np != nil {
				t.Errorf("%s: unexpectedly rendered sympozium-nats-allow-ingress", name)
			}
		}
	})
}
