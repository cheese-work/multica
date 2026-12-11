package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

var authTokenCmd = &cobra.Command{
	Use:   "token",
	Short: "Create, list and revoke personal access tokens",
	Long: `Manage the personal access tokens (PATs) of the signed-in account.

A token created here is written only to the file named by --out (mode 0600).
It is never printed to the terminal, so it does not land in scrollback, shell
history or CI logs. The commands act on the account of the active --profile
and are not available inside a daemon-managed task.`,
}

var authTokenCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a personal access token and write it to a file",
	Long: `Create a personal access token for the signed-in account.

The raw token is written to the file named by --out. The file is created with
mode 0600 and the command refuses to overwrite an existing file, so a token you
already stored is never replaced. Nothing secret is printed: the command shows
the token id, prefix, scopes and expiry.

--expires-in-days must be 1 or more: this command never creates a
non-expiring token. Repeat --scope to grant several scopes. With no --scope the
token carries the full rights of the account.`,
	Example: `  multica auth token create --name ci-read --scope issues:read --expires-in-days 90 --out ./ci-read.token`,
	Args:    cobra.NoArgs,
	RunE:    runAuthTokenCreate,
}

var authTokenListCmd = &cobra.Command{
	Use:   "list",
	Short: "List personal access tokens of the signed-in account",
	Args:  cobra.NoArgs,
	RunE:  runAuthTokenList,
}

var authTokenRevokeCmd = &cobra.Command{
	Use:   "revoke <id>",
	Short: "Revoke a personal access token",
	Long: `Revoke a personal access token by id (see 'multica auth token list').
Revocation takes effect immediately.`,
	Args: cobra.ExactArgs(1),
	RunE: runAuthTokenRevoke,
}

func init() {
	authCmd.AddCommand(authTokenCmd)
	authTokenCmd.AddCommand(authTokenCreateCmd)
	authTokenCmd.AddCommand(authTokenListCmd)
	authTokenCmd.AddCommand(authTokenRevokeCmd)

	authTokenCreateCmd.Flags().String("name", "", "Token name (required)")
	authTokenCreateCmd.Flags().StringArray("scope", nil, "Scope to grant, e.g. issues:read (repeatable; none = full account rights)")
	authTokenCreateCmd.Flags().Int("expires-in-days", 90, "Days until the token expires (1 or more; non-expiring tokens are not created here)")
	authTokenCreateCmd.Flags().String("out", "", "File to write the raw token to (required; created with mode 0600, must not exist)")
}

// patResponse mirrors handler.PersonalAccessTokenResponse.
type patResponse struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Prefix     string   `json:"token_prefix"`
	ExpiresAt  *string  `json:"expires_at"`
	LastUsedAt *string  `json:"last_used_at"`
	CreatedAt  string   `json:"created_at"`
	Scopes     []string `json:"scopes"`
}

type createPATResponse struct {
	patResponse
	Token string `json:"token"`
}

func formatScopes(scopes []string) string {
	if len(scopes) == 0 {
		return "(all)"
	}
	return strings.Join(scopes, ",")
}

func formatTimePtr(s *string, empty string) string {
	if s == nil || *s == "" {
		return empty
	}
	return *s
}

var writeAuthTokenFile = func(f *os.File, content string) error {
	_, err := f.WriteString(content)
	return err
}

func runAuthTokenCreate(cmd *cobra.Command, _ []string) error {
	if err := requireHumanLocalCommand("auth token create"); err != nil {
		return err
	}
	name, _ := cmd.Flags().GetString("name")
	scopes, _ := cmd.Flags().GetStringArray("scope")
	days, _ := cmd.Flags().GetInt("expires-in-days")
	outPath, _ := cmd.Flags().GetString("out")

	if strings.TrimSpace(name) == "" {
		return errors.New("--name is required")
	}
	if strings.TrimSpace(outPath) == "" {
		return errors.New("--out is required: the raw token is written to that file and never printed")
	}
	if days < 1 {
		return fmt.Errorf("--expires-in-days must be 1 or more (got %d): this command does not create non-expiring tokens", days)
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}

	// Claim the output file before minting: if it already exists we stop with
	// no token created, and an existing file is never opened for writing.
	f, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("--out file %s already exists: refusing to overwrite it; choose a new path", outPath)
		}
		return fmt.Errorf("cannot create --out file %s: %w", outPath, err)
	}
	keep := false
	defer func() {
		_ = f.Close()
		if !keep {
			_ = os.Remove(outPath)
		}
	}()

	ctx, cancel := cli.APIContext(cmd.Context())
	defer cancel()

	if scopes == nil {
		scopes = []string{}
	}
	var created createPATResponse
	if err := client.PostJSON(ctx, "/api/tokens", map[string]any{
		"name":            name,
		"scopes":          scopes,
		"expires_in_days": days,
	}, &created); err != nil {
		return err
	}

	if werr := writeAuthTokenFile(f, created.Token+"\n"); werr != nil {
		// The token exists on the server but could not be saved, so nobody can
		// ever use it. Revoke it rather than leave an orphan.
		revokeCtx, revokeCancel := cli.APIContext(cmd.Context())
		defer revokeCancel()
		rerr := client.DeleteJSON(revokeCtx, "/api/tokens/"+url.PathEscape(created.ID))
		if rerr != nil {
			msg := fmt.Sprintf("could not write the token to %s (%s) and could not revoke token %s (%s): revoke it with 'multica auth token revoke %s'", outPath, werr.Error(), created.ID, cli.FormatError(rerr, false), created.ID)
			return cli.WithUserMessage(msg, errors.Join(werr, rerr))
		}
		return fmt.Errorf("could not write the token to %s: %w (the new token was revoked)", outPath, werr)
	}
	if cerr := f.Close(); cerr != nil {
		revokeCtx, revokeCancel := cli.APIContext(cmd.Context())
		defer revokeCancel()
		_ = client.DeleteJSON(revokeCtx, "/api/tokens/"+url.PathEscape(created.ID))
		return fmt.Errorf("could not write the token to %s: %w (the new token was revoked)", outPath, cerr)
	}
	keep = true

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Token created.\n")
	fmt.Fprintf(out, "  ID:      %s\n", created.ID)
	fmt.Fprintf(out, "  Name:    %s\n", created.Name)
	fmt.Fprintf(out, "  Prefix:  %s\n", created.Prefix)
	fmt.Fprintf(out, "  Scopes:  %s\n", formatScopes(created.Scopes))
	fmt.Fprintf(out, "  Expires: %s\n", formatTimePtr(created.ExpiresAt, "never"))
	fmt.Fprintf(out, "  File:    %s (mode 0600; the only copy of the token)\n", outPath)
	return nil
}

func runAuthTokenList(cmd *cobra.Command, _ []string) error {
	if err := requireHumanLocalCommand("auth token list"); err != nil {
		return err
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(cmd.Context())
	defer cancel()

	var tokens []patResponse
	if err := client.GetJSON(ctx, "/api/tokens", &tokens); err != nil {
		return err
	}
	rows := make([][]string, 0, len(tokens))
	for _, t := range tokens {
		rows = append(rows, []string{
			t.ID, t.Name, t.Prefix, formatScopes(t.Scopes),
			formatTimePtr(t.ExpiresAt, "never"), formatTimePtr(t.LastUsedAt, "never"),
		})
	}
	cli.PrintTable(cmd.OutOrStdout(), []string{"ID", "NAME", "PREFIX", "SCOPES", "EXPIRES", "LAST USED"}, rows)
	return nil
}

func runAuthTokenRevoke(cmd *cobra.Command, args []string) error {
	if err := requireHumanLocalCommand("auth token revoke"); err != nil {
		return err
	}
	id := strings.TrimSpace(args[0])
	if id == "" {
		return errors.New("token id is required")
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(cmd.Context())
	defer cancel()
	if err := client.DeleteJSON(ctx, "/api/tokens/"+url.PathEscape(id)); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Token %s revoked.\n", id)
	return nil
}
