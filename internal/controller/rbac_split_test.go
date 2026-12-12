package controller

import (
	"os"
	"slices"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// TestRBACSplit_ControllerAndApiserverHaveSeparateRoles validates Fix 4:
// the sympozium-manager ClusterRole should only bind to the controller SA,
// and a separate sympozium-apiserver ClusterRole should exist for the apiserver.
func TestRBACSplit_ControllerAndApiserverHaveSeparateRoles(t *testing.T) {
	rbacPath := "../../charts/sympozium/templates/rbac.yaml"
	data, err := os.ReadFile(rbacPath)
	if err != nil {
		t.Fatalf("read rbac.yaml: %v", err)
	}
	content := string(data)

	// There should be a separate apiserver ClusterRole
	if !strings.Contains(content, "-apiserver") {
		t.Error("rbac.yaml should contain a separate apiserver ClusterRole")
	}

	// The manager ClusterRoleBinding should NOT bind to sympozium-apiserver
	// Split on "---" to find the manager binding
	docs := strings.Split(content, "---")
	for _, doc := range docs {
		if strings.Contains(doc, "ClusterRoleBinding") &&
			strings.Contains(doc, "-manager") &&
			!strings.Contains(doc, "-apiserver") {
			// This is the manager binding — verify it only has controller SA
			if strings.Contains(doc, "name: sympozium-apiserver") {
				t.Error("manager ClusterRoleBinding should NOT bind to sympozium-apiserver ServiceAccount")
			}
		}
	}

	// The apiserver ClusterRoleBinding should bind to sympozium-apiserver
	foundApiserverBinding := false
	for _, doc := range docs {
		if strings.Contains(doc, "ClusterRoleBinding") && strings.Contains(doc, "-apiserver") {
			foundApiserverBinding = true
			if !strings.Contains(doc, "name: sympozium-apiserver") {
				t.Error("apiserver ClusterRoleBinding should bind to sympozium-apiserver ServiceAccount")
			}
		}
	}
	if !foundApiserverBinding {
		t.Error("should have a separate apiserver ClusterRoleBinding")
	}
}

// TestRBACSplit_ApiserverHasNodeAccess validates that the apiserver ClusterRole
// includes read access to nodes, which is required for the topology view,
// provider discovery, and cluster status endpoints.
func TestRBACSplit_ApiserverHasNodeAccess(t *testing.T) {
	rbacPath := "../../charts/sympozium/templates/rbac.yaml"
	data, err := os.ReadFile(rbacPath)
	if err != nil {
		t.Fatalf("read rbac.yaml: %v", err)
	}
	content := string(data)

	docs := strings.Split(content, "---")
	for _, doc := range docs {
		if strings.Contains(doc, "kind: ClusterRole") &&
			strings.Contains(doc, "-apiserver") &&
			!strings.Contains(doc, "ClusterRoleBinding") {
			if !strings.Contains(doc, `"nodes"`) {
				t.Error("apiserver ClusterRole must include 'nodes' resource for topology/cluster-status endpoints")
			}
		}
	}
}

// TestRBACSplit_ApiserverLacksRBACDelegation validates that the apiserver
// ClusterRole cannot create/modify RBAC rules (no privilege escalation path).
func TestRBACSplit_ApiserverLacksRBACDelegation(t *testing.T) {
	rbacPath := "../../charts/sympozium/templates/rbac.yaml"
	data, err := os.ReadFile(rbacPath)
	if err != nil {
		t.Fatalf("read rbac.yaml: %v", err)
	}
	content := string(data)

	// Split by --- to find apiserver ClusterRole (not binding)
	docs := strings.Split(content, "---")
	for _, doc := range docs {
		if strings.Contains(doc, "kind: ClusterRole") &&
			strings.Contains(doc, "-apiserver") &&
			!strings.Contains(doc, "ClusterRoleBinding") {
			// The apiserver ClusterRole should NOT have RBAC delegation
			if strings.Contains(doc, `"clusterroles"`) {
				t.Error("apiserver ClusterRole should NOT have access to clusterroles")
			}
			if strings.Contains(doc, `"clusterrolebindings"`) {
				t.Error("apiserver ClusterRole should NOT have access to clusterrolebindings")
			}
			if strings.Contains(doc, `"roles"`) {
				t.Error("apiserver ClusterRole should NOT have access to roles")
			}
			if strings.Contains(doc, `"rolebindings"`) {
				t.Error("apiserver ClusterRole should NOT have access to rolebindings")
			}
			// Should NOT have pods/exec
			if strings.Contains(doc, "pods/exec") {
				t.Error("apiserver ClusterRole should NOT have pods/exec access")
			}
		}
	}
}

// TestPreDeleteHookRBAC_NarrowsDeploymentScaleToReleaseNamespace verifies that
// the pre-delete hook keeps only cluster-wide Sympozium CR finalizer verbs on
// its ClusterRole and narrows apps/deployments + deployments/scale to a
// release-namespace Role limited to sympozium-controller-manager (issue #336).
func TestPreDeleteHookRBAC_NarrowsDeploymentScaleToReleaseNamespace(t *testing.T) {
	raw, err := os.ReadFile("../../charts/sympozium/templates/pre-delete-finalizers.yaml")
	if err != nil {
		t.Fatalf("read pre-delete-finalizers.yaml: %v", err)
	}

	rendered := string(raw)
	rendered = strings.ReplaceAll(rendered, "{{- if .Values.rbac.create }}", "")
	rendered = strings.ReplaceAll(rendered, "{{- end }}", "")
	rendered = strings.ReplaceAll(rendered, `{{ include "sympozium.fullname" . }}`, "test-sympozium")
	rendered = strings.ReplaceAll(rendered, `{{ include "sympozium.namespace" . }}`, "sympozium-system")
	rendered = strings.ReplaceAll(rendered, `{{- include "sympozium.labels" . | nindent 4 }}`, "\n    app.kubernetes.io/name: sympozium")
	rendered = strings.ReplaceAll(rendered, `{{ .Values.image.utility.kubectl | default "soldevelo/kubectl:1.36" | quote }}`, `"soldevelo/kubectl:1.36"`)

	var (
		clusterRole *rbacv1.ClusterRole
		role        *rbacv1.Role
		roleBinding *rbacv1.RoleBinding
	)

	for _, doc := range strings.Split(rendered, "\n---") {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}
		var meta struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal([]byte(doc), &meta); err != nil {
			t.Fatalf("unmarshal kind: %v\n%s", err, doc)
		}
		switch meta.Kind {
		case "ServiceAccount":
			var sa corev1.ServiceAccount
			if err := yaml.UnmarshalStrict([]byte(doc), &sa); err != nil {
				t.Fatalf("strict unmarshal ServiceAccount: %v", err)
			}
		case "ClusterRole":
			var cr rbacv1.ClusterRole
			if err := yaml.UnmarshalStrict([]byte(doc), &cr); err != nil {
				t.Fatalf("strict unmarshal ClusterRole: %v", err)
			}
			clusterRole = &cr
		case "ClusterRoleBinding":
			var crb rbacv1.ClusterRoleBinding
			if err := yaml.UnmarshalStrict([]byte(doc), &crb); err != nil {
				t.Fatalf("strict unmarshal ClusterRoleBinding: %v", err)
			}
		case "Role":
			var r rbacv1.Role
			if err := yaml.UnmarshalStrict([]byte(doc), &r); err != nil {
				t.Fatalf("strict unmarshal Role: %v", err)
			}
			role = &r
		case "RoleBinding":
			var rb rbacv1.RoleBinding
			if err := yaml.UnmarshalStrict([]byte(doc), &rb); err != nil {
				t.Fatalf("strict unmarshal RoleBinding: %v", err)
			}
			roleBinding = &rb
		case "Job":
			var job batchv1.Job
			if err := yaml.UnmarshalStrict([]byte(doc), &job); err != nil {
				t.Fatalf("strict unmarshal Job: %v", err)
			}
		default:
			t.Fatalf("unexpected kind %q in pre-delete-finalizers.yaml", meta.Kind)
		}
	}

	if clusterRole == nil {
		t.Fatal("missing pre-delete ClusterRole")
	}
	for _, rule := range clusterRole.Rules {
		if slices.Contains(rule.APIGroups, "apps") ||
			slices.Contains(rule.Resources, "deployments") ||
			slices.Contains(rule.Resources, "deployments/scale") {
			t.Fatalf("pre-delete ClusterRole must not grant cluster-wide deployment access: %+v", rule)
		}
	}

	if role == nil {
		t.Fatal("missing namespaced pre-delete Role")
	}
	if role.Namespace != "sympozium-system" {
		t.Errorf("Role namespace = %q, want sympozium-system", role.Namespace)
	}
	if role.Annotations["helm.sh/hook"] != "pre-delete" || role.Annotations["helm.sh/hook-weight"] != "-10" {
		t.Errorf("Role hook annotations = %v, want pre-delete weight -10", role.Annotations)
	}
	if len(role.Rules) != 2 {
		t.Fatalf("Role rules count = %d, want 2", len(role.Rules))
	}
	deployRule := role.Rules[0]
	if !slices.Equal(deployRule.APIGroups, []string{"apps"}) ||
		!slices.Equal(deployRule.Resources, []string{"deployments"}) ||
		!slices.Equal(deployRule.ResourceNames, []string{"sympozium-controller-manager"}) ||
		!slices.Equal(deployRule.Verbs, []string{"get", "list", "watch", "patch"}) {
		t.Errorf("unexpected Deployment Role rule: %+v", deployRule)
	}
	scaleRule := role.Rules[1]
	if !slices.Equal(scaleRule.APIGroups, []string{"apps"}) ||
		!slices.Equal(scaleRule.Resources, []string{"deployments/scale"}) ||
		!slices.Equal(scaleRule.ResourceNames, []string{"sympozium-controller-manager"}) ||
		!slices.Equal(scaleRule.Verbs, []string{"get", "patch"}) {
		t.Errorf("unexpected Deployment scale Role rule: %+v", scaleRule)
	}

	controllerSelector := fields.OneTermEqualSelector("metadata.name", "sympozium-controller-manager").String()
	otherSelector := fields.OneTermEqualSelector("metadata.name", "other-deployment").String()
	for _, tc := range []struct {
		name          string
		ns            string
		resource      string
		verb          string
		resName       string
		fieldSelector string
		want          bool
	}{
		{"rollout status list named controller", "sympozium-system", "deployments", "list", "", controllerSelector, true},
		{"rollout status watch named controller", "sympozium-system", "deployments", "watch", "", controllerSelector, true},
		{"get named controller deployment", "sympozium-system", "deployments", "get", "sympozium-controller-manager", "", true},
		{"patch named controller deployment", "sympozium-system", "deployments", "patch", "sympozium-controller-manager", "", true},
		{"get named controller scale", "sympozium-system", "deployments/scale", "get", "sympozium-controller-manager", "", true},
		{"patch named controller scale", "sympozium-system", "deployments/scale", "patch", "sympozium-controller-manager", "", true},
		{"deny unqualified deployment list", "sympozium-system", "deployments", "list", "", "", false},
		{"deny unqualified deployment watch", "sympozium-system", "deployments", "watch", "", "", false},
		{"deny list other deployment", "sympozium-system", "deployments", "list", "", otherSelector, false},
		{"deny watch other deployment", "sympozium-system", "deployments", "watch", "", otherSelector, false},
		{"deny negated metadata.name selector", "sympozium-system", "deployments", "list", "", "metadata.name!=sympozium-controller-manager", false},
		{"deny cross-namespace named list", "other-namespace", "deployments", "list", "", controllerSelector, false},
		{"deny cross-namespace named watch", "other-namespace", "deployments", "watch", "", controllerSelector, false},
		{"deny list on scale subresource", "sympozium-system", "deployments/scale", "list", "", controllerSelector, false},
		{"deny watch on scale subresource", "sympozium-system", "deployments/scale", "watch", "", controllerSelector, false},
		{"deny get other deployment", "sympozium-system", "deployments", "get", "other-deployment", "", false},
		{"deny patch other deployment scale", "sympozium-system", "deployments/scale", "patch", "other-deployment", "", false},
		{"deny delete controller deployment", "sympozium-system", "deployments", "delete", "sympozium-controller-manager", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := evaluateNamespacedRoleRequest(t, role, tc.ns, "apps", tc.resource, tc.verb, tc.resName, tc.fieldSelector)
			if got != tc.want {
				t.Fatalf("evaluateNamespacedRoleRequest(%+v) = %v, want %v", tc, got, tc.want)
			}
		})
	}

	if roleBinding == nil {
		t.Fatal("missing namespaced pre-delete RoleBinding")
	}
	if roleBinding.Namespace != "sympozium-system" {
		t.Errorf("RoleBinding namespace = %q, want sympozium-system", roleBinding.Namespace)
	}
	if roleBinding.Annotations["helm.sh/hook"] != "pre-delete" || roleBinding.Annotations["helm.sh/hook-weight"] != "-10" {
		t.Errorf("RoleBinding hook annotations = %v, want pre-delete weight -10", roleBinding.Annotations)
	}
	if roleBinding.RoleRef.Kind != "Role" || roleBinding.RoleRef.Name != role.Name {
		t.Errorf("RoleBinding roleRef = %+v, want Role/%s", roleBinding.RoleRef, role.Name)
	}
	if len(roleBinding.Subjects) != 1 ||
		roleBinding.Subjects[0].Kind != "ServiceAccount" ||
		roleBinding.Subjects[0].Name != "sympozium-pre-delete" ||
		roleBinding.Subjects[0].Namespace != "sympozium-system" {
		t.Errorf("unexpected RoleBinding subjects: %+v", roleBinding.Subjects)
	}
}

// TestRBAC_ManagerHasModelConnectionStatusAccess ensures the controller's
// manager ClusterRole can update ModelConnection status conditions.
func TestRBAC_ManagerHasModelConnectionStatusAccess(t *testing.T) {
	data, err := os.ReadFile("../../charts/sympozium/templates/rbac.yaml")
	if err != nil {
		t.Fatalf("read rbac.yaml: %v", err)
	}
	found := false
	for _, doc := range strings.Split(string(data), "---") {
		if strings.Contains(doc, "kind: ClusterRole") &&
			strings.Contains(doc, "-manager") &&
			!strings.Contains(doc, "ClusterRoleBinding") {
			if strings.Contains(doc, "modelconnections/status") {
				found = true
			}
		}
	}
	if !found {
		t.Error("manager ClusterRole must include 'modelconnections/status' for ModelConnectionReconciler")
	}
}

// evaluateNamespacedRoleRequest mirrors Kubernetes RequestInfo + RBAC Role
// evaluation for namespaced requests: for list/watch without a path resource
// name, the API server populates requestInfo.Name only when fieldSelector
// requires an exact metadata.name match.
func evaluateNamespacedRoleRequest(
	t *testing.T,
	role *rbacv1.Role,
	ns, apiGroup, resource, verb, resName, fieldSelector string,
) bool {
	t.Helper()
	if role.Namespace != ns {
		return false
	}
	reqName := resName
	if reqName == "" && (verb == "list" || verb == "watch") && fieldSelector != "" {
		sel, err := fields.ParseSelector(fieldSelector)
		if err != nil {
			t.Fatalf("parse fieldSelector %q: %v", fieldSelector, err)
		}
		if exact, ok := sel.RequiresExactMatch("metadata.name"); ok {
			reqName = exact
		}
	}
	for _, rule := range role.Rules {
		if !slices.Contains(rule.APIGroups, apiGroup) ||
			!slices.Contains(rule.Resources, resource) ||
			!slices.Contains(rule.Verbs, verb) {
			continue
		}
		if len(rule.ResourceNames) > 0 && !slices.Contains(rule.ResourceNames, reqName) {
			continue
		}
		return true
	}
	return false
}
