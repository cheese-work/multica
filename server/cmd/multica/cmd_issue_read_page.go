package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
)

const issueReadRequestMaxBytes = 64 << 10

var issueActualTimelineCmd = &cobra.Command{
	Use:   "actual-timeline --request-file <path>",
	Short: "Read one page of the actual issue timeline",
	Long:  "Read exactly one page from POST /api/issues/timeline. The JSON response, including its opaque next_cursor, is returned unchanged; callers control pagination and their overall deadline.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runIssueReadPage(cmd, "/api/issues/timeline", map[string]bool{"scope": true, "filters": true, "window": true, "page": true})
	},
}

var issueTableCmd = &cobra.Command{Use: "table", Short: "Read issue table data"}
var issueTableGroupsCmd = &cobra.Command{
	Use:   "groups --request-file <path>",
	Short: "Read one page of grouped issue counts",
	Long:  "Read exactly one page from POST /api/issues/table/groups. The JSON response, including compound groups and its opaque next_cursor, is returned unchanged.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runIssueReadPage(cmd, "/api/issues/table/groups", map[string]bool{"query": true, "group": true, "page": true})
	},
}

func init() {
	for _, cmd := range []*cobra.Command{issueActualTimelineCmd, issueTableGroupsCmd} {
		cmd.Flags().String("request-file", "", "Strict JSON request file")
		cmd.Flags().String("output", "json", "Output format: json")
		_ = cmd.MarkFlagRequired("request-file")
	}
	issueCmd.AddCommand(issueActualTimelineCmd)
	issueTableCmd.AddCommand(issueTableGroupsCmd)
	issueCmd.AddCommand(issueTableCmd)
}

func readIssueRequestFile(path string, allowed map[string]bool) (json.RawMessage, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open request file: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, issueReadRequestMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read request file: %w", err)
	}
	if len(data) > issueReadRequestMaxBytes {
		return nil, fmt.Errorf("request file exceeds %d bytes", issueReadRequestMaxBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var fields map[string]json.RawMessage
	if err := dec.Decode(&fields); err != nil {
		return nil, fmt.Errorf("decode request JSON: %w", err)
	}
	if fields == nil {
		return nil, errors.New("request JSON must be an object")
	}
	for name := range fields {
		if !allowed[name] {
			return nil, fmt.Errorf("unknown request field %q", name)
		}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, errors.New("request file must contain one JSON value")
		}
		return nil, fmt.Errorf("decode request JSON: %w", err)
	}
	return json.RawMessage(data), nil
}

func runIssueReadPage(cmd *cobra.Command, endpoint string, allowed map[string]bool) error {
	path, err := cmd.Flags().GetString("request-file")
	if err != nil {
		return err
	}
	request, err := readIssueRequestFile(path, allowed)
	if err != nil {
		return err
	}
	output, err := cmd.Flags().GetString("output")
	if err != nil {
		return err
	}
	if output != "json" {
		return errors.New("--output must be json")
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	var response json.RawMessage
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := client.PostJSON(ctx, endpoint, request, &response); err != nil {
		return err
	}
	if len(response) == 0 || !json.Valid(response) {
		return errors.New("server returned an invalid JSON page")
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), string(response))
	return err
}
