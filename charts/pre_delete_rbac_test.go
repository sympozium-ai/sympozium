package charts

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kubeyaml "k8s.io/apimachinery/pkg/util/yaml"
)

func TestPreDeleteHookRBACNarrowsDeploymentsToReleaseNamespace(t *testing.T) {
	raw, err := renderNativeParent(t, nil)
	if err != nil {
		t.Fatalf("render: %v %s", err, raw)
	}

	decoder := kubeyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	var (
		clusterRole *rbacv1.ClusterRole
		role        *rbacv1.Role
		roleBinding *rbacv1.RoleBinding
	)
	for {
		var obj unstructured.Unstructured
		if err := decoder.Decode(&obj); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(obj.GetName(), "-pre-delete") {
			continue
		}
		switch obj.GetKind() {
		case "ClusterRole":
			var cr rbacv1.ClusterRole
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &cr); err != nil {
				t.Fatal(err)
			}
			clusterRole = &cr
		case "Role":
			var r rbacv1.Role
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &r); err != nil {
				t.Fatal(err)
			}
			role = &r
		case "RoleBinding":
			var rb rbacv1.RoleBinding
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &rb); err != nil {
				t.Fatal(err)
			}
			roleBinding = &rb
		}
	}

	if clusterRole == nil {
		t.Fatal("pre-delete ClusterRole not rendered")
	}
	for _, rule := range clusterRole.Rules {
		if slices.Contains(rule.APIGroups, "apps") ||
			slices.Contains(rule.Resources, "deployments") ||
			slices.Contains(rule.Resources, "deployments/scale") {
			t.Fatalf("pre-delete ClusterRole must not grant cluster-wide deployment access: %+v", rule)
		}
	}

	if role == nil {
		t.Fatal("namespaced pre-delete Role not rendered")
	}
	if len(role.Rules) != 2 {
		t.Fatalf("pre-delete Role rules = %d, want 2", len(role.Rules))
	}
	deployRule := role.Rules[0]
	if !slices.Equal(deployRule.APIGroups, []string{"apps"}) ||
		!slices.Equal(deployRule.Resources, []string{"deployments"}) ||
		!slices.Equal(deployRule.ResourceNames, []string{"sympozium-controller-manager"}) ||
		!slices.Equal(deployRule.Verbs, []string{"get", "list", "watch", "patch"}) {
		t.Fatalf("unexpected pre-delete Deployment Role rule: %+v", deployRule)
	}
	scaleRule := role.Rules[1]
	if !slices.Equal(scaleRule.APIGroups, []string{"apps"}) ||
		!slices.Equal(scaleRule.Resources, []string{"deployments/scale"}) ||
		!slices.Equal(scaleRule.ResourceNames, []string{"sympozium-controller-manager"}) ||
		!slices.Equal(scaleRule.Verbs, []string{"get", "patch"}) {
		t.Fatalf("unexpected pre-delete Deployment scale Role rule: %+v", scaleRule)
	}

	if roleBinding == nil {
		t.Fatal("namespaced pre-delete RoleBinding not rendered")
	}
	if roleBinding.Namespace != role.Namespace ||
		roleBinding.RoleRef.Kind != "Role" ||
		roleBinding.RoleRef.Name != role.Name {
		t.Fatalf("unexpected pre-delete RoleBinding: %+v", roleBinding)
	}
	if len(roleBinding.Subjects) != 1 ||
		roleBinding.Subjects[0].Kind != "ServiceAccount" ||
		roleBinding.Subjects[0].Name != "sympozium-pre-delete" ||
		roleBinding.Subjects[0].Namespace != role.Namespace {
		t.Fatalf("unexpected pre-delete RoleBinding subjects: %+v", roleBinding.Subjects)
	}
}
