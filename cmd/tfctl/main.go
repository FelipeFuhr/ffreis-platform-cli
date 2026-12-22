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
}

func main() { os.Exit(run()) }

func run() int {
	g := &globals{}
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

	root.AddCommand(
		whoamiCmd(g),
		planCmd(g),
		applyCmd(g),
		app.NewVersionCommand(app.BuildInfo{Version: version, Commit: commit, BuildTime: buildTime}),
	)
	return app.Execute(root, os.Stderr)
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
	return &cobra.Command{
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
			_, _ = fmt.Fprintf(out, "stack         %s\n", p.Stack)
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
			if len(p.CostCenters) == 0 {
				_, _ = fmt.Fprintf(out, "cost centers  NONE — this stack sets no cost_center, so its "+
					"deployer role has no permissions boundary\n")
			} else {
				_, _ = fmt.Fprintf(out, "cost centers  %v\n", p.CostCenters)
			}
			return nil
		},
	}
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
			res, err := tfaction.RunPlan(cmd.Context(), tfaction.PlanOptions{
				Root:      p.Root,
				Stack:     p.Stack,
				Env:       g.env,
				Creds:     creds,
				Stdin:     cmd.InOrStdin(),
				Stdout:    cmd.OutOrStdout(),
				Stderr:    cmd.ErrOrStderr(),
				ExtraArgs: args,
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
			res, err := tfaction.RunApply(cmd.Context(), tfaction.ApplyOptions{
				Root:        p.Root,
				Stack:       p.Stack,
				Env:         g.env,
				Creds:       creds,
				Stdin:       cmd.InOrStdin(),
				Stdout:      cmd.OutOrStdout(),
				Stderr:      cmd.ErrOrStderr(),
				ExtraArgs:   args,
				AutoApprove: g.autoApp,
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
	if g.accountID == "" {
		return project.Project{}, auth.RawCreds{}, errors.New(
			"--account-id (or AWS_ACCOUNT_ID) is required to build this project's deployer role ARN")
	}
	cfg, err := auth.LoadAWSConfig(ctx, g.profile, region)
	if err != nil {
		return project.Project{}, auth.RawCreds{}, err
	}
	callerARN, err := callerIdentity(ctx, cfg)
	if err != nil {
		return project.Project{}, auth.RawCreds{}, err
	}
	session := fmt.Sprintf("tfctl-%s-%s", p.Slug, g.env)
	_, creds, err := auth.AssumeProjectRole(ctx, cfg, callerARN,
		p.RoleARN(g.accountID, roleName), region, session, nil)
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
