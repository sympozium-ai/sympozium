package controller

import (
	"os"
	"slices"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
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
	if len(role.Rules) != 1 {
		t.Fatalf("Role rules count = %d, want 1", len(role.Rules))
	}
	rule := role.Rules[0]
	if !slices.Equal(rule.APIGroups, []string{"apps"}) ||
		!slices.Equal(rule.Resources, []string{"deployments", "deployments/scale"}) ||
		!slices.Equal(rule.ResourceNames, []string{"sympozium-controller-manager"}) ||
		!slices.Equal(rule.Verbs, []string{"get", "patch"}) {
		t.Errorf("unexpected Role rule: %+v", rule)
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
