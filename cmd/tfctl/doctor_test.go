package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/auth"
	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/project"
)

// fixtureGit runs git against the FIXTURE, with the ambient git environment stripped.
//
// `-C <tmpdir>` is NOT sufficient on its own: git sets GIT_DIR, GIT_WORK_TREE and
// GIT_INDEX_FILE when it invokes a hook, and those OVERRIDE -C. These tests run inside
// `make quality-gates`, which runs from a pre-push hook, so a fixture commit landed in
// the real repository and moved a real branch ref to a fixture's history. quality-kit's
// bats harness already guards this (`env -u GIT_DIR -u GIT_WORK_TREE -u GIT_INDEX_FILE`)
// and carries a comment recording the same corruption; this is the Go-side equivalent.
func fixtureGit(t *testing.T, root string, args ...string) error {
	t.Helper()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git not on PATH: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), gitBin, append([]string{"-C", root}, args...)...)
	cmd.Env = gitEnv()
	return cmd.Run()
}

// gitInit makes the fixture a real repo so gitTracked has something to answer against.
func gitInit(t *testing.T, root string, trackAll bool) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q"}, {"config", "user.email", "fixture@invalid"}, {"config", "user.name", "fixture"},
	} {
		if err := fixtureGit(t, root, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	if trackAll {
		_ = fixtureGit(t, root, "add", "-A")
		_ = fixtureGit(t, root, "commit", "-qm", "fixture")
	}
}

func runDoctor(t *testing.T) (string, error) {
	t.Helper()
	cmd := doctorCmd(&globals{})
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.RunE(cmd, nil)
	return out.String(), err
}

func TestDoctorPassesAFullyWiredProject(t *testing.T) {
	root := chdirToProject(t, descriptor)
	write(t, root, "envs/prod/terraform.tfvars", "project_name = \"petlook\"\n")
	gitInit(t, root, true)
	out, err := runDoctor(t)
	if err != nil {
		t.Fatalf("doctor: %v\n%s", err, out)
	}
	if !strings.Contains(out, "0 failure(s)") {
		t.Fatalf("expected no failures:\n%s", out)
	}
}

func TestDoctorFailsWhenNoApplyRoleIsDeclared(t *testing.T) {
	body := strings.Replace(descriptor, "    apply: petlook-terraform-apply-prod\n", "", 1)
	root := chdirToProject(t, body)
	write(t, root, "envs/prod/terraform.tfvars", "x = 1\n")
	gitInit(t, root, true)
	out, err := runDoctor(t)
	if err == nil {
		t.Fatalf("doctor should fail with no apply role:\n%s", out)
	}
	if !strings.Contains(out, "platform's own credentials") {
		t.Fatalf("missing the no-apply-role explanation:\n%s", out)
	}
}

func TestDoctorDistinguishesGitignoredTfvarsFromMissing(t *testing.T) {
	// The whole point: a file present on disk but never committed passes a presence
	// check and fails in CI. These must read differently.
	root := chdirToProject(t, descriptor)
	write(t, root, "envs/prod/terraform.tfvars", "x = 1\n")
	write(t, root, ".gitignore", "*.tfvars\n")
	gitInit(t, root, true)
	out, _ := runDoctor(t)
	if !strings.Contains(out, "present on disk but NOT committed") {
		t.Fatalf("gitignored tfvars should say so:\n%s", out)
	}
	if !strings.Contains(out, "blanket-excludes *.tfvars") {
		t.Fatalf("the .gitignore root cause should also be reported:\n%s", out)
	}
}

func TestDoctorReportsAMissingTfvarsDifferently(t *testing.T) {
	root := chdirToProject(t, descriptor)
	gitInit(t, root, true)
	out, _ := runDoctor(t)
	if !strings.Contains(out, "no variable values") {
		t.Fatalf("an absent tfvars should read as missing:\n%s", out)
	}
}

func TestDoctorAcceptsAGitignoreWithAnException(t *testing.T) {
	root := chdirToProject(t, descriptor)
	write(t, root, "envs/prod/terraform.tfvars", "x = 1\n")
	write(t, root, ".gitignore", "*.tfvars\n!envs/*/terraform.tfvars\n")
	gitInit(t, root, true)
	out, _ := runDoctor(t)
	if strings.Contains(out, "blanket-excludes") {
		t.Fatalf("the recommended exception must not be flagged:\n%s", out)
	}
}

func TestDoctorCatchesPlanAndApplySharingAnEnvironmentSecret(t *testing.T) {
	// A GitHub Environment scopes secrets by NAME, not by job, so plan and apply sharing
	// one environment AND one secret name cannot be given different roles. This broke
	// flemming's live plan-prod.
	root := chdirToProject(t, descriptor)
	write(t, root, "envs/prod/terraform.tfvars", "x = 1\n")
	shared := "jobs:\n  run:\n    environment: prod\n    secrets:\n      role: ${{ secrets.AWS_ROLE_ARN }}\n"
	write(t, root, ".github/workflows/terraform-plan.yml", shared)
	write(t, root, ".github/workflows/terraform-apply.yml", shared)
	gitInit(t, root, true)
	out, err := runDoctor(t)
	if err == nil || !strings.Contains(out, "cannot be given different roles") {
		t.Fatalf("shared secret must fail:\n%s", out)
	}
	if !strings.Contains(out, "AWS_ROLE_ARN") {
		t.Fatalf("the offending secret should be named:\n%s", out)
	}
}

func TestDoctorAcceptsDistinctSecretNamesInTheSameEnvironment(t *testing.T) {
	root := chdirToProject(t, descriptor)
	write(t, root, "envs/prod/terraform.tfvars", "x = 1\n")
	write(t, root, ".github/workflows/terraform-plan.yml",
		"jobs:\n  run:\n    environment: prod\n    secrets:\n      role: ${{ secrets.AWS_PLAN_ROLE_ARN }}\n")
	write(t, root, ".github/workflows/terraform-apply.yml",
		"jobs:\n  run:\n    environment: prod\n    secrets:\n      role: ${{ secrets.AWS_APPLY_ROLE_ARN }}\n")
	gitInit(t, root, true)
	out, err := runDoctor(t)
	if err != nil {
		t.Fatalf("distinct secret names must pass: %v\n%s", err, out)
	}
	if !strings.Contains(out, "different secret names") {
		t.Fatalf("expected the isolation check to pass explicitly:\n%s", out)
	}
}

func TestDoctorLooksForTfvarsBesideTheRootModuleNotAtTheRepoTop(t *testing.T) {
	// ffreis-platform-org's shape: a polyglot Go+Terraform repo whose Terraform root is
	// terraform/stack, so its envs live at terraform/envs. Looking at the repo top
	// instead reports a missing tfvars file that is committed and exactly where every
	// Makefile in the fleet already expects it.
	body := strings.Replace(descriptor, "stack: infra\n", "stack: terraform/stack\n", 1)
	root := chdirToProject(t, body)
	write(t, root, "terraform/stack/main.tf", "# root module\n")
	write(t, root, "terraform/envs/prod/terraform.tfvars", "x = 1\n")
	gitInit(t, root, true)
	out, err := runDoctor(t)
	if err != nil {
		t.Fatalf("doctor: %v\n%s", err, out)
	}
	if !strings.Contains(out, "0 failure(s)") {
		t.Fatalf("tfvars beside the root module must satisfy the check:\n%s", out)
	}
}

func TestDoctorChecksEveryDeclaredRoot(t *testing.T) {
	// A second root with no committed variable values is still a root nothing can plan,
	// so doctor must report it rather than stopping at the first.
	body := strings.Replace(descriptor, "stack: infra\n",
		"roots:\n  - dir: infra\n    name: main\n  - dir: terraform/stack\n    name: org\n", 1)
	root := chdirToProject(t, body)
	write(t, root, "terraform/stack/main.tf", "# root module\n")
	write(t, root, "envs/prod/terraform.tfvars", "x = 1\n")
	gitInit(t, root, true)
	out, err := runDoctor(t)
	if err == nil {
		t.Fatalf("doctor should fail on the second root's missing tfvars:\n%s", out)
	}
	want := filepath.Join("terraform", "envs", "prod", "terraform.tfvars")
	if !strings.Contains(out, want) {
		t.Fatalf("expected %q to be reported missing:\n%s", want, out)
	}
}

func TestDoctorFlagsSonarPointingAtTheWrongRoot(t *testing.T) {
	// media-infra and ml-infra both shipped sonar.sources=infra from the generic
	// template while their real root is stack/, so Sonar analysed nothing.
	root := chdirToProject(t, descriptor) // stack: infra
	write(t, root, "envs/prod/terraform.tfvars", "x = 1\n")
	write(t, root, "sonar-project.properties", "sonar.sources=stack\n")
	gitInit(t, root, true)
	out, _ := runDoctor(t)
	if !strings.Contains(out, "analysing the wrong tree") {
		t.Fatalf("mismatched sonar.sources should warn:\n%s", out)
	}
}

func TestDoctorAcceptsSonarPointingAtTheRealRoot(t *testing.T) {
	root := chdirToProject(t, descriptor)
	write(t, root, "envs/prod/terraform.tfvars", "x = 1\n")
	write(t, root, "sonar-project.properties", "sonar.sources=infra\n")
	gitInit(t, root, true)
	out, _ := runDoctor(t)
	if strings.Contains(out, "analysing the wrong tree") {
		t.Fatalf("a matching sonar.sources must not warn:\n%s", out)
	}
}

func TestTargetArgsSkipsBlanks(t *testing.T) {
	got := targetArgs([]string{"aws_iam_role.a", "", "  ", "aws_iam_role_policy.b"})
	want := []string{"-target=aws_iam_role.a", "-target=aws_iam_role_policy.b"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("targetArgs = %v, want %v", got, want)
	}
}

func TestBackendStateKeyReadsTheRecordedBackend(t *testing.T) {
	// This is what lets tfctl tell "already wired to this env" from "wired to another
	// one", which is the hand-run `init -reconfigure` it removes.
	root := t.TempDir()
	write(t, root, ".terraform/terraform.tfstate",
		`{"backend":{"config":{"key":"petlook/prod/terraform.tfstate"}}}`)
	if got := backendStateKey(root); got != "petlook/prod/terraform.tfstate" {
		t.Fatalf("backendStateKey = %q", got)
	}
	if got := backendStateKey(t.TempDir()); got != "" {
		t.Fatalf("an uninitialised stack should report no key, got %q", got)
	}
	write(t, root, ".terraform/terraform.tfstate", "not json")
	if got := backendStateKey(root); got != "" {
		t.Fatalf("unparseable state should report no key, got %q", got)
	}
}

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyReportsEachRoleAndQualifiesTheOIDCResult(t *testing.T) {
	// A successful STS probe against an `*_oidc` role proves it exists and is assumable
	// from HERE — it does not prove a GitHub Actions run presents a matching subject
	// claim. Reporting an unqualified "assumable: yes" would be exactly the false
	// assurance this whole effort has been removing, so the caveat is asserted.
	body := strings.Replace(descriptor, "    apply: petlook-terraform-apply-prod\n",
		"    apply: petlook-terraform-apply-prod\n    apply_oidc: petlook-prod-terraform-apply-oidc\n", 1)
	root := chdirToProject(t, body)
	write(t, root, "envs/prod/terraform.tfvars", "x = 1\n")
	gitInit(t, root, true)

	var probed []string
	g := &globals{accountID: "123456789012", region: "us-east-1"}
	f := &fakeAWS{}
	f.install(g)
	g.assumeRole = func(_ context.Context, _ sdkaws.Config, _, roleARN, _, _ string) (auth.RawCreds, error) {
		probed = append(probed, roleARN)
		if strings.HasSuffix(roleARN, "-oidc") {
			return auth.RawCreds{}, nil
		}
		return auth.RawCreds{}, nil
	}
	cmd := whoamiCmd(g)
	var out strings.Builder
	cmd.SetOut(&out)
	if err := verifyAssumable(cmd, g, mustLoad(t)); err != nil {
		t.Fatalf("verify: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "does \nNOT prove") && !strings.Contains(got, "NOT prove") {
		t.Fatalf("the OIDC caveat must be in the output:\n%s", got)
	}
	if len(probed) < 2 {
		t.Fatalf("expected every declared role to be probed, got %v", probed)
	}
}

func TestVerifyReportsAnUnassumableRole(t *testing.T) {
	root := chdirToProject(t, descriptor)
	write(t, root, "envs/prod/terraform.tfvars", "x = 1\n")
	gitInit(t, root, true)
	g := &globals{accountID: "123456789012", region: "us-east-1"}
	f := &fakeAWS{}
	f.install(g)
	g.assumeRole = func(context.Context, sdkaws.Config, string, string, string, string) (auth.RawCreds, error) {
		return auth.RawCreds{}, errors.New("AccessDenied")
	}
	cmd := whoamiCmd(g)
	var out strings.Builder
	cmd.SetOut(&out)
	if err := verifyAssumable(cmd, g, mustLoad(t)); err != nil {
		t.Fatalf("verify should report, not fail: %v", err)
	}
	if !strings.Contains(out.String(), "AccessDenied") {
		t.Fatalf("the failure reason must be shown:\n%s", out.String())
	}
}

func TestVerifyRequiresAnAccountID(t *testing.T) {
	root := chdirToProject(t, descriptor)
	write(t, root, "envs/prod/terraform.tfvars", "x = 1\n")
	gitInit(t, root, true)
	cmd := whoamiCmd(&globals{})
	cmd.SetOut(&strings.Builder{})
	if err := verifyAssumable(cmd, &globals{}, mustLoad(t)); err == nil ||
		!strings.Contains(err.Error(), "account-id") {
		t.Fatalf("verify without an account id must refuse, got %v", err)
	}
}

func TestIsOIDCOnlyMatchesTheSuffix(t *testing.T) {
	for label, want := range map[string]bool{
		"apply_oidc": true, "plan_oidc": true, "apply": false, "plan": false, "oidc": false,
	} {
		if got := isOIDC(label); got != want {
			t.Fatalf("isOIDC(%q) = %v, want %v", label, got, want)
		}
	}
}

func mustLoad(t *testing.T) project.Project {
	t.Helper()
	p, err := loadProject()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSafeJoinRefusesTraversal(t *testing.T) {
	root := t.TempDir()
	for _, bad := range []string{"../outside", "a/../../outside", "../../etc/passwd"} {
		if _, err := safeJoin(root, bad); err == nil {
			t.Fatalf("safeJoin(%q) should refuse to escape the root", bad)
		}
	}
	for _, good := range []string{"envs/prod/terraform.tfvars", "a/b/../c", "."} {
		got, err := safeJoin(root, good)
		if err != nil {
			t.Fatalf("safeJoin(%q): %v", good, err)
		}
		if !strings.HasPrefix(got, root) {
			t.Fatalf("safeJoin(%q) = %q, which is outside %q", good, got, root)
		}
	}
}

func TestReadUnderRefusesToReadOutsideTheRoot(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(filepath.Dir(root), "secret.txt")
	if err := os.WriteFile(outside, []byte("do not read me"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(outside) })
	if got := readUnder(root, "../secret.txt"); got != "" {
		t.Fatalf("readUnder escaped the root and returned %q", got)
	}
	write(t, root, "inside.txt", "fine")
	if got := readUnder(root, "inside.txt"); got != "fine" {
		t.Fatalf("readUnder(inside) = %q, want the contents", got)
	}
	if got := readUnder(root, "absent.txt"); got != "" {
		t.Fatalf("an absent file should read as empty, got %q", got)
	}
}

func TestGitTrackedRefusesAPathOutsideTheProject(t *testing.T) {
	root := t.TempDir()
	gitInit(t, root, false)
	if gitTracked(t.Context(), root, "../../etc/passwd") {
		t.Fatal("gitTracked must refuse a path outside the project")
	}
}

func TestVerifyDistinguishesAbsentFromUntrusted(t *testing.T) {
	// AWS returns AccessDenied for an ABSENT role and an UNTRUSTED one alike — it does
	// not leak existence. Inferring "exists" from AccessDenied asserted a fact never
	// checked and reported website-infra's two non-existent dev roles as present.
	// Existence is measured with iam:GetRole; the two states must read differently.
	root := chdirToProject(t, strings.Replace(descriptor,
		"    apply: petlook-terraform-apply-prod\n",
		"    apply: petlook-terraform-apply-prod\n    apply_oidc: petlook-prod-apply-oidc\n", 1))
	write(t, root, "envs/prod/terraform.tfvars", "x = 1\n")
	gitInit(t, root, true)

	g := &globals{accountID: "123456789012", region: "us-east-1"}
	(&fakeAWS{}).install(g)
	g.assumeRole = func(_ context.Context, _ sdkaws.Config, _, roleARN, _, _ string) (auth.RawCreds, error) {
		return auth.RawCreds{}, errors.New("operation error STS: AssumeRole, api error " +
			"AccessDenied: not authorized to perform: sts:AssumeRole on resource: " + roleARN)
	}
	// Only the non-oidc role exists.
	g.roleExistsFn = func(_ context.Context, _ sdkaws.Config, name string) (bool, error) {
		return !strings.HasSuffix(name, "-oidc"), nil
	}
	cmd := whoamiCmd(g)
	var out strings.Builder
	cmd.SetOut(&out)
	if err := verifyAssumable(cmd, g, mustLoad(t)); err != nil {
		t.Fatalf("verify: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "DOES NOT EXIST") {
		t.Fatalf("an absent role must say so:\n%s", got)
	}
	if !strings.Contains(got, "not assumable by") {
		t.Fatalf("an existing-but-untrusted role must read as healthy:\n%s", got)
	}
	if strings.Contains(got, "petlook-terraform-apply-prod — DOES NOT EXIST") {
		t.Fatalf("an existing role must not be reported absent:\n%s", got)
	}
}

func TestVerifySurfacesAnUndeterminableExistence(t *testing.T) {
	root := chdirToProject(t, descriptor)
	write(t, root, "envs/prod/terraform.tfvars", "x = 1\n")
	gitInit(t, root, true)
	g := &globals{accountID: "123456789012", region: "us-east-1"}
	(&fakeAWS{}).install(g)
	// Existence is only consulted when the assume FAILS — a successful assume proves the
	// role exists, so that path short-circuits by design.
	g.assumeRole = func(context.Context, sdkaws.Config, string, string, string, string) (auth.RawCreds, error) {
		return auth.RawCreds{}, errors.New("api error AccessDenied: sts:AssumeRole")
	}
	g.roleExistsFn = func(context.Context, sdkaws.Config, string) (bool, error) {
		return false, errors.New("iam:GetRole denied")
	}
	cmd := whoamiCmd(g)
	var out strings.Builder
	cmd.SetOut(&out)
	if err := verifyAssumable(cmd, g, mustLoad(t)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "cannot determine existence") {
		t.Fatalf("an unreadable existence check must say so, not guess:\n%s", out.String())
	}
}

func TestInitActionDecidesFromTheRecordedBackend(t *testing.T) {
	// This decision is why the manual `terraform init -reconfigure` is gone. The shared
	// tfexec.EnsureInit skips init whenever .terraform/ merely EXISTS, ignoring which
	// backend it points at, so a stack warmed against another environment silently kept
	// the wrong state.
	for _, c := range []struct {
		name, recorded, want string
		expect               initDecision
	}{
		{"uninitialised", "", "petlook/prod/terraform.tfstate", initFresh},
		{"already this env", "petlook/prod/terraform.tfstate", "petlook/prod/terraform.tfstate", initSkip},
		{"wired to another env", "petlook/dev/terraform.tfstate", "petlook/prod/terraform.tfstate", initReconfigure},
		{"wired to another project", "flemming/prod/terraform.tfstate", "petlook/prod/terraform.tfstate", initReconfigure},
	} {
		if got := initAction(c.recorded, c.want); got != c.expect {
			t.Fatalf("%s: initAction(%q,%q) = %v, want %v", c.name, c.recorded, c.want, got, c.expect)
		}
	}
}

func TestRoleExistsFallsBackToTheRealImplementation(t *testing.T) {
	// A nil seam must resolve to the real iam:GetRole path, not nil — production passes
	// no stub, and a nil here would panic mid-verify.
	if (&globals{}).roleExists() == nil {
		t.Fatal("roleExists() returned nil for an uninjected globals")
	}
}

func TestFirstNonEmptyPrefersTheEarliestValue(t *testing.T) {
	if got := firstNonEmpty("", "", "third"); got != "third" {
		t.Fatalf("firstNonEmpty = %q", got)
	}
	if got := firstNonEmpty("first", "second"); got != "first" {
		t.Fatalf("firstNonEmpty = %q", got)
	}
	if got := firstNonEmpty("", ""); got != "" {
		t.Fatalf("firstNonEmpty = %q, want empty", got)
	}
}

// fakeTerraform puts a no-op `terraform` first on PATH and returns the marker file it
// touches when invoked, so a test can assert the binary was actually reached rather than
// inferring it from a nil error (a skipped init also returns nil).
func fakeTerraform(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "invoked")
	script := "#!/bin/sh\necho ran >> " + marker + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "terraform"), []byte(script), 0o755); err != nil {
		t.Fatalf("write stub: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return marker
}

// writeBackendState records `key` as the backend this stack directory is wired to, the
// same way `terraform init` does.
func writeBackendState(t *testing.T, stack, key string) {
	t.Helper()
	dir := filepath.Join(stack, ".terraform")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir .terraform: %v", err)
	}
	body := `{"backend":{"config":{"key":"` + key + `"}}}`
	if err := os.WriteFile(filepath.Join(dir, "terraform.tfstate"), []byte(body), 0o600); err != nil {
		t.Fatalf("write tfstate: %v", err)
	}
}

func TestEnsureInitForEnvSkipsOnlyWhenAlreadyWiredToThisEnvironment(t *testing.T) {
	p := project.Project{Slug: "petlook", Roots: []project.Root{{Dir: "infra"}}}
	env := project.Env{StateKey: "petlook/dev/terraform.tfstate"}

	t.Run("already wired to this environment runs no terraform", func(t *testing.T) {
		marker := fakeTerraform(t)
		stack := t.TempDir()
		writeBackendState(t, stack, env.StateKey)

		if err := ensureInitForEnv(p, env)(context.Background(), stack, stack, "dev", auth.RawCreds{}); err != nil {
			t.Fatalf("skip path returned an error: %v", err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("terraform was invoked for a stack already wired to this environment")
		}
	})

	t.Run("uninitialised stack initialises", func(t *testing.T) {
		marker := fakeTerraform(t)
		stack := t.TempDir()

		if err := ensureInitForEnv(p, env)(context.Background(), stack, stack, "dev", auth.RawCreds{}); err != nil {
			t.Fatalf("fresh path returned an error: %v", err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("terraform was never invoked for an uninitialised stack: %v", err)
		}
	})
}

func TestShortPrincipalTrimsAnAssumedRoleArnToItsRoleName(t *testing.T) {
	for _, tc := range []struct {
		name, arn, want string
	}{
		{
			name: "assumed-role arn with a session name",
			arn:  "arn:aws:sts::331258178424:assumed-role/platform-admin/felipe",
			want: "platform-admin",
		},
		{
			name: "assumed-role arn with no session segment",
			arn:  "arn:aws:sts::331258178424:assumed-role/platform-admin",
			want: "platform-admin",
		},
		{
			name: "a plain user arn is left alone",
			arn:  "arn:aws:iam::331258178424:user/felipe",
			want: "arn:aws:iam::331258178424:user/felipe",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := shortPrincipal(tc.arn); got != tc.want {
				t.Fatalf("shortPrincipal(%q) = %q, want %q", tc.arn, got, tc.want)
			}
		})
	}
}

// stubIAM returns an aws.Config whose HTTP client answers every IAM call with the given
// status and body, so the real iam:GetRole path runs without credentials or network.
func stubIAM(status int, body string) sdkaws.Config {
	return sdkaws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("AKIAEXAMPLE", "secret", ""),
		HTTPClient: stubHTTP(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"text/xml"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}),
		RetryMaxAttempts: 1,
	}
}

type stubHTTP func(*http.Request) (*http.Response, error)

func (f stubHTTP) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestRoleExistsMeasuresPresenceRatherThanAssumability(t *testing.T) {
	const notFound = `<ErrorResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/">` +
		`<Error><Type>Sender</Type><Code>NoSuchEntity</Code>` +
		`<Message>The role with name nope cannot be found.</Message></Error></ErrorResponse>`
	const denied = `<ErrorResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/">` +
		`<Error><Type>Sender</Type><Code>AccessDenied</Code>` +
		`<Message>not authorized to perform: iam:GetRole</Message></Error></ErrorResponse>`
	const found = `<GetRoleResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/"><GetRoleResult>` +
		`<Role><Path>/platform/</Path><RoleName>petlook-dev-terraform-plan</RoleName>` +
		`<RoleId>AROAEXAMPLE</RoleId><CreateDate>2026-01-01T00:00:00Z</CreateDate>` +
		`<Arn>arn:aws:iam::331258178424:role/petlook-dev-terraform-plan</Arn>` +
		`</Role></GetRoleResult></GetRoleResponse>`

	for _, tc := range []struct {
		name    string
		status  int
		body    string
		want    bool
		wantErr bool
	}{
		{name: "the role is present", status: 200, body: found, want: true},
		{name: "NoSuchEntity means absent, not an error", status: 404, body: notFound, want: false},
		{
			name:    "AccessDenied is surfaced, never reported as absent",
			status:  403,
			body:    denied,
			want:    false,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &globals{}
			got, err := g.roleExists()(context.Background(), stubIAM(tc.status, tc.body), "petlook-dev-terraform-plan")
			if tc.wantErr && err == nil {
				t.Fatal("expected the IAM error to be surfaced, got nil — an unreadable role would be reported as absent")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("roleExists = %v, want %v", got, tc.want)
			}
		})
	}
}
