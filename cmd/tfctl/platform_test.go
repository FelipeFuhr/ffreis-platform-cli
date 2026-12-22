package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/auth"
	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/project"
)

func TestPlatformOverrideIsRefusedWhereItIsNotARescue(t *testing.T) {
	const platformARN = "arn:aws:sts::331258178424:assumed-role/platform-admin/felipe"

	for _, tc := range []struct {
		name      string
		callerARN string
		ci        bool
		wantErr   string
	}{
		{
			name:      "the account key, locally, is the one allowed case",
			callerARN: platformARN,
		},
		{
			name:      "a CI job holds a project OIDC role, never the account key",
			callerARN: platformARN,
			ci:        true,
			wantErr:   "refused in CI",
		},
		{
			name:      "a caller already in a plan role is not platform",
			callerARN: "arn:aws:sts::331258178424:assumed-role/petlook-dev-terraform-plan/tfctl",
			wantErr:   "already a project deployer role",
		},
		{
			name:      "a caller already in an apply role is not platform",
			callerARN: "arn:aws:sts::331258178424:assumed-role/petlook-dev-terraform-apply/tfctl",
			wantErr:   "already a project deployer role",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := platformOverrideAllowed(tc.callerARN, tc.ci)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected refusal: %v", err)
			case tc.wantErr != "" && err == nil:
				t.Fatalf("expected a refusal mentioning %q, got nil", tc.wantErr)
			case tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr):
				t.Fatalf("refusal %q does not mention %q", err, tc.wantErr)
			}
		})
	}
}

func TestAnnouncePlatformOverrideNamesTheBoundaryItCrosses(t *testing.T) {
	var out strings.Builder
	announcePlatformOverride(&out,
		project.Project{Slug: "ffreis-dashboard"},
		"prod", "apply",
		"arn:aws:sts::331258178424:assumed-role/platform-admin/felipe",
		"ffreis-dashboard-prod-terraform-apply")

	// Each of these is load-bearing: the operator must be able to tell from the banner
	// WHICH project was touched, WHICH role was skipped, and WHO it ran as.
	for _, want := range []string{
		"ffreis-dashboard/prod",
		"platform-admin",
		"ffreis-dashboard-prod-terraform-apply",
		"BYPASSED",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("banner is missing %q:\n%s", want, out.String())
		}
	}
}

func TestAmbientCredsReadsTheConfiguredProvider(t *testing.T) {
	t.Run("static provider", func(t *testing.T) {
		cfg := sdkaws.Config{
			Region:      "us-east-1",
			Credentials: credentials.NewStaticCredentialsProvider("AKIAEXAMPLE", "secret", "token"),
		}
		got, err := ambientCreds(context.Background(), cfg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := auth.RawCreds{
			AccessKeyID:     "AKIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "token",
			Region:          "us-east-1",
		}
		if got != want {
			t.Fatalf("ambientCreds = %+v, want %+v", got, want)
		}
	})

	t.Run("no provider configured is an error, never empty credentials", func(t *testing.T) {
		// Returning zero-value creds here would hand terraform an unauthenticated
		// environment, which fails much later and much less legibly.
		if _, err := ambientCreds(context.Background(), sdkaws.Config{}); err == nil {
			t.Fatal("expected an error when no credential provider is configured")
		}
	})

	t.Run("a failing provider is surfaced", func(t *testing.T) {
		cfg := sdkaws.Config{Credentials: failingProvider{}}
		_, err := ambientCreds(context.Background(), cfg)
		if err == nil || !strings.Contains(err.Error(), "--as-platform") {
			t.Fatalf("expected the provider failure attributed to --as-platform, got %v", err)
		}
	})
}

type failingProvider struct{}

func (failingProvider) Retrieve(context.Context) (sdkaws.Credentials, error) {
	return sdkaws.Credentials{}, errors.New("profile not found")
}

func TestAmbientPrefersTheInjectedSeam(t *testing.T) {
	want := auth.RawCreds{AccessKeyID: "FROM-SEAM"}
	g := &globals{ambientFn: func(context.Context, sdkaws.Config) (auth.RawCreds, error) {
		return want, nil
	}}
	got, err := g.ambient()(context.Background(), sdkaws.Config{})
	if err != nil || got != want {
		t.Fatalf("ambient() = (%+v, %v), want (%+v, nil)", got, err, want)
	}

	if (&globals{}).ambient() == nil {
		t.Fatal("ambient() returned nil with no seam set")
	}
}

func TestPrepareUnderAsPlatformSkipsTheProjectRole(t *testing.T) {
	assumed := false
	base := func() *globals {
		return &globals{
			env:        "prod",
			asPlatform: true,
			loadConfig: func(context.Context, string, string) (sdkaws.Config, error) {
				return sdkaws.Config{Region: "us-east-1"}, nil
			},
			whoAmI: func(context.Context, sdkaws.Config) (string, error) {
				return "arn:aws:sts::331258178424:assumed-role/platform-admin/felipe", nil
			},
			assumeRole: func(context.Context, sdkaws.Config, string, string, string, string) (auth.RawCreds, error) {
				assumed = true
				return auth.RawCreds{}, errors.New("the project role must not be assumed under --as-platform")
			},
			ambientFn: func(context.Context, sdkaws.Config) (auth.RawCreds, error) {
				return auth.RawCreds{AccessKeyID: "PLATFORM"}, nil
			},
		}
	}

	t.Run("ambient credentials replace the assume, and no account id is demanded", func(t *testing.T) {
		chdirToProject(t, descriptor)
		// accountID deliberately empty: the normal path requires it to build the role
		// ARN, and a rescue must not be blocked on a value it never uses.
		p, creds, err := prepare(t.Context(), base(), "apply")
		if err != nil {
			t.Fatalf("prepare under --as-platform: %v", err)
		}
		if assumed {
			t.Fatal("the project deployer role was assumed despite --as-platform")
		}
		if creds.AccessKeyID != "PLATFORM" {
			t.Fatalf("creds came from %q, want the ambient provider", creds.AccessKeyID)
		}
		if creds.Region != "us-east-1" {
			t.Fatalf("region = %q, want the environment's region filled in", creds.Region)
		}
		if p.Slug != "petlook" {
			t.Fatalf("project = %q, want petlook", p.Slug)
		}
	})

	t.Run("a refused override never reaches credentials", func(t *testing.T) {
		chdirToProject(t, descriptor)
		g := base()
		g.whoAmI = func(context.Context, sdkaws.Config) (string, error) {
			return "arn:aws:sts::331258178424:assumed-role/petlook-terraform-plan-prod/tfctl", nil
		}
		g.ambientFn = func(context.Context, sdkaws.Config) (auth.RawCreds, error) {
			t.Fatal("ambient credentials were resolved for a refused override")
			return auth.RawCreds{}, nil
		}
		if _, _, err := prepare(t.Context(), g, "apply"); err == nil {
			t.Fatal("expected the override to be refused for a deployer-role caller")
		}
	})

	t.Run("a failing ambient provider fails the command", func(t *testing.T) {
		chdirToProject(t, descriptor)
		g := base()
		g.ambientFn = func(context.Context, sdkaws.Config) (auth.RawCreds, error) {
			return auth.RawCreds{}, errors.New("no profile")
		}
		if _, _, err := prepare(t.Context(), g, "plan"); err == nil {
			t.Fatal("expected prepare to fail when ambient credentials cannot be resolved")
		}
	})
}
