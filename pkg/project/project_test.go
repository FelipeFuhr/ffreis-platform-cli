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
	return writeProjectDirs(t, body, stack)
}

// writeProjectDirs lays down a descriptor plus every root module directory it points at.
func writeProjectDirs(t *testing.T, body string, dirs ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Join(root, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, project.Descriptor), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

// withRootDecl splices a root declaration into the generated shape in place of the
// `stack: infra` line, so every case below differs ONLY in how it names its roots.
func withRootDecl(decl string) string {
	return strings.Replace(petlook, "stack: infra\n", decl, 1)
}

func TestLoadParsesTheGeneratedShape(t *testing.T) {
	root := writeProject(t, petlook, "infra")
	p, err := project.Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	stack, err := p.Stack()
	if err != nil {
		t.Fatalf("Stack: %v", err)
	}
	if p.Slug != "petlook" || p.Repo != "ffreis-org/petlook-infra" || stack != "infra" {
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
	dir, err := p.StackDir()
	if err != nil {
		t.Fatalf("StackDir: %v", err)
	}
	if dir != filepath.Join(root, "infra") {
		t.Fatalf("StackDir = %q", dir)
	}
}

// TestLoadParsesEveryRootShape is the whole point of the list form: `stack:` is the only
// shape any of the 30 descriptors in the fleet currently uses, and the renderer does not
// emit `roots:` yet, so both must parse to the same thing — and the envs directory must
// resolve to the root module's SIBLING, never to the repo top.
func TestLoadParsesEveryRootShape(t *testing.T) {
	for _, tc := range []struct {
		name    string
		decl    string
		dirs    []string
		want    []project.Root
		wantErr string
	}{
		{
			name: "the stack scalar every descriptor still uses",
			decl: "stack: infra\n",
			dirs: []string{"infra"},
			want: []project.Root{{Name: "infra", Dir: "infra", EnvsDir: "envs"}},
		},
		{
			name: "roots with one entry is exactly the stack scalar",
			decl: "roots:\n  - dir: infra\n",
			dirs: []string{"infra"},
			want: []project.Root{{Name: "infra", Dir: "infra", EnvsDir: "envs"}},
		},
		{
			name: "roots with two entries",
			decl: "roots:\n  - dir: infra\n    name: main\n  - dir: terraform/stack\n    name: org\n",
			dirs: []string{"infra", "terraform/stack"},
			want: []project.Root{
				{Name: "main", Dir: "infra", EnvsDir: "envs"},
				{Name: "org", Dir: filepath.Join("terraform", "stack"), EnvsDir: filepath.Join("terraform", "envs")},
			},
		},
		{
			name:    "both keys at once is an error, not a silent preference",
			decl:    "stack: infra\nroots:\n  - dir: infra\n",
			dirs:    []string{"infra"},
			wantErr: "declares both",
		},
		{
			name: "envs_dir defaults to the sibling at depth 1",
			decl: "roots:\n  - dir: stack\n",
			dirs: []string{"stack"},
			want: []project.Root{{Name: "stack", Dir: "stack", EnvsDir: "envs"}},
		},
		{
			// ffreis-platform-org: a polyglot Go+Terraform repo rooted at terraform/stack,
			// whose envs live at terraform/envs. Defaulting to the repo top is the bug.
			name: "envs_dir defaults to the sibling at depth 2",
			decl: "roots:\n  - dir: terraform/stack\n",
			dirs: []string{"terraform/stack"},
			want: []project.Root{{
				Name:    filepath.Join("terraform", "stack"),
				Dir:     filepath.Join("terraform", "stack"),
				EnvsDir: filepath.Join("terraform", "envs"),
			}},
		},
		{
			name: "the stack scalar gets the same sibling default at depth 2",
			decl: "stack: terraform/stack\n",
			dirs: []string{"terraform/stack"},
			want: []project.Root{{
				Name:    filepath.Join("terraform", "stack"),
				Dir:     filepath.Join("terraform", "stack"),
				EnvsDir: filepath.Join("terraform", "envs"),
			}},
		},
		{
			name: "an explicit envs_dir overrides the sibling default",
			decl: "roots:\n  - dir: terraform/stack\n    envs_dir: envs\n    name: org\n",
			dirs: []string{"terraform/stack"},
			want: []project.Root{{Name: "org", Dir: filepath.Join("terraform", "stack"), EnvsDir: "envs"}},
		},
		{
			name:    "a dir that is not on disk",
			decl:    "roots:\n  - dir: nope\n",
			dirs:    []string{"infra"},
			wantErr: "does not exist",
		},
		{
			name:    "a dir escaping the repo",
			decl:    "roots:\n  - dir: ../elsewhere\n",
			dirs:    []string{"infra"},
			wantErr: "escapes the repo root",
		},
		{
			name:    "an envs_dir escaping the repo",
			decl:    "roots:\n  - dir: infra\n    envs_dir: ../envs\n",
			dirs:    []string{"infra"},
			wantErr: "escapes the repo root",
		},
		{
			name:    "an absolute dir",
			decl:    "roots:\n  - dir: /etc\n",
			dirs:    []string{"infra"},
			wantErr: "must be relative",
		},
		{
			name:    "duplicate root names",
			decl:    "roots:\n  - dir: a\n    name: main\n  - dir: b\n    name: main\n",
			dirs:    []string{"a", "b"},
			wantErr: `duplicate root name "main"`,
		},
		{
			name:    "duplicate root dirs",
			decl:    "roots:\n  - dir: infra\n  - dir: infra\n    name: second\n",
			dirs:    []string{"infra"},
			wantErr: `duplicate root dir "infra"`,
		},
		{
			name:    "a root with no dir",
			decl:    "roots:\n  - name: main\n",
			dirs:    []string{"infra"},
			wantErr: "has no `dir`",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeProjectDirs(t, withRootDecl(tc.decl), tc.dirs...)
			p, err := project.Load(root)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want mention of %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if !slices.Equal(p.Roots, tc.want) {
				t.Fatalf("roots = %+v, want %+v", p.Roots, tc.want)
			}
			// The absolute accessors must agree with the declared relative paths.
			for i, r := range p.Roots {
				if got, want := r.AbsDir(root), filepath.Join(root, tc.want[i].Dir); got != want {
					t.Errorf("root %d AbsDir = %q, want %q", i, got, want)
				}
				if got, want := r.AbsEnvsDir(root), filepath.Join(root, tc.want[i].EnvsDir); got != want {
					t.Errorf("root %d AbsEnvsDir = %q, want %q", i, got, want)
				}
			}
		})
	}
}

func TestSingleRootAccessorsRefuseToGuessOnAMultiRootDescriptor(t *testing.T) {
	// Returning the first root would mean quietly planning a different root module than
	// the operator asked for — exactly what the list form exists to make impossible.
	body := withRootDecl("roots:\n  - dir: infra\n    name: main\n  - dir: terraform/stack\n    name: org\n")
	p, err := project.Load(writeProjectDirs(t, body, "infra", "terraform/stack"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, call := range []struct {
		name string
		fn   func() (string, error)
	}{
		{"Stack", p.Stack},
		{"StackDir", p.StackDir},
		{"StackEnvsDir", p.StackEnvsDir},
	} {
		got, err := call.fn()
		if err == nil {
			t.Fatalf("%s() = %q with no error; want a select-one-by-name complaint", call.name, got)
		}
		if !strings.Contains(err.Error(), "select one by name") {
			t.Fatalf("%s() err = %v, want a select-one-by-name complaint", call.name, err)
		}
		for _, want := range []string{"main", "org"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s() err = %v, want it to name root %q", call.name, err, want)
			}
		}
	}
	if got := p.RootNames(); !slices.Equal(got, []string{"main", "org"}) {
		t.Fatalf("RootNames = %v", got)
	}
	r, err := p.SelectRoot("org")
	if err != nil {
		t.Fatalf("SelectRoot(org): %v", err)
	}
	if r.Dir != filepath.Join("terraform", "stack") || r.EnvsDir != filepath.Join("terraform", "envs") {
		t.Fatalf("SelectRoot(org) = %+v", r)
	}
	if _, err := p.SelectRoot("nope"); err == nil || !strings.Contains(err.Error(), "main, org") {
		t.Fatalf("SelectRoot(nope) err = %v, want the declared roots listed", err)
	}
}

func TestSingleRootAccessorsAnswerForTheStackScalar(t *testing.T) {
	// The back-compatibility contract: nothing that reads a single-root descriptor needs
	// to know the list form exists.
	root := writeProject(t, petlook, "infra")
	p, err := project.Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	stack, err := p.Stack()
	if err != nil || stack != "infra" {
		t.Fatalf("Stack() = %q, %v", stack, err)
	}
	dir, err := p.StackDir()
	if err != nil || dir != filepath.Join(root, "infra") {
		t.Fatalf("StackDir() = %q, %v", dir, err)
	}
	envs, err := p.StackEnvsDir()
	if err != nil || envs != filepath.Join(root, "envs") {
		t.Fatalf("StackEnvsDir() = %q, %v", envs, err)
	}
	sole, err := p.SoleRoot()
	if err != nil || sole.Name != "infra" {
		t.Fatalf("SoleRoot() = %+v, %v", sole, err)
	}
	// An unnamed root answers to its own directory, since Name defaults to Dir.
	if _, err := p.SelectRoot("infra"); err != nil {
		t.Fatalf("SelectRoot(infra): %v", err)
	}
}

func TestRootsDefaultsApplyToAHandBuiltProject(t *testing.T) {
	// Callers construct a Project directly in tests; the sibling default has to hold
	// there too rather than only on the Load path.
	p := project.Project{Root: "/repo", Roots: []project.Root{{Dir: "terraform/stack"}}}
	dir, err := p.StackDir()
	if err != nil || dir != filepath.Join("/repo", "terraform", "stack") {
		t.Fatalf("StackDir() = %q, %v", dir, err)
	}
	envs, err := p.StackEnvsDir()
	if err != nil || envs != filepath.Join("/repo", "terraform", "envs") {
		t.Fatalf("StackEnvsDir() = %q, %v", envs, err)
	}
}

func TestRootsEmptyListReadsAsNoRootRatherThanOneNamedBracket(t *testing.T) {
	p, err := project.Load(writeProject(t, withRootDecl("roots: []  # none yet\n"), "infra"))
	if err == nil || !strings.Contains(err.Error(), "roots") {
		t.Fatalf("err = %v, want a no-root complaint; got project %+v", err, p)
	}
}

func TestSoleRootOnADescriptorWithNoRoots(t *testing.T) {
	if _, err := (project.Project{}).SoleRoot(); err == nil ||
		!strings.Contains(err.Error(), "no Terraform root") {
		t.Fatalf("err = %v, want a no-root complaint", err)
	}
}
