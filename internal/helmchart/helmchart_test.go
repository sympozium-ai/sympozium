package helmchart

import (
	"encoding/base64"
	"fmt"
	"io"
	"strings"
	"testing"
	"unicode"

	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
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

type fakeLookupProvider struct {
	client dynamic.Interface
}

func (p fakeLookupProvider) GetClientFor(apiVersion, kind string) (dynamic.NamespaceableResourceInterface, bool, error) {
	switch apiVersion + "/" + kind {
	case "v1/Secret":
		return p.client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}), true, nil
	case "v1/ConfigMap":
		return p.client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}), true, nil
	case "apps/v1/Deployment":
		return p.client.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}), true, nil
	default:
		return nil, false, fmt.Errorf("unexpected lookup %s %s", apiVersion, kind)
	}
}

func secretFixture(namespace, name string, data map[string]string) *unstructured.Unstructured {
	encoded := make(map[string]any, len(data))
	for k, v := range data {
		encoded[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]any{
				"name":      name,
				"namespace": namespace,
			},
			"data": encoded,
		},
	}
}

func renderChartWithCluster(t *testing.T, overrides map[string]any, isUpgrade bool, objects ...runtime.Object) map[string]string {
	t.Helper()
	ch, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	opts := chartutil.ReleaseOptions{
		Name:      "sympozium",
		Namespace: "sympozium-system",
		IsInstall: !isUpgrade,
		IsUpgrade: isUpgrade,
	}
	values, err := chartutil.ToRenderValues(ch, overrides, opts, chartutil.DefaultCapabilities)
	if err != nil {
		t.Fatalf("ToRenderValues() error = %v", err)
	}
	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "secrets"}:                    "SecretList",
		{Version: "v1", Resource: "configmaps"}:                 "ConfigMapList",
		{Group: "apps", Version: "v1", Resource: "deployments"}: "DeploymentList",
	}, objects...)
	rendered, err := engine.RenderWithClientProvider(ch, values, fakeLookupProvider{client: dyn})
	if err != nil {
		t.Fatalf("RenderWithClientProvider() error = %v", err)
	}
	return rendered
}

func findEnvVar(env []corev1.EnvVar, name string) (corev1.EnvVar, bool) {
	for _, ev := range env {
		if ev.Name == name {
			return ev, true
		}
	}
	return corev1.EnvVar{}, false
}

func projectedSecretKeys(deploy *appsv1.Deployment, volumeName string) (secretName string, keys map[string]bool) {
	keys = map[string]bool{}
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.Name != volumeName || v.Projected == nil {
			continue
		}
		for _, src := range v.Projected.Sources {
			if src.Secret == nil {
				continue
			}
			secretName = src.Secret.Name
			for _, item := range src.Secret.Items {
				keys[item.Key] = true
			}
		}
	}
	return secretName, keys
}

func assertChannelNATSAuthState(t *testing.T, rendered map[string]string, wantSecretName string, wantChannel bool) {
	t.Helper()

	var natsConfig corev1.ConfigMap
	if err := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(rendered["sympozium/templates/nats-config.yaml"]), 4096).Decode(&natsConfig); err != nil {
		t.Fatalf("decode nats-config: %v", err)
	}
	conf := natsConfig.Data["nats.conf"]
	for _, want := range []string{
		`user: "sympozium-control", password: $NATS_CONTROL_PASSWORD`,
		`user: "sympozium-bridge", password: $NATS_BRIDGE_PASSWORD`,
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("nats.conf missing %q:\n%s", want, conf)
		}
	}
	channelTokens := []string{
		`user: "sympozium-channel"`,
		`password: $NATS_CHANNEL_PASSWORD`,
		`"sympozium.channel.message.received"`,
		`"sympozium.channel.health.update"`,
		`"sympozium.channel.message.send"`,
	}
	if wantChannel {
		for _, want := range channelTokens {
			if !strings.Contains(conf, want) {
				t.Errorf("nats.conf missing %q:\n%s", want, conf)
			}
		}
	} else {
		for _, forbid := range []string{`user: "sympozium-channel"`, `$NATS_CHANNEL_PASSWORD`} {
			if strings.Contains(conf, forbid) {
				t.Errorf("nats.conf must not contain %q when channel account is disabled:\n%s", forbid, conf)
			}
		}
		if strings.Contains(conf, "}},\n  ]") {
			t.Errorf("nats.conf has trailing comma after omitting sympozium-channel:\n%s", conf)
		}
	}

	var natsDeploy appsv1.Deployment
	if err := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(rendered["sympozium/templates/nats-deployment.yaml"]), 4096).Decode(&natsDeploy); err != nil {
		t.Fatalf("decode nats-deployment: %v", err)
	}
	natsEnv := natsDeploy.Spec.Template.Spec.Containers[0].Env
	for _, tc := range []struct {
		envName string
		key     string
	}{
		{"NATS_CONTROL_PASSWORD", "control-password"},
		{"NATS_BRIDGE_PASSWORD", "bridge-password"},
	} {
		ev, ok := findEnvVar(natsEnv, tc.envName)
		if !ok || ev.ValueFrom == nil || ev.ValueFrom.SecretKeyRef == nil ||
			ev.ValueFrom.SecretKeyRef.Name != wantSecretName || ev.ValueFrom.SecretKeyRef.Key != tc.key {
			t.Errorf("nats Deployment %s = %+v, want secretKeyRef %s/%s", tc.envName, ev, wantSecretName, tc.key)
		}
	}
	chanEnv, hasChanEnv := findEnvVar(natsEnv, "NATS_CHANNEL_PASSWORD")
	if wantChannel {
		if !hasChanEnv || chanEnv.ValueFrom == nil || chanEnv.ValueFrom.SecretKeyRef == nil ||
			chanEnv.ValueFrom.SecretKeyRef.Name != wantSecretName || chanEnv.ValueFrom.SecretKeyRef.Key != "channel-password" {
			t.Errorf("nats Deployment NATS_CHANNEL_PASSWORD = %+v, want secretKeyRef %s/channel-password", chanEnv, wantSecretName)
		}
	} else if hasChanEnv {
		t.Errorf("nats Deployment must not reference NATS_CHANNEL_PASSWORD when omitted, got %+v", chanEnv)
	}

	volSecret, volKeys := projectedSecretKeys(&natsDeploy, "config")
	if volSecret != wantSecretName {
		t.Errorf("nats config projected secret = %q, want %q", volSecret, wantSecretName)
	}
	for _, req := range []string{"control-password", "bridge-password"} {
		if !volKeys[req] {
			t.Errorf("nats config projected secret missing %q", req)
		}
	}
	if volKeys["channel-password"] != wantChannel {
		t.Errorf("nats config projected secret has channel-password=%v, want %v", volKeys["channel-password"], wantChannel)
	}

	var ctrlDeploy appsv1.Deployment
	if err := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(rendered["sympozium/templates/controller-deployment.yaml"]), 4096).Decode(&ctrlDeploy); err != nil {
		t.Fatalf("decode controller-deployment: %v", err)
	}
	ctrlEnv := ctrlDeploy.Spec.Template.Spec.Containers[0].Env
	for _, tc := range []struct {
		userEnv string
		userVal string
		passEnv string
		key     string
	}{
		{"NATS_USERNAME", "sympozium-control", "NATS_PASSWORD", "control-password"},
		{"NATS_BRIDGE_USERNAME", "sympozium-bridge", "NATS_BRIDGE_PASSWORD", "bridge-password"},
	} {
		u, ok := findEnvVar(ctrlEnv, tc.userEnv)
		if !ok || u.Value != tc.userVal {
			t.Errorf("controller %s = %+v, want %q", tc.userEnv, u, tc.userVal)
		}
		p, ok := findEnvVar(ctrlEnv, tc.passEnv)
		if !ok || p.ValueFrom == nil || p.ValueFrom.SecretKeyRef == nil ||
			p.ValueFrom.SecretKeyRef.Name != wantSecretName || p.ValueFrom.SecretKeyRef.Key != tc.key {
			t.Errorf("controller %s = %+v, want secretKeyRef %s/%s", tc.passEnv, p, wantSecretName, tc.key)
		}
	}
	cu, hasCU := findEnvVar(ctrlEnv, "NATS_CHANNEL_USERNAME")
	cp, hasCP := findEnvVar(ctrlEnv, "NATS_CHANNEL_PASSWORD")
	if wantChannel {
		if !hasCU || cu.Value != "sympozium-channel" {
			t.Errorf("controller NATS_CHANNEL_USERNAME = %+v, want sympozium-channel", cu)
		}
		if !hasCP || cp.ValueFrom == nil || cp.ValueFrom.SecretKeyRef == nil ||
			cp.ValueFrom.SecretKeyRef.Name != wantSecretName || cp.ValueFrom.SecretKeyRef.Key != "channel-password" {
			t.Errorf("controller NATS_CHANNEL_PASSWORD = %+v, want secretKeyRef %s/channel-password", cp, wantSecretName)
		}
	} else {
		if hasCU || hasCP {
			t.Errorf("controller must omit NATS_CHANNEL_* when channel account is disabled (hasUser=%v, hasPass=%v)", hasCU, hasCP)
		}
	}
}

func TestChannelNATSAuthChartWiring(t *testing.T) {
	t.Run("fresh install with chart-managed secret", func(t *testing.T) {
		rendered := renderChartWithCluster(t, map[string]any{}, false)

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

		assertChannelNATSAuthState(t, rendered, "sympozium-nats-auth", true)
		if strings.Contains(rendered["sympozium/templates/NOTES.txt"], "NATS channel account skipped") {
			t.Error("NOTES.txt must not warn about skipped channel account on default install")
		}
	})

	t.Run("upgrade with chart-managed secret preserves existing keys and adds channel-password", func(t *testing.T) {
		preUpgrade := secretFixture("sympozium-system", "sympozium-nats-auth", map[string]string{
			"control-password": "aExistingControlPassword",
			"bridge-password":  "bExistingBridgePassword",
		})
		rendered := renderChartWithCluster(t, map[string]any{}, true, preUpgrade)

		var authSecret corev1.Secret
		if err := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(rendered["sympozium/templates/nats-auth-secret.yaml"]), 4096).Decode(&authSecret); err != nil {
			t.Fatalf("decode nats-auth-secret: %v", err)
		}
		if got := string(authSecret.Data["control-password"]); got != "aExistingControlPassword" {
			t.Errorf("control-password = %q, want preserved existing value", got)
		}
		if got := string(authSecret.Data["bridge-password"]); got != "bExistingBridgePassword" {
			t.Errorf("bridge-password = %q, want preserved existing value", got)
		}
		chPass := authSecret.Data["channel-password"]
		if len(chPass) == 0 || !unicode.IsLetter(rune(chPass[0])) {
			t.Fatalf("channel-password = %q, want non-empty letter-prefixed generated password", string(chPass))
		}

		assertChannelNATSAuthState(t, rendered, "sympozium-nats-auth", true)
	})

	t.Run("upgrade with existingSecret lacking channel-password omits channel account cleanly", func(t *testing.T) {
		for name, data := range map[string]map[string]string{
			"missing key": {
				"control-password": "aCustomControlPassword",
				"bridge-password":  "bCustomBridgePassword",
			},
			"empty channel-password": {
				"control-password": "aCustomControlPassword",
				"bridge-password":  "bCustomBridgePassword",
				"channel-password": "",
			},
		} {
			existing := secretFixture("sympozium-system", "custom-nats-auth", data)
			overrides := map[string]any{
				"nats": map[string]any{
					"auth": map[string]any{
						"existingSecret": "custom-nats-auth",
					},
				},
			}
			for _, isUpgrade := range []bool{false, true} {
				rendered := renderChartWithCluster(t, overrides, isUpgrade, existing)
				if strings.TrimSpace(rendered["sympozium/templates/nats-auth-secret.yaml"]) != "" {
					t.Errorf("%s (isUpgrade=%v): nats-auth-secret must not be rendered when existingSecret is set", name, isUpgrade)
				}
				assertChannelNATSAuthState(t, rendered, "custom-nats-auth", false)
				if !strings.Contains(rendered["sympozium/templates/NOTES.txt"], "NATS channel account skipped") {
					t.Errorf("%s (isUpgrade=%v): NOTES.txt should explain that channel-password is absent from custom-nats-auth", name, isUpgrade)
				}
			}
		}
	})

	t.Run("fresh install and upgrade with existingSecret containing channel-password enables channel account", func(t *testing.T) {
		existing := secretFixture("sympozium-system", "custom-nats-auth", map[string]string{
			"control-password": "aCustomControlPassword",
			"bridge-password":  "bCustomBridgePassword",
			"channel-password": "cCustomChannelPassword",
		})
		overrides := map[string]any{
			"nats": map[string]any{
				"auth": map[string]any{
					"existingSecret": "custom-nats-auth",
				},
			},
		}
		for _, isUpgrade := range []bool{false, true} {
			rendered := renderChartWithCluster(t, overrides, isUpgrade, existing)
			if strings.TrimSpace(rendered["sympozium/templates/nats-auth-secret.yaml"]) != "" {
				t.Errorf("isUpgrade=%v: nats-auth-secret must not be rendered when existingSecret is set", isUpgrade)
			}
			assertChannelNATSAuthState(t, rendered, "custom-nats-auth", true)
			if strings.Contains(rendered["sympozium/templates/NOTES.txt"], "NATS channel account skipped") {
				t.Errorf("isUpgrade=%v: NOTES.txt must not warn when channel-password exists", isUpgrade)
			}
		}
	})

	t.Run("offline render with existingSecret respects channelAccount default and explicit overrides", func(t *testing.T) {
		base := map[string]any{
			"nats": map[string]any{
				"auth": map[string]any{
					"existingSecret": "custom-nats-auth",
				},
			},
		}
		// Default (no cluster lookup): omit channel account safely.
		assertChannelNATSAuthState(t, renderChart(t, base), "custom-nats-auth", false)

		// Explicit channelAccount=true (for helm template / GitOps when Secret carries channel-password).
		enabled := map[string]any{
			"nats": map[string]any{
				"auth": map[string]any{
					"existingSecret": "custom-nats-auth",
					"channelAccount": true,
				},
			},
		}
		renderedEnabled := renderChart(t, enabled)
		assertChannelNATSAuthState(t, renderedEnabled, "custom-nats-auth", true)
		if strings.Contains(renderedEnabled["sympozium/templates/NOTES.txt"], "NATS channel account skipped") {
			t.Error("NOTES.txt must not warn when nats.auth.channelAccount=true")
		}

		// Explicit channelAccount=false overrides even when Secret carries channel-password.
		existing := secretFixture("sympozium-system", "custom-nats-auth", map[string]string{
			"control-password": "aCustomControlPassword",
			"bridge-password":  "bCustomBridgePassword",
			"channel-password": "cCustomChannelPassword",
		})
		disabled := map[string]any{
			"nats": map[string]any{
				"auth": map[string]any{
					"existingSecret": "custom-nats-auth",
					"channelAccount": false,
				},
			},
		}
		assertChannelNATSAuthState(t, renderChartWithCluster(t, disabled, true, existing), "custom-nats-auth", false)
	})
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
