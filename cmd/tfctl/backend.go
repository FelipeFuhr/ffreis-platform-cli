package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/auth"
	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/project"
	"github.com/FelipeFuhr/ffreis-platform-cli/pkg/tfexec"
)

// backendStateKey reports the state key `.terraform/` is currently initialised against,
// or "" when the stack has no recorded backend.
//
// Terraform writes the resolved backend config into `.terraform/terraform.tfstate` at
// init time. That file is the only local record of WHICH backend the directory is wired
// to, which is what makes the staleness below detectable.
func backendStateKey(stackDir string) string {
	raw := readUnder(stackDir, filepath.Join(".terraform", "terraform.tfstate"))
	if raw == "" {
		return ""
	}
	var doc struct {
		Backend struct {
			Config map[string]any `json:"config"`
		} `json:"backend"`
	}
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return ""
	}
	key, _ := doc.Backend.Config["key"].(string)
	return key
}

// ensureInitForEnv is tfctl's EnsureInit. It exists because the shared
// tfexec.EnsureInit skips init whenever `.terraform/` merely EXISTS, without checking
// which backend that directory is wired to. A stack warmed against one environment — or
// in another session, or another worktree — therefore keeps the wrong state silently,
// and the operator has to know to run
//
//	terraform init -reconfigure -backend-config=../envs/<env>/backend.hcl
//
// by hand first. That hand-run step is the single most repeated instruction in the
// current per-project-role rollout, so tfctl removes it: compare the recorded key to the
// one this environment declares and reconfigure when they differ.
func ensureInitForEnv(p project.Project, env project.Env) func(context.Context, string, string, string, auth.RawCreds) error {
	return func(ctx context.Context, stackPath, root, envName string, creds auth.RawCreds) error {
		switch have := backendStateKey(stackPath); initAction(have, env.StateKey) {
		case initFresh:
			return tfexec.EnsureInit(ctx, stackPath, root, envName, creds)
		case initSkip:
			return nil // already wired to this environment
		default:
			fmt.Fprintf(os.Stderr,
				"tfctl: %s is initialised against %q but %s declares %q — reconfiguring\n",
				stackPath, have, envName, env.StateKey)
			args := append([]string{"init", "-reconfigure"},
				tfexec.BackendArgs(stackPath, root, envName)...)
			code, err := tfexec.RunTerraform(ctx, tfexec.RunOptions{
				StackPath: stackPath, Args: args, Creds: creds,
			})
			if err != nil {
				return err
			}
			if code != 0 {
				return fmt.Errorf("terraform init -reconfigure exited %d", code)
			}
			return nil
		}
	}
}

// targetArgs turns repeated --target values into terraform flags. The role rollout
// applies one IAM resource at a time, and hand-assembling six `-target=` flags against a
// path typed from memory is where the mistakes live.
func targetArgs(targets []string) []string {
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, "-target="+t)
		}
	}
	return out
}

// The three things tfctl can do about a stack's backend, as a pure decision so it can be
// tested without a terraform binary. The decision is the whole point of this file — the
// shared tfexec.EnsureInit skips init whenever `.terraform/` merely exists, regardless of
// which backend it points at, which is what forced a manual `init -reconfigure`.
type initDecision int

const (
	initFresh       initDecision = iota // nothing initialised yet
	initSkip                            // already wired to this environment
	initReconfigure                     // wired to a DIFFERENT environment
)

func initAction(recordedKey, wantKey string) initDecision {
	switch recordedKey {
	case "":
		return initFresh
	case wantKey:
		return initSkip
	default:
		return initReconfigure
	}
}
