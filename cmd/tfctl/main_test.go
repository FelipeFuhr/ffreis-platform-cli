package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"

	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/auth"
	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/tfaction"
)

// TestMain pins GITHUB_ACTIONS off for the whole test binary.
//
// inCI() reads this variable, and platformOverrideAllowed refuses --as-platform
// whenever it is set. Under `go test` on a GitHub runner the variable is "true",
// so any test that drives prepare() took the refusal branch and failed in CI while
// passing on every developer machine — which is exactly how
// TestPrepareUnderAsPlatformSkipsTheProjectRole broke. Neutralising it once here
// means a new test does not have to remember to do it; a test that genuinely
// wants the CI branch still sets the variable itself with t.Setenv, which
// overrides this and is restored afterwards.
func TestMain(m *testing.M) {
	if err := os.Unsetenv("GITHUB_ACTIONS"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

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

func TestRunWiresEveryCommandAndFlag(t *testing.T) {
	// `run` builds the whole command tree. Asserting its shape here is what keeps the
	// surface honest — in particular that NO role flag exists, since role selection
	// coming from the descriptor rather than a flag is the isolation guarantee.
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_ACCOUNT_ID", "")
	root := newRoot(&globals{})

	names := map[string]bool{}
	for _, c := range root.Commands() {
		names[c.Name()] = true
	}
	for _, want := range []string{"whoami", "plan", "apply", "version"} {
		if !names[want] {
			t.Fatalf("command %q not registered; have %v", want, names)
		}
	}
	if names["destroy"] {
		t.Fatal("destroy must not exist: terraform destroy is denied fleet-wide")
	}
	for _, forbidden := range []string{"role", "role-arn", "assume-role"} {
		if root.PersistentFlags().Lookup(forbidden) != nil {
			t.Fatalf("flag --%s exists; the role must come only from .tfproject.yaml", forbidden)
		}
	}
	for _, want := range []string{"env", "profile", "account-id", "region"} {
		if root.PersistentFlags().Lookup(want) == nil {
			t.Fatalf("persistent flag --%s missing", want)
		}
	}
	if got := root.PersistentFlags().Lookup("region").DefValue; got != "us-east-1" {
		t.Fatalf("region default = %q, want us-east-1", got)
	}
}

func TestApplyCommandHasAutoApproveAndPlanDoesNot(t *testing.T) {
	g := &globals{}
	if applyCmd(g).Flags().Lookup("auto-approve") == nil {
		t.Fatal("apply should offer --auto-approve")
	}
	if planCmd(g).Flags().Lookup("auto-approve") != nil {
		t.Fatal("plan must not offer --auto-approve; it does not apply anything")
	}
}

func TestPlanAndApplyRefuseBeforeTouchingAWS(t *testing.T) {
	// Both go through prepare(), so a missing descriptor/env/account must fail before any
	// AWS call. Run from a non-project directory: reaching AWS would hang or error on
	// credentials instead of returning this message.
	prev, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(prev) })
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for _, build := range []func(*globals) *cobra.Command{planCmd, applyCmd} {
		cmd := build(&globals{env: "prod", accountID: "123456789012"})
		cmd.SetOut(&strings.Builder{})
		cmd.SetErr(&strings.Builder{})
		err := cmd.RunE(cmd, nil)
		if err == nil || !strings.Contains(err.Error(), "operates one project") {
			t.Fatalf("%s: err = %v, want the no-descriptor refusal", cmd.Name(), err)
		}
	}
}

func TestPrepareRejectsAnUndeclaredEnvironment(t *testing.T) {
	chdirToProject(t, descriptor)
	_, _, err := prepare(t.Context(), &globals{env: "staging", accountID: "1"}, "plan")
	if err == nil || !strings.Contains(err.Error(), "not declared") {
		t.Fatalf("err = %v, want an undeclared-environment complaint", err)
	}
}

func TestPrepareRejectsAnUnknownPurpose(t *testing.T) {
	chdirToProject(t, descriptor)
	_, _, err := prepare(t.Context(), &globals{env: "prod", accountID: "1"}, "nuke")
	if err == nil || !strings.Contains(err.Error(), "purpose") {
		t.Fatalf("err = %v, want an unknown-purpose complaint", err)
	}
}

// fakeAWS wires every seam to an in-memory stand-in and records what the command asked
// for, so the happy path is exercised without credentials or a terraform binary.
type fakeAWS struct {
	assumedRole string
	planStack   string
	planEnv     string
	applyCreds  auth.RawCreds
}

func (f *fakeAWS) install(g *globals) {
	g.loadConfig = func(context.Context, string, string) (sdkaws.Config, error) {
		return sdkaws.Config{Region: "us-east-1"}, nil
	}
	g.whoAmI = func(context.Context, sdkaws.Config) (string, error) {
		return "arn:aws:iam::123456789012:user/felipe", nil
	}
	g.assumeRole = func(_ context.Context, _ sdkaws.Config, _, roleARN, region, _ string) (auth.RawCreds, error) {
		f.assumedRole = roleARN
		return auth.RawCreds{AccessKeyID: "AK", Region: region}, nil
	}
	g.runPlan = func(_ context.Context, o tfaction.PlanOptions) (tfaction.PlanResult, error) {
		f.planStack, f.planEnv = o.Stack, o.Env
		return tfaction.PlanResult{ExitCode: 0, HasChanges: true}, nil
	}
	g.runApply = func(_ context.Context, o tfaction.ApplyOptions) (tfaction.ApplyResult, error) {
		f.applyCreds = o.Creds
		return tfaction.ApplyResult{ExitCode: 0}, nil
	}
	// Default: every role exists. A test that cares about absence overrides this. Without
	// a default the real iam:GetRole runs against a fake config and every verify test
	// reports "cannot determine existence" instead of exercising its actual assertion.
	g.roleExistsFn = func(context.Context, sdkaws.Config, string) (bool, error) {
		return true, nil
	}
}

func TestPlanAssumesThePlanRoleAndOperatesThisStack(t *testing.T) {
	chdirToProject(t, descriptor)
	f := &fakeAWS{}
	g := &globals{env: "prod", accountID: "123456789012"}
	f.install(g)
	cmd := planCmd(g)
	cmd.SetOut(&strings.Builder{})
	cmd.SetErr(&strings.Builder{})
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("plan: %v", err)
	}
	// plan must use the READ-ONLY role, not the write one.
	if want := "arn:aws:iam::123456789012:role/petlook-terraform-plan-prod"; f.assumedRole != want {
		t.Fatalf("plan assumed %q, want %q", f.assumedRole, want)
	}
	if f.planStack != "infra" || f.planEnv != "prod" {
		t.Fatalf("plan ran against stack=%q env=%q", f.planStack, f.planEnv)
	}
}

func TestApplyAssumesTheApplyRole(t *testing.T) {
	chdirToProject(t, descriptor)
	f := &fakeAWS{}
	g := &globals{env: "prod", accountID: "123456789012"}
	f.install(g)
	cmd := applyCmd(g)
	cmd.SetOut(&strings.Builder{})
	cmd.SetErr(&strings.Builder{})
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if want := "arn:aws:iam::123456789012:role/petlook-terraform-apply-prod"; f.assumedRole != want {
		t.Fatalf("apply assumed %q, want %q", f.assumedRole, want)
	}
	if f.applyCreds.AccessKeyID != "AK" {
		t.Fatalf("apply did not receive the assumed credentials: %+v", f.applyCreds)
	}
}

func TestNonZeroTerraformExitIsSurfaced(t *testing.T) {
	chdirToProject(t, descriptor)
	f := &fakeAWS{}
	g := &globals{env: "prod", accountID: "123456789012"}
	f.install(g)
	g.runPlan = func(context.Context, tfaction.PlanOptions) (tfaction.PlanResult, error) {
		return tfaction.PlanResult{ExitCode: 2}, nil
	}
	cmd := planCmd(g)
	cmd.SetOut(&strings.Builder{})
	cmd.SetErr(&strings.Builder{})
	err := cmd.RunE(cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "exited 2") {
		t.Fatalf("err = %v, want the terraform exit code surfaced", err)
	}
}

func TestSeamsDefaultToTheRealImplementations(t *testing.T) {
	// A nil seam must fall through to the real path, or production would no-op silently.
	g := &globals{}
	for name, got := range map[string]bool{
		"cfgLoader": g.cfgLoader() == nil,
		"identity":  g.identity() == nil,
		"assumer":   g.assumer() == nil,
		"planner":   g.planner() == nil,
		"applier":   g.applier() == nil,
	} {
		if got {
			t.Fatalf("%s() returned nil for an uninjected globals", name)
		}
	}
}

func TestLoadProjectRefusesADescriptorThatDoesNotGovernThisDirectory(t *testing.T) {
	// Find walks up, so a descriptor in a PARENT of an unrelated tree would otherwise be
	// used to operate it. Confines is what stops that.
	root := chdirToProject(t, descriptor)
	sibling := filepath.Join(filepath.Dir(root), "elsewhere")
	if err := os.MkdirAll(sibling, 0o750); err != nil {
		t.Fatal(err)
	}
	p, err := loadProject()
	if err != nil {
		t.Fatal(err)
	}
	if p.Confines(sibling) {
		t.Fatal("a sibling directory must not be governed by this descriptor")
	}
}

func TestCallerIdentitySurfacesAnSTSFailure(t *testing.T) {
	// No credentials configured, so GetCallerIdentity must fail with a wrapped reason
	// rather than returning an empty ARN that silently defeats the root/self checks.
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	_, err := callerIdentity(t.Context(), sdkaws.Config{Region: "us-east-1"})
	if err == nil || !strings.Contains(err.Error(), "resolving caller identity") {
		t.Fatalf("err = %v, want a wrapped caller-identity failure", err)
	}
}

func TestAssumerDelegatesToAssumeProjectRole(t *testing.T) {
	// The default assumer closes over auth.AssumeProjectRole; exercising it proves the
	// adapter passes its arguments through rather than silently dropping one.
	g := &globals{}
	_, err := g.assumer()(t.Context(), sdkaws.Config{Region: "us-east-1"},
		"arn:aws:iam::1:root", "arn:aws:iam::1:role/x", "us-east-1", "s")
	if err == nil || !strings.Contains(err.Error(), "root AWS credentials") {
		t.Fatalf("err = %v, want the refusal to come from AssumeProjectRole", err)
	}
}

func TestRunPrintsHelpAndSucceedsWithNoArguments(t *testing.T) {
	// `run` is the real entry point; main only wraps it in os.Exit. Invoking it with no
	// args exercises the whole wiring — cobra prints help and returns 0 — which is also
	// the behaviour an operator gets from a bare `tfctl`.
	saved := os.Args
	t.Cleanup(func() { os.Args = saved })
	os.Args = []string{"tfctl"}
	if code := run(); code != 0 {
		t.Fatalf("run() with no args = %d, want 0", code)
	}
}

func TestRunReportsAFailingSubcommand(t *testing.T) {
	// And a failure must come back as a non-zero exit code, not a panic or a silent 0.
	prev, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(prev) })
	if err := os.Chdir(t.TempDir()); err != nil { // no descriptor here
		t.Fatal(err)
	}
	saved := os.Args
	t.Cleanup(func() { os.Args = saved })
	os.Args = []string{"tfctl", "whoami"}
	if code := run(); code == 0 {
		t.Fatal("run() returned 0 for a command that could not resolve a project")
	}
}
