package integration

import (
	"bytes"
	"io"
	"os/exec"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
)

func TestGatewayBundledPostgresImage(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm required for render tests")
	}
	raw, err := exec.Command("helm", "template", "test", "../../charts/sympozium",
		"-f", "../../charts/testdata/celln-fleet-values.yaml",
		"-f", "../../charts/testdata/celln-mediation-values.yaml",
		"--set", "modelGateway.database.secretName=", "--show-only", "templates/model-gateway-database.yaml").CombinedOutput()
	if err != nil {
		t.Fatalf("render: %v %s", err, raw)
	}
	const want = "docker.io/library/postgres:17.12-alpine@sha256:cc4e2396139bef278ab10859a6c70354cdf388d845381a01ca0aadce12f104c0"
	for _, doc := range strings.Split(string(raw), "\n---") {
		if strings.Contains(doc, "\nkind: StatefulSet\n") {
			for _, line := range strings.Split(doc, "\n") {
				if strings.TrimSpace(line) == `image: "`+want+`"` {
					return
				}
			}
		}
	}
	t.Fatalf("expected StatefulSet container image %s", want)
}

func TestGatewayChartRequiresExplicitTrustAndRestrictsIdentity(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm required for render tests")
	}
	base := []string{"template", "gateway-test", "../../charts/sympozium", "--show-only", "templates/model-gateway.yaml", "--set", "modelGateway.enabled=true"}
	image := "modelGateway.image=example/gateway@sha256:" + strings.Repeat("a", 64)
	// No egress list is not incomplete: it allows any provider.
	for _, args := range [][]string{nil, {"--set", image}, {"--set", "modelGateway.image=example/gateway:latest", "--set", "modelGateway.configurationClaim=reviewed", "--set-json", `modelGateway.egress=[{}]`}} {
		if out, err := exec.Command("helm", append(append([]string{}, base...), args...)...).CombinedOutput(); err == nil {
			t.Fatalf("incomplete or unpinned deployment rendered: %s", out)
		}
	}
	args := append(base, "--set", image, "--set", "modelGateway.configurationClaim=reviewed", "--set-json", `modelGateway.egress=[{"to":[{"ipBlock":{"cidr":"192.0.2.0/24"}}],"ports":[{"protocol":"TCP","port":443}]}]`)
	raw, err := exec.Command("helm", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("render: %v %s", err, raw)
	}
	decoder := yamlutil.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	kinds := map[string]int{}
	for {
		var obj unstructured.Unstructured
		if err := decoder.Decode(&obj.Object); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		kinds[obj.GetKind()]++
		switch obj.GetKind() {
		case "ClusterRole":
			rules, _, _ := unstructured.NestedSlice(obj.Object, "rules")
			for _, rule := range rules {
				r := rule.(map[string]interface{})
				resources, _, _ := unstructured.NestedStringSlice(r, "resources")
				verbs, _, _ := unstructured.NestedStringSlice(r, "verbs")
				for _, resource := range resources {
					if resource == "secrets" && (len(verbs) != 1 || verbs[0] != "get") {
						t.Fatal("gateway Secret permission widened")
					}
				}
			}
		case "NetworkPolicy":
			ingress, _, _ := unstructured.NestedSlice(obj.Object, "spec", "ingress")
			admitted := map[string]bool{}
			for _, entry := range ingress {
				peers, _, _ := unstructured.NestedSlice(entry.(map[string]interface{}), "from")
				for _, peer := range peers {
					p := peer.(map[string]interface{})
					if p["namespaceSelector"] == nil || p["podSelector"] == nil {
						t.Fatal("ingress does not conjoin namespace and pod identity")
					}
					namespace, _, _ := unstructured.NestedString(p, "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name")
					labels, _, _ := unstructured.NestedStringMap(p, "podSelector", "matchLabels")
					if namespace == "" || len(labels) != 1 {
						t.Fatalf("ingress peer is not one exact namespace and pod label: %v", p)
					}
					for key, value := range labels {
						admitted[namespace+"/"+key+"="+value] = true
					}
				}
			}
			// Fleet dispatchers run in the celln-node DaemonSet pods
			// (charts/sympozium/templates/celln-fleet.yaml).
			want := []string{"sympozium-system/control-plane=controller-manager", "celln-system/app.kubernetes.io/name=celln-router", "celln-system/app.kubernetes.io/name=celln-node"}
			for _, peer := range want {
				if !admitted[peer] {
					t.Fatalf("gateway ingress does not admit %s: %v", peer, admitted)
				}
			}
			if len(admitted) != len(want) {
				t.Fatalf("gateway ingress admits unexpected peers: %v", admitted)
			}
		case "Deployment":
			sa, _, _ := unstructured.NestedString(obj.Object, "spec", "template", "spec", "serviceAccountName")
			if !strings.HasSuffix(sa, "-model-gateway") {
				t.Fatal("gateway reused another identity")
			}
			pod, _, _ := unstructured.NestedMap(obj.Object, "spec", "template", "spec")
			if pod["initContainers"] != nil {
				t.Fatal("gateway unexpectedly mutates trust/storage on install")
			}
		}
	}
	for _, kind := range []string{"ServiceAccount", "ClusterRole", "ClusterRoleBinding", "Deployment", "Service", "NetworkPolicy"} {
		if kinds[kind] != 1 {
			t.Fatalf("expected exactly one %s: %v", kind, kinds)
		}
	}
	if len(kinds) != 6 {
		t.Fatalf("unexpected component resources: %v", kinds)
	}
}

// The documented celln.mediation sample must keep rendering, from Secret and
// ConfigMap volumes alone: no configuration claim and no rendered credential.
func TestGatewayChartMediationSampleRendersWithoutAClaim(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm required for render tests")
	}
	raw, err := exec.Command("helm", "template", "gateway-test", "../../charts/sympozium", "--show-only", "templates/model-gateway.yaml", "--show-only", "templates/celln-mediation.yaml",
		"-f", "../../charts/testdata/celln-fleet-values.yaml", "-f", "../../charts/testdata/celln-mediation-values.yaml").CombinedOutput()
	if err != nil {
		t.Fatalf("render: %v %s", err, raw)
	}
	decoder := yamlutil.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	kinds := map[string]int{}
	for {
		var obj unstructured.Unstructured
		if err := decoder.Decode(&obj.Object); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		kinds[obj.GetKind()]++
		if obj.GetKind() != "Deployment" {
			continue
		}
		volumes, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "volumes")
		for _, volume := range volumes {
			if volume.(map[string]interface{})["persistentVolumeClaim"] != nil {
				t.Fatal("mediated gateway still needs a configuration claim")
			}
		}
		containers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
		for _, c := range containers {
			if c.(map[string]interface{})["envFrom"] != nil || c.(map[string]interface{})["env"] != nil {
				t.Fatal("gateway credentials must arrive as files, never environment")
			}
		}
	}
	// ConfigMaps: the controller's scoped configuration, the gateway's
	// configuration and the operator's declared mediated routes.
	if kinds["Secret"] != 0 || kinds["PersistentVolumeClaim"] != 0 || kinds["Deployment"] != 1 || kinds["ConfigMap"] != 3 || kinds["Role"] != 1 || kinds["RoleBinding"] != 1 {
		t.Fatalf("unexpected mediated resources: %v", kinds)
	}
}
