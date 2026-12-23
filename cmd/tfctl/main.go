// Command tfctl operates ONE Terraform project — the one whose .tfproject.yaml governs
// the directory it is run in.
//
// Why one binary and not one per repo: the fleet previously tried per-repo CLIs and
// eight of twelve infra repos ended up shipping a byte-identical 121-LOC cobra scaffold
// whose plan/apply/nuke were fmt.Printf no-ops that exited 0 — `make go-apply` compiled,
// printed a line, applied nothing, and two repos' AGENTS.md actively told agents to use
// it instead of terraform. One real binary plus 28 descriptors cannot rot that way.
//
// Isolation is structural, not advisory: the role tfctl assumes is read from the
// descriptor and there is no --role flag, no TFCTL_ROLE variable and no override. To act
// as flemming you must be standing in flemming-infra.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/app"
	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/auth"
	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/project"
	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/tfaction"
	"github.com/spf13/cobra"
)

// Injected at link time by the Makefile.
var (
	version   = "dev"
	commit    = "none"
	buildTime = "unknown"
)

type globals struct {
	env       string
	profile   string
	accountID string
	region    string
	autoApp   bool
	verify    bool
	targets   []string

	// asPlatform bypasses the project role entirely and operates with the ambient
	// (platform) credentials. See cmd/tfctl/platform.go for why it exists.
	asPlatform bool

	// Seams. Nil means the real AWS/terraform path; a test supplies fakes so the happy
	// path is exercised without credentials or a terraform binary. Unexported, so no
	// caller outside this package can redirect where a command actually goes.
	loadConfig   func(context.Context, string, string) (sdkaws.Config, error)
	whoAmI       func(context.Context, sdkaws.Config) (string, error)
	assumeRole   func(context.Context, sdkaws.Config, string, string, string, string) (auth.RawCreds, error)
	runPlan      func(context.Context, tfaction.PlanOptions) (tfaction.PlanResult, error)
	runApply     func(context.Context, tfaction.ApplyOptions) (tfaction.ApplyResult, error)
	roleExistsFn func(context.Context, sdkaws.Config, string) (bool, error)
	ambientFn    func(context.Context, sdkaws.Config) (auth.RawCreds, error)
}

func (g *globals) cfgLoader() func(context.Context, string, string) (sdkaws.Config, error) {
	if g.loadConfig != nil {
		return g.loadConfig
	}
	return auth.LoadAWSConfig
}

func (g *globals) identity() func(context.Context, sdkaws.Config) (string, error) {
	if g.whoAmI != nil {
		return g.whoAmI
	}
	return callerIdentity
}

func (g *globals) assumer() func(context.Context, sdkaws.Config, string, string, string, string) (auth.RawCreds, error) {
	if g.assumeRole != nil {
		return g.assumeRole
	}
	return func(ctx context.Context, cfg sdkaws.Config, callerARN, roleARN, region, session string) (auth.RawCreds, error) {
		_, creds, err := auth.AssumeProjectRole(ctx, cfg, callerARN, roleARN, region, session, nil)
		return creds, err
	}
}

// roleExists measures whether a role is present, via iam:GetRole. Separate from the
// AssumeRole probe because AccessDenied cannot distinguish absent from untrusted.
func (g *globals) roleExists() func(context.Context, sdkaws.Config, string) (bool, error) {
	if g.roleExistsFn != nil {
		return g.roleExistsFn
	}
	return func(ctx context.Context, cfg sdkaws.Config, name string) (bool, error) {
		_, err := iam.NewFromConfig(cfg).GetRole(ctx, &iam.GetRoleInput{RoleName: sdkaws.String(name)})
		if err == nil {
			return true, nil
		}
		var nse *iamtypes.NoSuchEntityException
		if errors.As(err, &nse) {
			return false, nil
		}
		return false, err
	}
}

func (g *globals) planner() func(context.Context, tfaction.PlanOptions) (tfaction.PlanResult, error) {
	if g.runPlan != nil {
		return g.runPlan
	}
	return tfaction.RunPlan
}

func (g *globals) applier() func(context.Context, tfaction.ApplyOptions) (tfaction.ApplyResult, error) {
	if g.runApply != nil {
		return g.runApply
	}
	return tfaction.RunApply
}

func main() { os.Exit(run()) }

func run() int {
	return app.Execute(newRoot(&globals{}), os.Stderr)
}

// newRoot builds the command tree. Separated from run() so a test can assert the surface
// — notably that no role flag exists — without executing anything.
func newRoot(g *globals) *cobra.Command {
	root := &cobra.Command{
		Use:   "tfctl",
		Short: "Operate this project's Terraform stack, scoped to this project's own role",
		Long: "tfctl reads .tfproject.yaml from the current directory (or a parent) and " +
			"operates only that project's stack, assuming only that project's deployer " +
			"role. There is no way to point it at another project.",
		SilenceUsage: true,
	}
	pf := root.PersistentFlags()
	pf.StringVar(&g.env, "env", "", "environment to operate (must be declared in .tfproject.yaml)")
	pf.StringVar(&g.profile, "profile", os.Getenv("AWS_PROFILE"), "AWS profile to authenticate with")
	pf.StringVar(&g.accountID, "account-id", os.Getenv("AWS_ACCOUNT_ID"), "AWS account holding the deployer role")
	pf.StringVar(&g.region, "region", envOr("AWS_REGION", "us-east-1"), "AWS region")
	pf.BoolVar(&g.asPlatform, platformOverrideFlag, false,
		"operate this stack with the ambient platform credentials instead of the project's "+
			"deployer role — for repairing a project that cannot assume its own role")

	root.AddCommand(
		whoamiCmd(g),
		doctorCmd(g),
		planCmd(g),
		applyCmd(g),
		app.NewVersionCommand(app.BuildInfo{Version: version, Commit: commit, BuildTime: buildTime}),
	)
	return root
}

// loadProject resolves the governing descriptor and refuses a descriptor that does not
// actually contain the caller's directory.
func loadProject() (project.Project, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return project.Project{}, fmt.Errorf("resolving working directory: %w", err)
	}
	p, err := project.Load(cwd)
	if err != nil {
		if errors.Is(err, project.ErrNotFound) {
			return project.Project{}, fmt.Errorf(
				"%w — tfctl operates one project and must be run inside its repo; "+
					"run `fleet-tf-management.py --sync-projects` if this repo has a stack but no descriptor", err)
		}
		return project.Project{}, err
	}
	if !p.Confines(cwd) {
		return project.Project{}, fmt.Errorf("%s at %s does not govern %s", project.Descriptor, p.Root, cwd)
	}
	return p, nil
}

func whoamiCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "whoami",
		Short: "Show which project, stack, environments and role govern this directory",
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := loadProject()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "project       %s\n", p.Slug)
			_, _ = fmt.Fprintf(out, "repo          %s\n", p.Repo)
			for _, r := range p.Roots {
				label := "stack"
				if len(p.Roots) > 1 {
					label = "root " + r.Name
				}
				_, _ = fmt.Fprintf(out, "%-13s %s (envs %s)\n", label, r.Dir, r.EnvsDir)
			}
			_, _ = fmt.Fprintf(out, "tier          %s\n", p.Tier)
			_, _ = fmt.Fprintf(out, "environments  %v\n", p.EnvNames())
			ctx := "local"
			if inCI() {
				ctx = "GitHub Actions"
			}
			_, _ = fmt.Fprintf(out, "context       %s (selects the %s role variant)\n",
				ctx, map[bool]string{true: "OIDC", false: "human"}[inCI()])
			for _, env := range p.EnvNames() {
				for _, purpose := range []string{"plan", "apply"} {
					name, err := p.RoleFor(env, purpose, inCI())
					if err != nil {
						_, _ = fmt.Fprintf(out, "  %-6s %-5s UNUSABLE — %v\n", env, purpose, err)
						continue
					}
					_, _ = fmt.Fprintf(out, "  %-6s %-5s %s\n", env, purpose, name)
				}
			}
			if g.verify {
				if err := verifyAssumable(cmd, g, p); err != nil {
					return err
				}
			}
			if len(p.CostCenters) == 0 {
				_, _ = fmt.Fprintf(out, "cost centers  NONE — this stack sets no cost_center, so its "+
					"deployer role has no permissions boundary\n")
			} else {
				_, _ = fmt.Fprintf(out, "cost centers  %v\n", p.CostCenters)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&g.verify, "verify", false,
		"additionally call STS to check each role can actually be assumed from here")
	return cmd
}

func planCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "plan",
		Short: "terraform plan this project's stack for --env",
		RunE: func(cmd *cobra.Command, args []string) error {
			p, creds, err := prepare(cmd.Context(), g, "plan")
			if err != nil {
				return err
			}
			stack, err := p.Stack()
			if err != nil {
				return err
			}
			res, err := g.planner()(cmd.Context(), tfaction.PlanOptions{
				Root:       p.Root,
				Stack:      stack,
				Env:        g.env,
				Creds:      creds,
				Stdin:      cmd.InOrStdin(),
				Stdout:     cmd.OutOrStdout(),
				Stderr:     cmd.ErrOrStderr(),
				ExtraArgs:  append(targetArgs(g.targets), args...),
				EnsureInit: ensureInitForEnv(p, p.Envs[g.env]),
			})
			if err != nil {
				return err
			}
			if res.ExitCode != 0 {
				return fmt.Errorf("terraform plan exited %d", res.ExitCode)
			}
			if res.HasChanges {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "\nplan has changes for %s/%s\n", p.Slug, g.env)
			}
			return nil
		},
	}
	cmd.Flags().StringSliceVar(&g.targets, "target", nil,
		"restrict the plan to these resource addresses (repeatable)")
	return cmd
}

func applyCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "terraform apply this project's stack for --env",
		RunE: func(cmd *cobra.Command, args []string) error {
			p, creds, err := prepare(cmd.Context(), g, "apply")
			if err != nil {
				return err
			}
			stack, err := p.Stack()
			if err != nil {
				return err
			}
			res, err := g.applier()(cmd.Context(), tfaction.ApplyOptions{
				Root:        p.Root,
				Stack:       stack,
				Env:         g.env,
				Creds:       creds,
				Stdin:       cmd.InOrStdin(),
				Stdout:      cmd.OutOrStdout(),
				Stderr:      cmd.ErrOrStderr(),
				ExtraArgs:   append(targetArgs(g.targets), args...),
				AutoApprove: g.autoApp,
				EnsureInit:  ensureInitForEnv(p, p.Envs[g.env]),
			})
			if err != nil {
				return err
			}
			if res.ExitCode != 0 {
				return fmt.Errorf("terraform apply exited %d", res.ExitCode)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&g.autoApp, "auto-approve", false, "skip the interactive approval prompt")
	cmd.Flags().StringSliceVar(&g.targets, "target", nil,
		"restrict to these resource addresses (repeatable). The role rollout applies one "+
			"IAM resource at a time; hand-assembling six -target flags is where mistakes live")
	return cmd
}

// inCI reports whether we are inside a GitHub Actions job, which decides whether the
// OIDC or the human role variant is assumable.
func inCI() bool { return os.Getenv("GITHUB_ACTIONS") == "true" }

// prepare resolves the project, validates the environment, and assumes the role THIS
// project declares for the given purpose. Every command that talks to AWS goes through
// it, so none can skip the scoping — and plan deliberately assumes the read-only plan
// role rather than the write role.
func prepare(ctx context.Context, g *globals, purpose string) (project.Project, auth.RawCreds, error) {
	p, err := loadProject()
	if err != nil {
		return project.Project{}, auth.RawCreds{}, err
	}
	// Resolved before any AWS call: a descriptor declaring several roots cannot be
	// planned or applied until one is selected, and that is answerable from the repo
	// alone. Deferring it would spend a role assumption to reach the same error.
	if _, err := p.SoleRoot(); err != nil {
		return project.Project{}, auth.RawCreds{}, err
	}
	if g.env == "" {
		return project.Project{}, auth.RawCreds{}, fmt.Errorf(
			"--env is required (declared for %s: %v)", p.Slug, p.EnvNames())
	}
	env, err := p.Env(g.env)
	if err != nil {
		return project.Project{}, auth.RawCreds{}, err
	}
	roleName, err := p.RoleFor(g.env, purpose, inCI())
	if err != nil {
		return project.Project{}, auth.RawCreds{}, err
	}
	region := g.region
	if env.Region != "" {
		region = env.Region
	}
	// Not required under --as-platform: no project role ARN is constructed on that path,
	// and demanding the account id would put an avoidable obstacle in front of a rescue.
	if g.accountID == "" && !g.asPlatform {
		return project.Project{}, auth.RawCreds{}, errors.New(
			"--account-id (or AWS_ACCOUNT_ID) is required to build this project's deployer role ARN")
	}
	cfg, err := g.cfgLoader()(ctx, g.profile, region)
	if err != nil {
		return project.Project{}, auth.RawCreds{}, err
	}
	callerARN, err := g.identity()(ctx, cfg)
	if err != nil {
		return project.Project{}, auth.RawCreds{}, err
	}
	if g.asPlatform {
		if err := platformOverrideAllowed(callerARN, inCI()); err != nil {
			return project.Project{}, auth.RawCreds{}, err
		}
		creds, err := g.ambient()(ctx, cfg)
		if err != nil {
			return project.Project{}, auth.RawCreds{}, err
		}
		if creds.Region == "" {
			creds.Region = region
		}
		announcePlatformOverride(os.Stderr, p, g.env, purpose, callerARN, roleName)
		return p, creds, nil
	}

	// Purpose is in the session name so CloudTrail distinguishes a plan from an apply.
	session := fmt.Sprintf("tfctl-%s-%s-%s", p.Slug, g.env, purpose)
	creds, err := g.assumer()(ctx, cfg, callerARN,
		p.RoleARN(g.accountID, roleName), region, session)
	if err != nil {
		return project.Project{}, auth.RawCreds{}, err
	}
	return p, creds, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// callerIdentity reports the ARN the ambient credentials resolve to, so
// AssumeProjectRole can refuse root and skip a redundant hop when the caller already
// holds the project's own role (as it does inside that project's Actions job).
func callerIdentity(ctx context.Context, cfg sdkaws.Config) (string, error) {
	out, err := auth.DefaultSTSClient(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", fmt.Errorf("resolving caller identity: %w", err)
	}
	return sdkaws.ToString(out.Arn), nil
}
