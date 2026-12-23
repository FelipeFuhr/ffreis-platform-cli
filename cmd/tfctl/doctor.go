package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/project"
	"github.com/spf13/cobra"
)

// Readiness checks that need NO credentials. Every one corresponds to something the
// per-project-role rollout discovered by hand, repo by repo — the checklist stops being
// worth a person's attention somewhere around the fifth repo and there are 28.
const (
	statusOK   = "ok"
	statusWarn = "warn"
	statusFail = "fail"
)

type check struct {
	status string
	title  string
	detail string
}

func (c check) line() string {
	mark := map[string]string{statusOK: "✓", statusWarn: "!", statusFail: "✗"}[c.status]
	if c.detail == "" {
		return fmt.Sprintf("  %s %s", mark, c.title)
	}
	return fmt.Sprintf("  %s %s — %s", mark, c.title, c.detail)
}

func doctorCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check this project is ready to be operated, without touching AWS",
		Long: "Runs every readiness check that can be answered from the repo alone: whether a " +
			"deployer role is declared, whether its name resolves, whether each environment " +
			"has committed variable values, whether the stack is tagged so a permissions " +
			"boundary can bind to it, and whether CI can actually give plan and apply " +
			"different roles. No credentials required; nothing is mutated.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := loadProject()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "%s (%s, tier %s)\n", p.Slug, p.Repo, p.Tier)
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			checks := append(roleChecks(ctx, p), repoChecks(p)...)
			var fails, warns int
			for _, c := range checks {
				_, _ = fmt.Fprintln(out, c.line())
				switch c.status {
				case statusFail:
					fails++
				case statusWarn:
					warns++
				}
			}
			_, _ = fmt.Fprintf(out, "\n%d ok, %d warning(s), %d failure(s)\n",
				len(checks)-fails-warns, warns, fails)
			if fails > 0 {
				return fmt.Errorf("%d readiness check(s) failed", fails)
			}
			return nil
		},
	}
}

func roleChecks(ctx context.Context, p project.Project) []check {
	var out []check
	// Two roots at the same depth share one envs directory, so the tfvars check below
	// would otherwise report the same file once per root.
	checkedTfvars := map[string]bool{}
	for _, env := range p.EnvNames() {
		e := p.Envs[env]
		// An apply role is what makes the project operable by anything other than
		// platform's account-wide key.
		switch {
		case e.ApplyRole == "" && e.ApplyRoleOIDC == "":
			out = append(out, check{statusFail, "apply role (" + env + ")",
				"none declared — applying still needs platform's own credentials"})
		case strings.Contains(e.ApplyRole+e.ApplyRoleOIDC, "${"):
			out = append(out, check{statusFail, "apply role (" + env + ")",
				"name unresolved; project_name has no value this repo commits"})
		default:
			out = append(out, check{statusOK, "apply role (" + env + ")",
				firstNonEmpty(e.ApplyRoleOIDC, e.ApplyRole)})
		}
		if e.PlanRole == "" && e.PlanRoleOIDC == "" {
			out = append(out, check{statusWarn, "plan role (" + env + ")",
				"none declared — a plan runs with whatever credentials the caller has"})
		}
		// A state location with no variable values cannot be planned at all when any
		// variable lacks a default.
		//
		// Tested for being COMMITTED, not merely present: a repo whose .gitignore
		// blanket-excludes *.tfvars keeps the file on the operator's disk while CI never
		// receives it, so a presence check passes locally and the plan fails in CI. That
		// is exactly how casaboa's roles ended up live in AWS with names nothing in the
		// repo could resolve.
		// Per root, and under the root's OWN envs directory: that directory is the
		// root module's sibling, not the repo top, which is what `terraform/stack`
		// repos like ffreis-platform-org get wrong when the top is assumed.
		for _, r := range p.Roots {
			rel := filepath.Join(r.EnvsDir, env, "terraform.tfvars")
			if checkedTfvars[rel] {
				continue
			}
			checkedTfvars[rel] = true
			switch {
			case !fileExists(filepath.Join(p.Root, rel)):
				out = append(out, check{statusFail, rel,
					"missing — the env declares a backend but no variable values"})
			case !gitTracked(ctx, p.Root, rel):
				out = append(out, check{statusFail, rel,
					"present on disk but NOT committed — CI will never see it"})
			}
		}
	}
	return out
}

func repoChecks(p project.Project) []check {
	var out []check

	// The permissions boundary matches on CostCenter; without it the role is unbounded.
	if len(p.CostCenters) == 0 {
		out = append(out, check{statusFail, "cost_center",
			"not set in the stack — no permissions boundary can bind to this project"})
	} else {
		out = append(out, check{statusOK, "cost_center", strings.Join(p.CostCenters, ", ")})
	}

	// Stock Terraform boilerplate ignores every *.tfvars on the assumption they hold
	// secrets. This fleet commits a non-secret one per env, so the blanket pattern
	// silently drops the file that carries the project's own variable values.
	if body := readUnder(p.Root, ".gitignore"); body != "" {
		blanket := regexp.MustCompile(`(?m)^\s*\*\.tfvars(\.json)?\s*$`).MatchString(body)
		exception := regexp.MustCompile(`(?m)^\s*!.*tfvars`).MatchString(body)
		if blanket && !exception {
			out = append(out, check{statusFail, ".gitignore",
				"blanket-excludes *.tfvars with no exception; add `!envs/*/terraform.tfvars`"})
		}
	}

	out = append(out, secretShadowCheck(p)...)
	out = append(out, sonarRootCheck(p)...)
	return out
}

// secretShadowCheck catches plan and apply sharing one environment-scoped secret.
//
// A GitHub Environment scopes secrets by environment NAME, not by job. If
// terraform-plan.yml and terraform-apply.yml both declare `environment: prod` and both
// reference the same secret name, that one secret serves both and there is no way to
// give plan a read-only role and apply a write one — the whole point of having two.
// This broke flemming's live plan-prod when an apply-role ARN was wired as the shared
// name.
func secretShadowCheck(p project.Project) []check {
	plan := readWorkflow(p, "terraform-plan.yml")
	apply := readWorkflow(p, "terraform-apply.yml")
	if plan == "" || apply == "" {
		return nil
	}
	planEnvs, applyEnvs := declaredEnvironments(plan), declaredEnvironments(apply)
	shared := ""
	for e := range planEnvs {
		if applyEnvs[e] {
			shared = e
			break
		}
	}
	if shared == "" {
		return nil
	}
	common := intersect(secretNames(plan), secretNames(apply))
	if len(common) == 0 {
		return []check{{statusOK, "plan/apply secret isolation",
			"both use environment " + shared + " but reference different secret names"}}
	}
	return []check{{statusFail, "plan/apply secret isolation",
		fmt.Sprintf("both declare environment %q and share secret %s — plan and apply "+
			"cannot be given different roles", shared, strings.Join(common, ", "))}}
}

// sonarRootCheck catches sonar.sources pointing at a directory this repo does not use as
// its Terraform root — the generic template defaults to `infra`, and the `stack/` repos
// inherited it, so Sonar analysed nothing.
func sonarRootCheck(p project.Project) []check {
	raw := readUnder(p.Root, "sonar-project.properties")
	if raw == "" {
		return nil
	}
	m := regexp.MustCompile(`(?m)^\s*sonar\.sources\s*=\s*(\S+)`).FindStringSubmatch(raw)
	if m == nil {
		return nil
	}
	dirs := make([]string, 0, len(p.Roots))
	for _, r := range p.Roots {
		dirs = append(dirs, r.Dir)
	}
	for _, src := range strings.Split(m[1], ",") {
		if slices.Contains(dirs, strings.TrimSpace(src)) {
			return []check{{statusOK, "sonar.sources", m[1]}}
		}
	}
	return []check{{statusWarn, "sonar.sources",
		fmt.Sprintf("%q does not include this repo's Terraform root %q — Sonar is analysing the wrong tree",
			m[1], strings.Join(dirs, ", "))}}
}

// gitEnv returns the current environment with git's hook-injected variables REMOVED.
//
// Setting them to an empty string is not enough — git treats a present-but-empty GIT_DIR
// as invalid and exits 128. They have to be absent.
func gitEnv() []string {
	strip := map[string]bool{
		"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true,
		"GIT_OBJECT_DIRECTORY": true, "GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	}
	out := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if k, _, ok := strings.Cut(kv, "="); !ok || !strip[k] {
			out = append(out, kv)
		}
	}
	return out
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// gitTracked reports whether git has the path in its index. A gitignored-but-present
// file is the failure mode this exists to catch.
func gitTracked(ctx context.Context, root, rel string) bool {
	// Refuse before invoking git at all if the path is not provably inside the project.
	if _, err := safeJoin(root, rel); err != nil {
		return false
	}
	// Resolve git to an absolute path rather than letting the OS search PATH, so the
	// binary executed cannot depend on the caller's environment. Combined with the
	// safeJoin check above and `--` before the path, there is no tainted input left:
	// the executable is fixed, the arguments are fixed, and rel cannot escape the root
	// or be read as a flag.
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return false
	}
	// #nosec G204 -- gitBin is LookPath("git"), a literal; every other argument is a
	// literal except root and rel, both validated by safeJoin above, with rel passed
	// after "--" so it cannot be read as a flag. Nothing here reaches a shell.
	cmd := exec.CommandContext(ctx, gitBin, "-C", root, "ls-files", "--error-unmatch", "--", rel)
	// GIT_DIR/GIT_WORK_TREE override -C, and tfctl may well run from inside a git hook
	// (a pre-push `make` target, for instance). Without stripping them this would answer
	// about whatever repo the hook belongs to rather than the project being checked.
	cmd.Env = gitEnv()
	out, err := cmd.Output()
	return err == nil && len(out) > 0
}

func readWorkflow(p project.Project, name string) string {
	return readUnder(p.Root, filepath.Join(".github", "workflows", name))
}

func declaredEnvironments(body string) map[string]bool {
	out := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^\s*environment:\s*"?([A-Za-z0-9_-]+)"?`).FindAllStringSubmatch(body, -1) {
		out[m[1]] = true
	}
	return out
}

func secretNames(body string) []string {
	var out []string
	for _, m := range regexp.MustCompile(`secrets\.([A-Z0-9_]+)`).FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	return out
}

func intersect(a, b []string) []string {
	in := map[string]bool{}
	for _, x := range b {
		in[x] = true
	}
	seen, out := map[string]bool{}, []string{}
	for _, x := range a {
		if in[x] && !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
