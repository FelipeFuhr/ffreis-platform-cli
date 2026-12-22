package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const descriptor = `project: petlook
repo: ffreis-org/petlook-infra
stack: infra
tier: managed
environments:
  prod:
    state_bucket: ffreis-tf-state-prod
    state_key: petlook/prod/terraform.tfstate
    lock_table: ffreis-tf-locks-prod
    region: us-east-1
roles:
  prod:
    plan: petlook-terraform-plan-prod
    apply: petlook-terraform-apply-prod
cost_centers:
  - petlook
`

// chdirToProject lays down a project and moves the process into it, since loadProject
// resolves from the working directory by design — that IS the isolation mechanism.
func chdirToProject(t *testing.T, body string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "infra"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".tfproject.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	prev, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(prev) })
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestLoadProjectResolvesFromTheWorkingDirectory(t *testing.T) {
	chdirToProject(t, descriptor)
	p, err := loadProject()
	if err != nil {
		t.Fatalf("loadProject: %v", err)
	}
	if p.Slug != "petlook" {
		t.Fatalf("slug = %q, want petlook", p.Slug)
	}
}

func TestLoadProjectExplainsItselfOutsideAnyProject(t *testing.T) {
	// The common operator mistake is running tfctl from the wrong directory. The error
	// has to say so and name the fix, not just report a missing file.
	prev, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(prev) })
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	_, err = loadProject()
	if err == nil {
		t.Fatal("loadProject should refuse outside a project")
	}
	for _, want := range []string{"operates one project", "sync-projects"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err %q does not mention %q", err.Error(), want)
		}
	}
}

func TestInCIOnlyOnTheExactActionsMarker(t *testing.T) {
	// This flag decides whether the OIDC or the human role is assumed, and the two are
	// not interchangeable — a human role has no web-identity trust. Anything other than
	// the literal "true" GitHub sets must read as local.
	for value, want := range map[string]bool{"true": true, "false": false, "": false, "1": false, "TRUE": false} {
		t.Setenv("GITHUB_ACTIONS", value)
		if got := inCI(); got != want {
			t.Fatalf("GITHUB_ACTIONS=%q -> inCI()=%v, want %v", value, got, want)
		}
	}
}

func TestEnvOrFallsBackOnlyWhenUnset(t *testing.T) {
	t.Setenv("TFCTL_PROBE", "")
	if got := envOr("TFCTL_PROBE", "fallback"); got != "fallback" {
		t.Fatalf("empty env -> %q, want the fallback", got)
	}
	t.Setenv("TFCTL_PROBE", "set")
	if got := envOr("TFCTL_PROBE", "fallback"); got != "set" {
		t.Fatalf("set env -> %q, want the value", got)
	}
}

func TestWhoamiReportsTheRolesAndTheContext(t *testing.T) {
	chdirToProject(t, descriptor)
	t.Setenv("GITHUB_ACTIONS", "false")
	g := &globals{accountID: "123456789012"}
	cmd := whoamiCmd(g)
	var out strings.Builder
	cmd.SetOut(&out)
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("whoami: %v", err)
	}
	got := out.String()
	for _, want := range []string{"petlook", "human", "petlook-terraform-plan-prod", "petlook-terraform-apply-prod"} {
		if !strings.Contains(got, want) {
			t.Fatalf("whoami output missing %q:\n%s", want, got)
		}
	}
}

func TestWhoamiFlagsAnEnvWithNoApplyRole(t *testing.T) {
	// ffreis-website-infra's real shape: a plan role and no apply role. whoami must say
	// the env is unusable for apply rather than printing a blank.
	body := strings.Replace(descriptor, "    apply: petlook-terraform-apply-prod\n", "", 1)
	chdirToProject(t, body)
	cmd := whoamiCmd(&globals{})
	var out strings.Builder
	cmd.SetOut(&out)
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("whoami: %v", err)
	}
	if !strings.Contains(out.String(), "UNUSABLE") {
		t.Fatalf("expected the apply row to be marked UNUSABLE:\n%s", out.String())
	}
}

func TestPrepareRequiresAnEnvAndNamesTheDeclaredOnes(t *testing.T) {
	chdirToProject(t, descriptor)
	_, _, err := prepare(t.Context(), &globals{accountID: "123456789012"}, "plan")
	if err == nil || !strings.Contains(err.Error(), "--env is required") {
		t.Fatalf("err = %v, want an --env complaint", err)
	}
	if !strings.Contains(err.Error(), "prod") {
		t.Fatalf("err %q should list the declared environments", err.Error())
	}
}

func TestPrepareRequiresAnAccountID(t *testing.T) {
	// Without it there is no ARN to assume, and silently proceeding would fall back to
	// ambient credentials.
	chdirToProject(t, descriptor)
	_, _, err := prepare(t.Context(), &globals{env: "prod"}, "plan")
	if err == nil || !strings.Contains(err.Error(), "account-id") {
		t.Fatalf("err = %v, want an account-id complaint", err)
	}
}
