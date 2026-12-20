package charts

import (
	"os/exec"
	"strings"
	"testing"
)

// The Secret admission policy must restrict an Agent's shared (PerAgent)
// restricted account as it does a per-run one, and must leave the trusted
// accounts of both kinds alone.
func TestSkillSecretAdmissionCoversRestrictedAgentAccounts(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm required for chart rendering")
	}
	out, err := exec.Command("helm", "template", "test", "sympozium",
		"--api-versions", "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy",
		"-s", "templates/skill-secret-admission.yaml").CombinedOutput()
	if err != nil {
		t.Fatalf("render: %v %s", err, out)
	}
	rendered := string(out)
	for _, want := range []string{"startsWith('sympozium-run-')", "startsWith('sympozium-agent-')"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("policy does not match %s", want)
		}
	}
	if strings.Contains(rendered, "sympozium-trusted") {
		t.Error("policy restricts a trusted account")
	}
}
