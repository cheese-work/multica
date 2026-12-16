package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/spf13/cobra"
)

const jevAnswerRefusedExitCode = 3

var decisionJevAnswerCmd = &cobra.Command{
	Use:   "jev-answer",
	Short: "Settle a reversible decision card as the registered decider agent in live mode",
	Args:  cobra.NoArgs,
	RunE:  runDecisionJevAnswer,
}

func init() {
	decisionJevAnswerCmd.Flags().String("request", "", "Decision request UUID")
	decisionJevAnswerCmd.Flags().String("option", "", "Option label chosen from the card")
	decisionJevAnswerCmd.Flags().Float64("confidence", 0, "Confidence in (0, 1]")
	decisionJevAnswerCmd.Flags().String("output", "json", "Output format: table or json")
	_ = decisionJevAnswerCmd.MarkFlagRequired("request")
	_ = decisionJevAnswerCmd.MarkFlagRequired("option")
	_ = decisionJevAnswerCmd.MarkFlagRequired("confidence")
	decisionCmd.AddCommand(decisionJevAnswerCmd)
}

type jevExitCodeError struct {
	code int
	err  error
}

func (e jevExitCodeError) Error() string { return e.err.Error() }
func (e jevExitCodeError) Unwrap() error { return e.err }
func (e jevExitCodeError) ExitCode() int { return e.code }

func runDecisionJevAnswer(command *cobra.Command, _ []string) error {
	requestID, _ := command.Flags().GetString("request")
	requestID = strings.TrimSpace(requestID)
	option, _ := command.Flags().GetString("option")
	confidence, _ := command.Flags().GetFloat64("confidence")

	if requestID == "" {
		return jevExitCodeError{code: jevAnswerRefusedExitCode, err: fmt.Errorf("--request must not be empty")}
	}
	if strings.TrimSpace(option) == "" {
		return jevExitCodeError{code: jevAnswerRefusedExitCode, err: fmt.Errorf("--option must not be empty")}
	}
	if !(confidence > 0 && confidence <= 1) {
		return jevExitCodeError{code: jevAnswerRefusedExitCode, err: fmt.Errorf("--confidence must be in (0, 1]")}
	}

	client, err := newAPIClient(command)
	if err != nil {
		return jevTransientError(err)
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var result map[string]any
	body := map[string]any{"option": option, "confidence": confidence}
	if err := client.PostJSON(ctx, "/api/decisions/"+url.PathEscape(requestID)+"/jev-answer", body, &result); err != nil {
		if cli.ServerErrorCode(err) == "jev_answer_refused" {
			return jevExitCodeError{code: jevAnswerRefusedExitCode, err: err}
		}
		return jevTransientError(err)
	}

	format, _ := command.Flags().GetString("output")
	if format == "table" {
		return printDecisions(command, []map[string]any{result}, false)
	}
	return cli.PrintJSON(os.Stdout, result)
}

// jevTransientError keeps exit code != 3 for non-permanent failures so the caller retries.
func jevTransientError(err error) error {
	if cli.ExitCodeFor(err) == jevAnswerRefusedExitCode {
		return jevExitCodeError{code: cli.ExitGeneric, err: err}
	}
	return err
}
