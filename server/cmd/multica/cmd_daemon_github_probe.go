package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

const defaultProbeDaemonSandboxJSON = `{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":[]}`

var daemonGitHubTokenProbeCmd = &cobra.Command{
	Use:   "github-token-probe",
	Short: "Probe daemon-authenticated GitHub token mint and refusal controls",
	Long: "Probes POST /api/daemon/tasks/{id}/github/token using the host daemon's own\n" +
		"mdt_ credential (DaemonAuthPathDaemonToken, never an owner PAT).\n\n" +
		"On HTTP 200, the minted probe token is immediately revoked via\n" +
		"DELETE /installation/token and never printed, logged, or persisted.\n" +
		"Only non-secret fields (outcome, bot_login, expires_at, task_id, repo_id) are printed.\n" +
		"On HTTP 4xx/non-200 refusal, the HTTP status and server refusal message are printed\n" +
		"and the command exits non-zero.",
	Args: exactArgs(0),
	RunE: runDaemonGitHubTokenProbe,
}

func init() {
	daemonCmd.AddCommand(daemonGitHubTokenProbeCmd)

	f := daemonGitHubTokenProbeCmd.Flags()
	f.String("task-id", "", "Task UUID to probe (required)")
	f.Int64("repo-id", 0, "GitHub repository numeric ID to request (required)")
	f.String("launch-path", "", "Canonical repository checkout path under task work_dir (required)")
	f.StringSlice("permissions", []string{"contents=read", "metadata=read"}, "GitHub permissions as key=level pairs")
	f.String("daemon-sandbox", "", "Explicit daemon_sandbox JSON attestation payload (defaults to sandboxed ready state)")
	f.Bool("omit-daemon-sandbox", false, "Omit daemon_sandbox from the request body (tests missing attestation)")
	f.String("daemon-id", "", "Daemon ID override (defaults to host daemon.id)")
	f.String("github-api-base", "", "GitHub API base URL for immediate probe token revocation (default https://api.github.com)")
	f.String("output", "text", "Output format: text or json")
}

func runDaemonGitHubTokenProbe(cmd *cobra.Command, _ []string) error {
	if err := requireHumanLocalDaemonCommand(cmd, "daemon github-token-probe"); err != nil {
		return err
	}

	taskID := strings.TrimSpace(flagString(cmd, "task-id"))
	if taskID == "" {
		return errors.New("--task-id is required")
	}
	if !cmd.Flags().Changed("repo-id") {
		return errors.New("--repo-id is required")
	}
	repoID, _ := cmd.Flags().GetInt64("repo-id")
	launchPath := strings.TrimSpace(flagString(cmd, "launch-path"))
	if launchPath == "" {
		return errors.New("--launch-path is required")
	}
	outputFmt := strings.ToLower(strings.TrimSpace(flagString(cmd, "output")))
	if outputFmt == "" {
		outputFmt = "text"
	}
	if outputFmt != "text" && outputFmt != "json" {
		return fmt.Errorf("invalid --output %q: want text or json", outputFmt)
	}

	permPairs, _ := cmd.Flags().GetStringSlice("permissions")
	perms, err := parseProbePermissions(permPairs)
	if err != nil {
		return err
	}

	omitSandbox, _ := cmd.Flags().GetBool("omit-daemon-sandbox")
	rawSandboxFlag := strings.TrimSpace(flagString(cmd, "daemon-sandbox"))
	var sandboxPayload json.RawMessage
	if !omitSandbox {
		raw := defaultProbeDaemonSandboxJSON
		if rawSandboxFlag != "" {
			raw = rawSandboxFlag
		}
		if !json.Valid([]byte(raw)) {
			return errors.New("invalid --daemon-sandbox JSON")
		}
		sandboxPayload = json.RawMessage(raw)
	}

	serverURL := tryResolveHumanServerURL(cmd)
	if serverURL == "" {
		return errors.New("no server configured: pass --server-url, set MULTICA_SERVER_URL, or run 'multica setup'")
	}
	profile := resolveProfile(cmd)
	workspaceID := resolveWorkspaceID(cmd)
	daemonID := strings.TrimSpace(flagString(cmd, "daemon-id"))
	if daemonID == "" {
		daemonID, err = daemon.ReadDaemonID()
		if err != nil {
			return fmt.Errorf("resolve host daemon_id (pass --daemon-id or start the daemon once): %w", err)
		}
	}

	cred, err := daemon.ResolveDaemonCredential(profile, serverURL, workspaceID, daemonID)
	if err != nil {
		return err
	}

	reqBody := struct {
		TaskID        string            `json:"task_id"`
		LaunchPath    string            `json:"launch_path"`
		RepositoryID  int64             `json:"repo_id"`
		Permissions   map[string]string `json:"permissions"`
		DaemonSandbox json.RawMessage   `json:"daemon_sandbox,omitempty"`
	}{
		TaskID:        taskID,
		LaunchPath:    launchPath,
		RepositoryID:  repoID,
		Permissions:   perms,
		DaemonSandbox: sandboxPayload,
	}
	payloadBytes, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("encode probe request: %w", err)
	}

	baseCtx := cmd.Context()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	endpoint := strings.TrimRight(serverURL, "/") + "/api/daemon/tasks/" + url.PathEscape(taskID) + "/github/token"
	ctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payloadBytes))
	if err != nil {
		return fmt.Errorf("build probe request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+cred.Token)

	httpClient := &http.Client{Timeout: 30 * time.Second}
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("probe request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return fmt.Errorf("read probe response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		refusalMsg := extractProbeErrorMessage(respBytes)
		if outputFmt == "json" {
			_ = cli.PrintJSON(cmd.OutOrStdout(), map[string]any{
				"outcome": "refused",
				"status":  resp.StatusCode,
				"message": refusalMsg,
				"task_id": taskID,
				"repo_id": repoID,
			})
		}
		return fmt.Errorf("daemon GitHub token probe refused (HTTP %d): %s", resp.StatusCode, refusalMsg)
	}

	var minted struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
		BotLogin  string    `json:"bot_login"`
	}
	if err := json.Unmarshal(respBytes, &minted); err != nil || strings.TrimSpace(minted.Token) == "" {
		return errors.New("probe returned HTTP 200 with malformed or empty token response")
	}

	githubAPIBase := resolveProbeGitHubAPIBase(cmd)
	revokeCtx, revokeCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer revokeCancel()
	revokeErr := broker.RevokeInstallationToken(revokeCtx, httpClient, githubAPIBase, minted.Token)
	minted.Token = ""

	expiresStr := ""
	if !minted.ExpiresAt.IsZero() {
		expiresStr = minted.ExpiresAt.UTC().Format(time.RFC3339)
	}

	if revokeErr != nil {
		if outputFmt == "json" {
			_ = cli.PrintJSON(cmd.OutOrStdout(), map[string]any{
				"outcome":    "minted",
				"revoked":    false,
				"bot_login":  minted.BotLogin,
				"expires_at": expiresStr,
				"task_id":    taskID,
				"repo_id":    repoID,
			})
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "outcome=minted revoked=false bot_login=%s expires_at=%s task_id=%s repo_id=%d\n",
				minted.BotLogin, expiresStr, taskID, repoID)
		}
		return fmt.Errorf("probe minted token but immediate revocation failed: %w", revokeErr)
	}

	if outputFmt == "json" {
		return cli.PrintJSON(cmd.OutOrStdout(), map[string]any{
			"outcome":    "minted",
			"revoked":    true,
			"bot_login":  minted.BotLogin,
			"expires_at": expiresStr,
			"task_id":    taskID,
			"repo_id":    repoID,
		})
	}
	fmt.Fprintf(cmd.OutOrStdout(), "outcome=minted revoked=true bot_login=%s expires_at=%s task_id=%s repo_id=%d\n",
		minted.BotLogin, expiresStr, taskID, repoID)
	return nil
}

func parseProbePermissions(pairs []string) (map[string]string, error) {
	perms := make(map[string]string, len(pairs))
	for _, entry := range pairs {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		k, v, ok := strings.Cut(entry, "=")
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("invalid --permissions entry %q: expected key=level", entry)
		}
		perms[k] = v
	}
	if len(perms) == 0 {
		return nil, errors.New("--permissions must specify at least one key=level pair")
	}
	keys := make([]string, 0, len(perms))
	for k := range perms {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return perms, nil
}

func extractProbeErrorMessage(body []byte) string {
	var parsed struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		if msg := strings.TrimSpace(parsed.Error); msg != "" {
			return msg
		}
		if msg := strings.TrimSpace(parsed.Message); msg != "" {
			return msg
		}
	}
	raw := strings.TrimSpace(string(body))
	if raw == "" {
		return "empty response body"
	}
	return raw
}

func resolveProbeGitHubAPIBase(cmd *cobra.Command) string {
	if explicit := strings.TrimSpace(flagString(cmd, "github-api-base")); explicit != "" {
		return strings.TrimRight(explicit, "/")
	}
	if brokerPath := strings.TrimSpace(os.Getenv("MULTICA_BROKER_CONFIG")); brokerPath != "" {
		if cfg, err := daemon.LoadBrokerConfig(brokerPath); err == nil && cfg != nil && strings.TrimSpace(cfg.APIBase) != "" {
			return strings.TrimRight(cfg.APIBase, "/")
		}
	}
	return "https://api.github.com"
}
