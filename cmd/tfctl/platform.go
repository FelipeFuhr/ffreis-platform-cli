package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/auth"
	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/project"
)

// --as-platform is the rescue path, and it exists because the per-project boundary has a
// bootstrap hole it cannot close on its own: each project's deployer roles are declared
// IN that project's own stack, so when a role's trust policy is wrong, the role that
// would fix it is the role that cannot be assumed. ffreis-platform-dashboard-infra hit
// exactly this — origin/main declares the correct `repo:ffreis-org/...` subject while the
// live role still trusts `repo:FelipeFuhr/...`, so its own CI can assume nothing and the
// fix can only be applied by the account owner.
//
// Platform holds that key. This flag is how platform spends it: no project role is
// assumed, the ambient (profile) credentials are used directly, and every invocation says
// so on stderr. It is never the normal path — a project operating its own stack must go
// through its own role, which is what every other invocation does.
const platformOverrideFlag = "as-platform"

// ambientCreds reads the credentials the configured profile already resolves to, instead
// of assuming a project role with them. Works for static, SSO and container profiles
// alike because it goes through the SDK's own provider chain.
func ambientCreds(ctx context.Context, cfg sdkaws.Config) (auth.RawCreds, error) {
	if cfg.Credentials == nil {
		return auth.RawCreds{}, errors.New(
			"no credential provider is configured, so --as-platform has nothing to operate with")
	}
	c, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return auth.RawCreds{}, fmt.Errorf("resolving ambient credentials for --as-platform: %w", err)
	}
	return auth.RawCreds{
		AccessKeyID:     c.AccessKeyID,
		SecretAccessKey: c.SecretAccessKey,
		SessionToken:    c.SessionToken,
		Region:          cfg.Region,
	}, nil
}

func (g *globals) ambient() func(context.Context, sdkaws.Config) (auth.RawCreds, error) {
	if g.ambientFn != nil {
		return g.ambientFn
	}
	return ambientCreds
}

// platformOverrideAllowed rejects the two situations where --as-platform is not a rescue
// but a mistake.
//
// In CI the job holds a project role by OIDC and nothing else; --as-platform there would
// quietly operate with whatever the job happens to have, under a name claiming platform
// authority. There is no rescue to perform from inside the repo whose role is broken.
//
// A caller already standing in a project deployer role is likewise not platform. Letting
// it through would print the platform banner over an ordinary scoped session and teach
// operators that the banner means nothing.
func platformOverrideAllowed(callerARN string, ci bool) error {
	if ci {
		return errors.New(
			"--as-platform is refused in CI: a workflow job holds this project's OIDC role, " +
				"not the account key. Run it locally with the platform profile instead")
	}
	if strings.Contains(callerARN, "-terraform-plan") || strings.Contains(callerARN, "-terraform-apply") {
		return fmt.Errorf(
			"--as-platform is refused: %s is already a project deployer role, not the account key. "+
				"Drop the flag to operate this stack normally", shortPrincipal(callerARN))
	}
	return nil
}

// announcePlatformOverride is deliberately loud and deliberately on stderr: it must be
// visible in a terminal and captured in a redirected log, because it records that the
// project boundary was stepped over on purpose.
func announcePlatformOverride(w io.Writer, p project.Project, env, purpose, callerARN, skippedRole string) {
	_, _ = fmt.Fprintf(w, "\n!! tfctl --%s: operating %s/%s as %s\n", platformOverrideFlag, p.Slug, env, shortPrincipal(callerARN))
	_, _ = fmt.Fprintf(w, "!! the project boundary is BYPASSED — %s was not assumed\n", skippedRole)
	_, _ = fmt.Fprintf(w, "!! use this only to repair a project that cannot operate its own stack (%s)\n\n", purpose)
}
