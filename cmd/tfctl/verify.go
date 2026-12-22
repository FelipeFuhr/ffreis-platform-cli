package main

import (
	"fmt"

	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/project"
	"github.com/spf13/cobra"
)

// verifyAssumable calls STS to check each declared role can actually be assumed from
// here, rather than discovering it part-way through an apply.
//
// IMPORTANT, and printed in the output rather than buried here: for the `*_oidc` roles a
// success proves the role exists, its boundary is attached and its trust policy is
// well-formed — it does NOT prove a real GitHub Actions run will present a matching
// subject claim, because that needs the federated token this process does not have. Only
// the human-assumable roles can be verified end to end (modulo MFA). Reporting
// "assumable: yes" without that distinction would be the same species of false assurance
// this whole effort has been removing.
func verifyAssumable(cmd *cobra.Command, g *globals, p project.Project) error {
	if g.accountID == "" {
		return fmt.Errorf("--account-id (or AWS_ACCOUNT_ID) is required to verify role ARNs")
	}
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	cfg, err := g.cfgLoader()(ctx, g.profile, g.region)
	if err != nil {
		return err
	}
	callerARN, err := g.identity()(ctx, cfg)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "\nverifying as %s\n", callerARN)

	for _, env := range p.EnvNames() {
		e := p.Envs[env]
		for label, name := range map[string]string{
			"plan":       e.PlanRole,
			"plan_oidc":  e.PlanRoleOIDC,
			"apply":      e.ApplyRole,
			"apply_oidc": e.ApplyRoleOIDC,
		} {
			if name == "" {
				continue
			}
			arn := p.RoleARN(g.accountID, name)
			// Through the seam, not auth.AssumeProjectRole directly, so the reporting
			// logic is testable without AWS. The seam defaults to the real call.
			_, err := g.assumer()(ctx, cfg, callerARN, arn, g.region, "tfctl-verify-"+p.Slug)
			switch {
			case err != nil:
				_, _ = fmt.Fprintf(out, "  ✗ %-10s %s — %v\n", env+"/"+label, name, err)
			case isOIDC(label):
				_, _ = fmt.Fprintf(out, "  ✓ %-10s %s (exists and assumable from here; this does "+
					"NOT prove a GitHub Actions run presents a matching subject claim)\n",
					env+"/"+label, name)
			default:
				_, _ = fmt.Fprintf(out, "  ✓ %-10s %s\n", env+"/"+label, name)
			}
		}
	}
	return nil
}

func isOIDC(label string) bool { return len(label) > 5 && label[len(label)-5:] == "_oidc" }
