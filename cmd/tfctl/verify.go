package main

import (
	"fmt"
	"strings"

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
			exists, existErr := g.roleExists()(ctx, cfg, name)
			// Through the seam, not auth.AssumeProjectRole directly, so the reporting
			// logic is testable without AWS. The seam defaults to the real call.
			_, err := g.assumer()(ctx, cfg, callerARN, arn, g.region, "tfctl-verify-"+p.Slug)
			switch {
			case err == nil && isOIDC(label):
				_, _ = fmt.Fprintf(out, "  ✓ %-10s %s (exists and assumable from here; this does "+
					"NOT prove a GitHub Actions run presents a matching subject claim)\n",
					env+"/"+label, name)
			case err == nil:
				_, _ = fmt.Fprintf(out, "  ✓ %-10s %s\n", env+"/"+label, name)

			// AccessDenied on AssumeRole means the role EXISTS and this principal is simply
			// not in its trust policy — which is the normal, correct state for a role that
			// trusts only the GitHub OIDC provider or an MFA'd human. Reporting that as a
			// failure says a healthy role is broken, which is the opposite of useful.
			// AWS returns AccessDenied for an ABSENT role and an UNTRUSTED one alike — it
			// deliberately does not leak existence. So existence is measured with
			// iam:GetRole rather than inferred from the AssumeRole error; inferring it
			// would assert a fact that was never checked.
			case existErr != nil:
				_, _ = fmt.Fprintf(out, "  ? %-10s %s (cannot determine existence: %v)\n",
					env+"/"+label, name, existErr)
			case !exists:
				_, _ = fmt.Fprintf(out, "  ✗ %-10s %s — DOES NOT EXIST in account %s\n",
					env+"/"+label, name, g.accountID)
			case isNotTrusted(err):
				_, _ = fmt.Fprintf(out, "  • %-10s %s (exists; not assumable by %s — expected for a "+
					"role trusting only GitHub OIDC or an MFA'd human)\n",
					env+"/"+label, name, shortPrincipal(callerARN))
			default:
				_, _ = fmt.Fprintf(out, "  ✗ %-10s %s — %v\n", env+"/"+label, name, err)
			}
		}
	}
	return nil
}

func isOIDC(label string) bool { return len(label) > 5 && label[len(label)-5:] == "_oidc" }

// isNotTrusted reports an AccessDenied on sts:AssumeRole — the role exists, the caller is
// not a trusted principal for it.
func isNotTrusted(err error) bool {
	s := err.Error()
	return strings.Contains(s, "AccessDenied") && strings.Contains(s, "sts:AssumeRole")
}

// shortPrincipal trims an assumed-role ARN to its role name for readable output.
func shortPrincipal(arn string) string {
	if _, tail, ok := strings.Cut(arn, ":assumed-role/"); ok {
		if name, _, ok := strings.Cut(tail, "/"); ok {
			return name
		}
		return tail
	}
	return arn
}
