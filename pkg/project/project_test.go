package project_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/project"
)

const petlook = `# GENERATED — DO NOT EDIT
project: petlook
repo: ffreis-org/petlook-infra
stack: infra
tier: managed
environments:
  dev:
    state_bucket: ffreis-tf-state-dev
    state_key: petlook/dev/terraform.tfstate
    lock_table: ffreis-tf-locks-dev
    region: us-east-1
  prod:
    state_bucket: ffreis-tf-state-prod
    state_key: petlook/prod/terraform.tfstate
    lock_table: ffreis-tf-locks-prod
    region: us-east-1

roles:
  dev:
    plan: petlook-terraform-plan-dev
    apply: petlook-terraform-apply-dev
  prod:
    plan: petlook-terraform-plan-prod
    apply: petlook-terraform-apply-prod
cost_centers:
  - petlook
`

// writeProject lays down a descriptor plus the stack dir it must point at.
func writeProject(t *testing.T, body, stack string) string {
	t.Helper()
	root := t.TempDir()
	if stack != "" {
		if err := os.MkdirAll(filepath.Join(root, stack), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, project.Descriptor), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestLoadParsesTheGeneratedShape(t *testing.T) {
	root := writeProject(t, petlook, "infra")
	p, err := project.Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if p.Slug != "petlook" || p.Repo != "ffreis-org/petlook-infra" || p.Stack != "infra" {
		t.Fatalf("identity mis-parsed: %+v", p)
	}
	apply, err := p.RoleFor("prod", "apply", false)
	if err != nil || apply != "petlook-terraform-apply-prod" {
		t.Fatalf("RoleFor(prod, apply) = %q, %v", apply, err)
	}
	plan, err := p.RoleFor("dev", "plan", false)
	if err != nil || plan != "petlook-terraform-plan-dev" {
		t.Fatalf("RoleFor(dev, plan) = %q, %v", plan, err)
	}
	if got := p.EnvNames(); len(got) != 2 || got[0] != "dev" || got[1] != "prod" {
		t.Fatalf("EnvNames = %v, want [dev prod]", got)
	}
	env, err := p.Env("prod")
	if err != nil {
		t.Fatalf("Env(prod): %v", err)
	}
	if env.StateKey != "petlook/prod/terraform.tfstate" || env.LockTable != "ffreis-tf-locks-prod" {
		t.Fatalf("prod env mis-parsed: %+v", env)
	}
	if len(p.CostCenters) != 1 || p.CostCenters[0] != "petlook" {
		t.Fatalf("cost centers = %v", p.CostCenters)
	}
}

func TestRoleARNUsesTheNameFromTheDescriptor(t *testing.T) {
	root := writeProject(t, petlook, "infra")
	p, err := project.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	role, err := p.RoleFor("prod", "apply", false)
	if err != nil {
		t.Fatal(err)
	}
	want := "arn:aws:iam::123456789012:role/petlook-terraform-apply-prod"
	if got := p.RoleARN("123456789012", role); got != want {
		t.Fatalf("RoleARN = %q, want %q", got, want)
	}
}

func TestPlanOnlyRepoRefusesToResolveAnApplyRole(t *testing.T) {
	// ffreis-website-infra is the real case: it declares a read-only plan role and no
	// apply role at all. Resolving the plan role into the apply slot would hand tfctl a
	// read-only identity for a write operation and fail deep inside terraform instead of
	// here with an explanation.
	body := `project: w
repo: o/w
stack: infra
tier: managed
environments:
  prod:
    state_bucket: b
    state_key: w/prod/terraform.tfstate
    lock_table: l
    region: us-east-1
roles:
  prod:
    plan: ffreis-website-prod-terraform-plan
    apply: # none declared
cost_centers:
  - w
`
	p, err := project.Load(writeProject(t, body, "infra"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := p.RoleFor("prod", "plan", false); err != nil || got != "ffreis-website-prod-terraform-plan" {
		t.Fatalf("plan role = %q, %v", got, err)
	}
	_, err = p.RoleFor("prod", "apply", false)
	if err == nil || !strings.Contains(err.Error(), "no terraform-apply role") {
		t.Fatalf("err = %v, want a no-apply-role complaint", err)
	}
}

func TestFindWalksUpFromAStackSubdirectory(t *testing.T) {
	root := writeProject(t, petlook, "infra/modules/thing")
	found, err := project.Find(filepath.Join(root, "infra", "modules", "thing"))
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if filepath.Dir(found) != root {
		t.Fatalf("Find returned %q, want a descriptor in %q", found, root)
	}
}

func TestLoadOutsideAnyProjectIsErrNotFound(t *testing.T) {
	if _, err := project.Load(t.TempDir()); !errors.Is(err, project.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestRolesEmptyMapMeansNothingDeclaredUpstream(t *testing.T) {
	// `roles: {}` is what a repo gets before its per-project roles land. It must parse as
	// "no role", not as a project with a role named "{}".
	body := strings.Replace(petlook,
		`roles:
  dev:
    plan: petlook-terraform-plan-dev
    apply: petlook-terraform-apply-dev
  prod:
    plan: petlook-terraform-plan-prod
    apply: petlook-terraform-apply-prod
`, "roles: {}  # none declared upstream yet\n", 1)
	p, err := project.Load(writeProject(t, body, "infra"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.RoleFor("prod", "apply", false); err == nil {
		t.Fatal("RoleFor should fail when no roles are declared")
	}
}

func TestLoadRefusesAStackDirectoryThatDoesNotExist(t *testing.T) {
	_, err := project.Load(writeProject(t, petlook, ""))
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("err = %v, want a missing-stack complaint", err)
	}
}

func TestEnvNamesTheDeclaredOnesWhenAskedForAnUnknownEnv(t *testing.T) {
	root := writeProject(t, petlook, "infra")
	p, err := project.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Env("staging")
	if err == nil || !strings.Contains(err.Error(), "dev, prod") {
		t.Fatalf("err = %v, want the declared envs listed", err)
	}
}

func TestEmptyCostCentersParseAsNoneRatherThanConfigured(t *testing.T) {
	// `cost_centers:` followed by an inline `[]` marks a stack that sets no
	// cost_center, so no permissions boundary can be attached. It must read as empty,
	// not as a project that happens to list a centre called "[]".
	body := strings.Replace(petlook, "cost_centers:\n  - petlook\n", "cost_centers:\n  []  # none\n", 1)
	p, err := project.Load(writeProject(t, body, "infra"))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.CostCenters) != 0 {
		t.Fatalf("cost centers = %v, want none", p.CostCenters)
	}
}

func TestConfinesRejectsADirectoryOutsideTheProject(t *testing.T) {
	root := writeProject(t, petlook, "infra")
	p, err := project.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Confines(filepath.Join(root, "infra")) {
		t.Fatal("Confines should accept a directory inside the project")
	}
	if p.Confines(filepath.Dir(root)) {
		t.Fatal("Confines must reject the project's parent")
	}
	if p.Confines(filepath.Join(filepath.Dir(root), "other-project")) {
		t.Fatal("Confines must reject a sibling project")
	}
}

func TestEnvWithNoBackendOnDiskCannotBeInitialised(t *testing.T) {
	body := `project: x
repo: o/x
stack: infra
tier: unmanaged
environments:
  dev:
    # no envs/dev/backend.hcl on disk
deployer_role: x-deployer
cost_centers:
  - x
`
	p, err := project.Load(writeProject(t, body, "infra"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Env("dev"); err == nil || !strings.Contains(err.Error(), "backend.hcl") {
		t.Fatalf("err = %v, want a backend.hcl complaint", err)
	}
}

func TestOIDCAndHumanRolesAreNotInterchangeable(t *testing.T) {
	// ffreis-flemming-infra's real shape: a human pair AND an OIDC pair. Enumerating only
	// the first match picked the human role, which carries no web-identity trust — CI
	// assuming it fails outright.
	body := `project: flemming
repo: o/ffreis-flemming-infra
stack: infra
tier: managed
environments:
  prod:
    state_bucket: b
    state_key: flemming/prod/terraform.tfstate
    lock_table: l
    region: us-east-1
roles:
  prod:
    plan: flemming-prod-terraform-plan
    plan_oidc: flemming-prod-terraform-plan-oidc
    apply: flemming-prod-terraform-apply
    apply_oidc: flemming-prod-terraform-apply-oidc
cost_centers:
  - flemming
`
	p, err := project.Load(writeProject(t, body, "infra"))
	if err != nil {
		t.Fatal(err)
	}
	ci, err := p.RoleFor("prod", "apply", true)
	if err != nil || ci != "flemming-prod-terraform-apply-oidc" {
		t.Fatalf("CI apply role = %q, %v; want the -oidc one", ci, err)
	}
	human, err := p.RoleFor("prod", "apply", false)
	if err != nil || human != "flemming-prod-terraform-apply" {
		t.Fatalf("local apply role = %q, %v; want the human one", human, err)
	}
}

func TestUnresolvedRoleNameFailsWithTheReason(t *testing.T) {
	// casaboa-infra declares both roles but its project_name has no default and no
	// committed tfvars, so the name cannot be resolved from the repo at all.
	body := `project: casaboa-infra
repo: o/casaboa-infra
stack: infra
tier: ci-plan-only
environments:
  dev:
    state_bucket: b
    state_key: casaboa-infra/dev/terraform.tfstate
    lock_table: l
    region: us-east-1
roles:
  dev:
    apply: ${var.project_name}-dev-terraform-apply
cost_centers:
  - casaboa
`
	p, err := project.Load(writeProject(t, body, "infra"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.RoleFor("dev", "apply", false)
	if err == nil || !strings.Contains(err.Error(), "unresolved") {
		t.Fatalf("err = %v, want an unresolved-name complaint", err)
	}
}

func TestValidateRejectsEveryIncompleteDescriptor(t *testing.T) {
	// Validate is the last line of defence before a command acts on a half-written
	// descriptor, so each branch needs a case — a missing slug, stack or environments
	// list all mean "do not operate this".
	base := map[string]string{
		"project":      "project: p\n",
		"stack":        "stack: infra\n",
		"environments": "environments:\n  prod:\n    state_bucket: b\n    state_key: p/prod/x\n    lock_table: l\n    region: r\n",
		"roles":        "roles:\n  prod:\n    apply: p-apply\n",
		"cost":         "cost_centers:\n  - p\n",
	}
	// `roles:` also declares environments, so the no-environments case must drop both —
	// a descriptor naming a role for an env has, correctly, declared that env.
	for drop, want := range map[string]string{
		"project":            "slug",
		"stack":              "stack",
		"environments,roles": "environments",
	} {
		var body string
		dropped := strings.Split(drop, ",")
		for k, v := range base {
			if !slices.Contains(dropped, k) {
				body += v
			}
		}
		_, err := project.Load(writeProject(t, body, "infra"))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("dropping %q: err = %v, want mention of %q", drop, err, want)
		}
	}
}

func TestRoleForRejectsAnUnknownPurpose(t *testing.T) {
	p, err := project.Load(writeProject(t, petlook, "infra"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.RoleFor("prod", "nuke", false); err == nil ||
		!strings.Contains(err.Error(), "purpose") {
		t.Fatalf("err = %v, want an unknown-purpose complaint", err)
	}
}

func TestRoleForOnAnUndeclaredEnvironment(t *testing.T) {
	p, err := project.Load(writeProject(t, petlook, "infra"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.RoleFor("staging", "apply", false); err == nil ||
		!strings.Contains(err.Error(), "not declared") {
		t.Fatalf("err = %v, want an undeclared-environment complaint", err)
	}
}

func TestRoleForFallsBackToTheOnlyVariantThatExists(t *testing.T) {
	// A repo with only an OIDC role cannot be operated by a human, and one with only a
	// human role cannot be operated by CI. Using whichever exists — and letting the
	// caller see which — beats failing when a usable role is right there.
	body := strings.Replace(petlook, `  prod:
    plan: petlook-terraform-plan-prod
    apply: petlook-terraform-apply-prod
`, `  prod:
    apply_oidc: petlook-prod-terraform-apply-oidc
`, 1)
	p, err := project.Load(writeProject(t, body, "infra"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.RoleFor("prod", "apply", false) // local, but only the OIDC one exists
	if err != nil || got != "petlook-prod-terraform-apply-oidc" {
		t.Fatalf("RoleFor local = %q, %v; want the OIDC role as the only option", got, err)
	}
}

func TestFindStopsAtTheFilesystemRoot(t *testing.T) {
	// Walking up must terminate rather than loop at "/".
	if _, err := project.Find("/"); !errors.Is(err, project.ErrNotFound) {
		t.Fatalf("Find(/) = %v, want ErrNotFound", err)
	}
}

func TestLoadIgnoresCommentsAndBlankLines(t *testing.T) {
	body := "# a comment\n\n" + petlook + "\n# trailing comment\n"
	p, err := project.Load(writeProject(t, body, "infra"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Slug != "petlook" {
		t.Fatalf("slug = %q", p.Slug)
	}
}

func TestStackDirJoinsTheRepoRoot(t *testing.T) {
	root := writeProject(t, petlook, "infra")
	p, err := project.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if p.StackDir() != filepath.Join(root, "infra") {
		t.Fatalf("StackDir = %q", p.StackDir())
	}
}
