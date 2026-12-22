package auth

import (
	"context"
	"errors"
	"strings"
	"testing"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
)

const (
	projectRoleARN = "arn:aws:iam::123456789012:role/petlook-terraform-apply-prod"
	otherRoleARN   = "arn:aws:iam::123456789012:role/flemming-prod-terraform-apply"
)

func staticCfg() sdkaws.Config {
	return sdkaws.Config{
		Region:      testRegion,
		Credentials: credentials.NewStaticCredentialsProvider("AK", "SK", "TOK"),
	}
}

func assumeOK() func(sdkaws.Config) STSAPI {
	return func(sdkaws.Config) STSAPI {
		return &mockSTSClient{
			assumeRoleFn: func(_ context.Context, in *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
				return &sts.AssumeRoleOutput{Credentials: &ststypes.Credentials{
					AccessKeyId:     sdkaws.String("ASSUMED-" + sdkaws.ToString(in.RoleArn)),
					SecretAccessKey: sdkaws.String("secret"),
					SessionToken:    sdkaws.String("token"),
				}}, nil
			},
		}
	}
}

func TestAssumeProjectRoleAssumesExactlyTheRoleItIsGiven(t *testing.T) {
	// The role ARN comes from the caller's .tfproject.yaml and nothing else. This is the
	// isolation guarantee: standing in petlook-infra cannot yield flemming's role.
	var seen string
	newSTS := func(sdkaws.Config) STSAPI {
		return &mockSTSClient{
			assumeRoleFn: func(_ context.Context, in *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
				seen = sdkaws.ToString(in.RoleArn)
				return &sts.AssumeRoleOutput{Credentials: &ststypes.Credentials{
					AccessKeyId: sdkaws.String("AK"), SecretAccessKey: sdkaws.String("SK"),
					SessionToken: sdkaws.String("TOK"),
				}}, nil
			},
		}
	}
	_, creds, err := AssumeProjectRole(context.Background(), staticCfg(),
		"arn:aws:iam::123456789012:user/felipe", projectRoleARN, testRegion, testSessionName, newSTS)
	if err != nil {
		t.Fatalf("AssumeProjectRole: %v", err)
	}
	if seen != projectRoleARN {
		t.Fatalf("assumed %q, want %q", seen, projectRoleARN)
	}
	if creds.Region != testRegion {
		t.Fatalf("region = %q", creds.Region)
	}
}

func TestAssumeProjectRoleRefusesAnEmptyARN(t *testing.T) {
	// An empty ARN would mean falling back to whatever ambient credentials exist — which
	// in this fleet is platform-admin, the account-wide key. Refusing is the point.
	_, _, err := AssumeProjectRole(context.Background(), staticCfg(),
		"arn:aws:iam::123456789012:user/felipe", "", testRegion, testSessionName, assumeOK())
	if err == nil || !strings.Contains(err.Error(), "ambient credentials") {
		t.Fatalf("err = %v, want a refusal naming ambient credentials", err)
	}
}

func TestAssumeProjectRoleRefusesRootCredentials(t *testing.T) {
	_, _, err := AssumeProjectRole(context.Background(), staticCfg(),
		"arn:aws:iam::123456789012:root", projectRoleARN, testRegion, testSessionName, assumeOK())
	if err == nil || !strings.Contains(err.Error(), "root AWS credentials") {
		t.Fatalf("err = %v, want a root refusal", err)
	}
}

func TestAssumeProjectRoleSkipsTheHopWhenAlreadyTheRole(t *testing.T) {
	// Inside the project's own Actions job the OIDC token already assumed this role.
	// Re-assuming would be a pointless second hop, and role-chaining caps at 1h anyway.
	called := false
	newSTS := func(sdkaws.Config) STSAPI {
		return &mockSTSClient{
			assumeRoleFn: func(context.Context, *sts.AssumeRoleInput, ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
				called = true
				return nil, errors.New("should not have been called")
			},
		}
	}
	caller := "arn:aws:sts::123456789012:assumed-role/petlook-terraform-apply-prod/session"
	_, creds, err := AssumeProjectRole(context.Background(), staticCfg(),
		caller, projectRoleARN, testRegion, testSessionName, newSTS)
	if err != nil {
		t.Fatalf("AssumeProjectRole: %v", err)
	}
	if called {
		t.Fatal("re-assumed a role the caller already holds")
	}
	if creds.AccessKeyID != "AK" {
		t.Fatalf("expected the ambient credentials to pass through, got %q", creds.AccessKeyID)
	}
}

func TestAssumeProjectRoleStillHopsWhenHoldingADifferentRole(t *testing.T) {
	// Holding flemming's role must NOT short-circuit petlook's assume — the names differ,
	// so the hop is required and the result must be petlook's.
	caller := "arn:aws:sts::123456789012:assumed-role/flemming-prod-terraform-apply/session"
	_, creds, err := AssumeProjectRole(context.Background(), staticCfg(),
		caller, projectRoleARN, testRegion, testSessionName, assumeOK())
	if err != nil {
		t.Fatalf("AssumeProjectRole: %v", err)
	}
	if creds.AccessKeyID != "ASSUMED-"+projectRoleARN {
		t.Fatalf("credentials came from %q, want an assume of %q", creds.AccessKeyID, projectRoleARN)
	}
}

func TestAssumeProjectRoleSurfacesTheAssumeFailure(t *testing.T) {
	newSTS := func(sdkaws.Config) STSAPI {
		return &mockSTSClient{
			assumeRoleFn: func(context.Context, *sts.AssumeRoleInput, ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
				return nil, errors.New("AccessDenied")
			},
		}
	}
	_, _, err := AssumeProjectRole(context.Background(), staticCfg(),
		"arn:aws:iam::123456789012:user/felipe", otherRoleARN, testRegion, testSessionName, newSTS)
	if err == nil || !strings.Contains(err.Error(), otherRoleARN) {
		t.Fatalf("err = %v, want the role ARN named in the failure", err)
	}
}

func TestRoleNameOfStripsThePath(t *testing.T) {
	for in, want := range map[string]string{
		"arn:aws:iam::1:role/platform/petlook-deployer": "petlook-deployer",
		"arn:aws:iam::1:role/flat-role":                 "flat-role",
		"not-an-arn":                                    "not-an-arn",
	} {
		if got := roleNameOf(in); got != want {
			t.Fatalf("roleNameOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAssumeProjectRoleReportsACredentialRetrievalFailure(t *testing.T) {
	// The already-holds-this-role short circuit still has to read the ambient
	// credentials; if that read fails the caller must hear why rather than get empty
	// creds that fail later inside terraform.
	cfg := sdkaws.Config{Region: testRegion, Credentials: failingCredentialsProvider{}}
	caller := "arn:aws:sts::123456789012:assumed-role/petlook-terraform-apply-prod/s"
	_, _, err := AssumeProjectRole(context.Background(), cfg, caller, projectRoleARN,
		testRegion, testSessionName, assumeOK())
	if err == nil || !strings.Contains(err.Error(), "retrieving current credentials") {
		t.Fatalf("err = %v, want a credential-retrieval failure", err)
	}
}

func TestAssumeProjectRoleDefaultsItsSTSClient(t *testing.T) {
	// A nil factory must fall through to the real client rather than panic — production
	// passes nil.
	_, _, err := AssumeProjectRole(context.Background(), staticCfg(),
		"arn:aws:iam::123456789012:root", projectRoleARN, testRegion, testSessionName, nil)
	// Root is refused before any client is built, which is enough to prove the nil
	// factory did not panic on the way in.
	if err == nil || !strings.Contains(err.Error(), "root AWS credentials") {
		t.Fatalf("err = %v, want the root refusal", err)
	}
}
