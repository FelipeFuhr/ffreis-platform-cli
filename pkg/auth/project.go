package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	sdkcfg "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// AssumeProjectRole assumes one project's own deployer role.
//
// This is the counterpart to AssumeAdminRole, and the one downstream project tooling
// must use. AssumeAdminRole hands back `platform-admin` — the account's own key — which
// is correct for the platform's own stacks (org, bootstrap, shared-infra) and wrong for
// everything else: a project CLI holding platform-admin can apply any other project's
// stack, which is precisely the isolation this exists to provide.
//
// roleARN comes from the caller's .tfproject.yaml descriptor and nowhere else. There is
// no flag or environment override by design.
func AssumeProjectRole(
	ctx context.Context,
	cfg sdkaws.Config,
	callerARN, roleARN, region, sessionName string,
	newSTSClient func(sdkaws.Config) STSAPI,
) (sdkaws.Config, RawCreds, error) {
	if newSTSClient == nil {
		newSTSClient = DefaultSTSClient
	}
	if roleARN == "" {
		return sdkaws.Config{}, RawCreds{}, errors.New("no deployer role ARN: refusing to operate a project stack with ambient credentials")
	}
	if strings.HasSuffix(callerARN, ":root") {
		return sdkaws.Config{}, RawCreds{}, errors.New("root AWS credentials are not permitted; use a named profile that can assume this project's deployer role")
	}

	// Already the right role (e.g. inside the project's own GitHub Actions job, where
	// the OIDC token assumed it directly) — re-assuming would be a pointless hop.
	if strings.Contains(callerARN, "assumed-role/"+roleNameOf(roleARN)+"/") {
		creds, err := cfg.Credentials.Retrieve(ctx)
		if err != nil {
			return sdkaws.Config{}, RawCreds{}, fmt.Errorf("retrieving current credentials: %w", err)
		}
		return cfg, RawCreds{
			AccessKeyID:     creds.AccessKeyID,
			SecretAccessKey: creds.SecretAccessKey,
			SessionToken:    creds.SessionToken,
			Region:          region,
		}, nil
	}

	out, err := newSTSClient(cfg).AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         sdkaws.String(roleARN),
		RoleSessionName: sdkaws.String(sessionName),
		DurationSeconds: sdkaws.Int32(3600),
	})
	if err != nil {
		return sdkaws.Config{}, RawCreds{}, fmt.Errorf("assuming %s: %w", roleARN, err)
	}

	rc := RawCreds{
		AccessKeyID:     sdkaws.ToString(out.Credentials.AccessKeyId),
		SecretAccessKey: sdkaws.ToString(out.Credentials.SecretAccessKey),
		SessionToken:    sdkaws.ToString(out.Credentials.SessionToken),
		Region:          region,
	}
	assumed, err := sdkcfg.LoadDefaultConfig(ctx,
		sdkcfg.WithRegion(region),
		sdkcfg.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(rc.AccessKeyID, rc.SecretAccessKey, rc.SessionToken),
		),
	)
	if err != nil {
		return sdkaws.Config{}, RawCreds{}, fmt.Errorf("building assumed-role config: %w", err)
	}
	return assumed, rc, nil
}

// roleNameOf pulls the bare role name out of an ARN, path and all
// (arn:aws:iam::123:role/platform/petlook-deployer -> petlook-deployer).
func roleNameOf(roleARN string) string {
	_, tail, found := strings.Cut(roleARN, ":role/")
	if !found {
		return roleARN
	}
	if idx := strings.LastIndex(tail, "/"); idx >= 0 {
		return tail[idx+1:]
	}
	return tail
}
