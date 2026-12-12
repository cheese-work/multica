package main

import (
	"context"
	"errors"
	"os"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/multica-ai/multica/server/internal/guard"
)

// errWakeupRefused ends a wakeup create or update that the guard refused.
var errWakeupRefused = errors.New("refused by the guard")

// guardRunner runs the guard's own read calls (for example `multica decision
// list`) as real processes, and never runs the guarded call itself: the caller
// does that after the guard passes it.
type guardRunner struct{ guard.ExecRunner }

func (guardRunner) Stream(context.Context, string, ...string) (int, error) { return 0, nil }

// guardWakeupCall checks `multica issue wakeup create|update` against the
// workspace policy before the command writes anything. The daemon's guard
// shims front git, gh and sleep only, and agents call the CLI by path
// (MULTICA_CLI_PATH), so the wakeup command has to ask the guard itself.
// A policy with no wakeup-route targets is not consulted (CHE-12139).
func guardWakeupCall(cmd *cobra.Command, args []string, action string) error {
	if action != "create" && action != "update" {
		return nil
	}
	pol, warn := guard.PolicyFromEnv(os.Getenv)
	if warn != "" || !pol.RoutesWakeups() {
		return nil
	}
	call := append([]string{"issue", "wakeup", action}, args...)
	cmd.Flags().Visit(func(f *pflag.Flag) { call = append(call, "--"+f.Name+"="+f.Value.String()) })
	logw, closeLog := openGuardLog(cmd)
	defer closeLog()
	e := &guard.Engine{
		Policy: pol,
		Agent:  os.Getenv("MULTICA_AGENT_ID"),
		Log:    logw,
		Out:    cmd.OutOrStdout(),
		Err:    cmd.ErrOrStderr(),
		Runner: guardRunner{guard.ExecRunner{Real: wakeupGuardRealTool, Stdin: cmd.InOrStdin(), Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr()}},
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	code, err := e.Exec(ctx, "multica", call)
	if err != nil {
		return nil // the guard could not run; fail open, as a plugin error does
	}
	if code != 0 {
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		guardExit(code)
		return errWakeupRefused
	}
	return nil
}

// wakeupGuardRealTool names this binary for the guard's `multica` reads.
func wakeupGuardRealTool(tool string) string {
	if p := guardRealTool(tool); p != "" {
		return p
	}
	if tool == "multica" {
		if exe, err := os.Executable(); err == nil {
			return exe
		}
	}
	return ""
}
