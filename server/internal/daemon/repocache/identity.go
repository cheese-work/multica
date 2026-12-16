package repocache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	identityConfigInclude = "# Multica identity defaults; explicit worktree settings below take precedence.\n[include]\n\tpath = multica-identity.config\n"

	// CoAuthorTrailerNone written into <gitDir>/multica-commit-trailer tells
	// prepare-commit-msg to omit Co-authored-by for this worktree (for example
	// in Managed Bot mode when the triggerer has not linked a Git identity or
	// on unattended autopilot runs).
	CoAuthorTrailerNone = "__NONE__"

	commitTrailerFileName    = "multica-commit-trailer"
	credentialHelperFileName = "multica-credential-helper.sh"
)

// GitIdentityConfig configures Managed Bot Git identity and dynamic remote
// credentials for a single worktree without mutating the shared bare cache.
type GitIdentityConfig struct {
	AuthorName          string
	AuthorEmail         string
	CommitterName       string
	CommitterEmail      string
	DisableSigning      bool
	SourceRepoURL       string
	RemoteHTTPSURL      string
	GitHubOwner         string
	GitHubRepo          string
	CredentialHelperURL string
	CoAuthorTrailer     string
}

// isolateWorktreeIdentityContext masks identity inherited from the shared cache
// without rewriting it: other, possibly running, worktrees must not change.
// The user's system/global config (including conditional includes evaluated in
// this checkout) supplies the defaults when gitID is nil (host mode, the
// default, or a local owner fallback). Explicit worktree config and Git's
// command/environment overrides retain their normal precedence. AgentName is
// deliberately not an author identity, and the co-author hook is independent.
// When gitID is non-nil (upstream Managed Bot mode), worktree-private identity,
// credential helper, and commit trailer files are written for both linked
// worktrees and isolated checkouts. The daemon never passes a non-nil gitID
// while a push broker is configured (CHE-12509 D3).
//
// Defaults live in an include before the user's worktree settings, so a later
// checkout can refresh them without overwriting intentional task-local values.
// Missing identities are masked with empty values: fail at commit time rather
// than silently attribute work to the shared cache's previous author.
func isolateWorktreeIdentityContext(ctx context.Context, barePath, checkoutPath string, gitID *GitIdentityConfig) error {
	linked := isGitWorktree(checkoutPath)
	if !linked && gitID == nil {
		// Isolated clones in host mode already have private config and do not
		// copy the cache's identity. Clear any prior App-identity include
		// (commit_author_app) and any Managed Bot artifacts left by an earlier
		// run, so commits and git push return to the clone's host/repository
		// identity.
		return clearCheckoutIdentityContext(ctx, checkoutPath)
	}
	if linked {
		out, err := runGitOutputContext(ctx, "-C", checkoutPath, "rev-parse", "--git-common-dir")
		if err != nil {
			return fmt.Errorf("resolve linked worktree common dir: %w", err)
		}
		commonDir := strings.TrimSpace(string(out))
		if !filepath.IsAbs(commonDir) {
			commonDir = filepath.Join(checkoutPath, commonDir)
		}
		if !sameResolvedPath(commonDir, barePath) {
			return fmt.Errorf("linked worktree common dir %s does not match cache %s", commonDir, barePath)
		}
		if err := enableWorktreeConfigContext(ctx, barePath); err != nil {
			return err
		}
	}
	gitDir, err := resolveAbsoluteGitDirContext(ctx, checkoutPath)
	if err != nil {
		return fmt.Errorf("resolve worktree config directory: %w", err)
	}

	var config strings.Builder
	if gitID != nil {
		writeManagedGitIdentityConfig(&config, gitDir, gitID)
		if err := writeManagedCommitTrailer(gitDir, gitID.CoAuthorTrailer); err != nil {
			return fmt.Errorf("write worktree commit trailer: %w", err)
		}
		if gitID.CredentialHelperURL != "" {
			if err := writeManagedCredentialHelper(gitDir, gitID.CredentialHelperURL); err != nil {
				return fmt.Errorf("write worktree credential helper: %w", err)
			}
		} else {
			_ = os.Remove(filepath.Join(gitDir, credentialHelperFileName))
		}
	} else {
		_ = os.Remove(filepath.Join(gitDir, commitTrailerFileName))
		_ = os.Remove(filepath.Join(gitDir, credentialHelperFileName))
		out, err := runGitOutputContext(ctx, "-C", checkoutPath, "config", "--null", "--show-scope", "--includes", "--get-regexp", `^(user|author|committer)\.(name|email)$`)
		var exitErr *exec.ExitError
		if err != nil && !(errors.As(err, &exitErr) && exitErr.ExitCode() == 1) {
			return fmt.Errorf("read user Git identity: %w", err)
		}
		values := make(map[string]string)
		fields := strings.Split(string(out), "\x00")
		for i := 0; i+1 < len(fields); i += 2 {
			if fields[i] != "global" && fields[i] != "system" {
				continue
			}
			key, value, _ := strings.Cut(fields[i+1], "\n")
			values[key] = value
		}
		for _, section := range []string{"user", "author", "committer"} {
			fmt.Fprintf(&config, "[%s]\n", section)
			for _, field := range []string{"name", "email"} {
				// Empty author/committer fields fall back to user.* in Git.
				fmt.Fprintf(&config, "\t%s = %s\n", field, quoteGitConfig(values[section+"."+field]))
			}
		}
	}

	if err := editGitConfigFile(filepath.Join(gitDir, "multica-identity.config"), func(_ []byte, _ string) ([]byte, error) {
		return []byte(config.String()), nil
	}); err != nil {
		return err
	}
	targetConfig := filepath.Join(gitDir, "config.worktree")
	if !linked {
		targetConfig = filepath.Join(gitDir, "config")
	}
	return editGitConfigFile(targetConfig, func(contents []byte, _ string) ([]byte, error) {
		if strings.Contains(string(contents), "path = multica-identity.config") {
			return contents, nil
		}
		if linked {
			return append([]byte(identityConfigInclude), contents...), nil
		}
		// For isolated checkouts, append the include at the end of .git/config
		// so managed identity overrides any repository-level defaults copied on clone.
		if len(contents) > 0 && contents[len(contents)-1] != '\n' {
			contents = append(contents, '\n')
		}
		return append(contents, []byte(identityConfigInclude)...), nil
	})
}

func resolveAbsoluteGitDirContext(ctx context.Context, checkoutPath string) (string, error) {
	out, err := runGitOutputContext(ctx, "-C", checkoutPath, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func writeManagedGitIdentityConfig(b *strings.Builder, gitDir string, gitID *GitIdentityConfig) {
	authorName := strings.TrimSpace(gitID.AuthorName)
	authorEmail := strings.TrimSpace(gitID.AuthorEmail)
	committerName := strings.TrimSpace(gitID.CommitterName)
	if committerName == "" {
		committerName = authorName
	}
	committerEmail := strings.TrimSpace(gitID.CommitterEmail)
	if committerEmail == "" {
		committerEmail = authorEmail
	}
	fmt.Fprintf(b, "[user]\n\tname = %s\n\temail = %s\n", quoteGitConfig(authorName), quoteGitConfig(authorEmail))
	fmt.Fprintf(b, "[author]\n\tname = %s\n\temail = %s\n", quoteGitConfig(authorName), quoteGitConfig(authorEmail))
	fmt.Fprintf(b, "[committer]\n\tname = %s\n\temail = %s\n", quoteGitConfig(committerName), quoteGitConfig(committerEmail))
	if gitID.DisableSigning {
		b.WriteString("[commit]\n\tgpgsign = false\n[tag]\n\tgpgsign = false\n")
	}
	if gitID.RemoteHTTPSURL != "" {
		// Keep remote.origin.url untouched so isolated-checkout identity checks
		// (which compare raw remote.origin.url against the bare cache) keep
		// matching; use pushurl + url.<https>.insteadOf so fetch and push both
		// route over HTTPS (including mixed-case or ssh:// SSH remotes).
		fmt.Fprintf(b, "[remote \"origin\"]\n\tpushurl = %s\n", quoteGitConfig(gitID.RemoteHTTPSURL))
		seen := make(map[string]struct{})
		var insteadOfs []string
		addInsteadOf := func(raw string) {
			u := strings.TrimSpace(raw)
			if u == "" || u == gitID.RemoteHTTPSURL || strings.HasPrefix(strings.ToLower(u), "https://") {
				return
			}
			if _, ok := seen[u]; ok {
				return
			}
			seen[u] = struct{}{}
			insteadOfs = append(insteadOfs, u)
		}
		addInsteadOf(gitID.SourceRepoURL)
		if gitID.GitHubOwner != "" && gitID.GitHubRepo != "" {
			addInsteadOf(fmt.Sprintf("git@github.com:%s/%s.git", gitID.GitHubOwner, gitID.GitHubRepo))
			addInsteadOf(fmt.Sprintf("git@github.com:%s/%s", gitID.GitHubOwner, gitID.GitHubRepo))
			addInsteadOf(fmt.Sprintf("ssh://git@github.com/%s/%s.git", gitID.GitHubOwner, gitID.GitHubRepo))
			addInsteadOf(fmt.Sprintf("ssh://git@github.com/%s/%s", gitID.GitHubOwner, gitID.GitHubRepo))
		}
		if len(insteadOfs) > 0 {
			fmt.Fprintf(b, "[url %s]\n", quoteGitConfig(gitID.RemoteHTTPSURL))
			for _, u := range insteadOfs {
				fmt.Fprintf(b, "\tinsteadOf = %s\n", quoteGitConfig(u))
			}
		}
	}
	if gitID.CredentialHelperURL != "" {
		helperPath := filepath.ToSlash(filepath.Join(gitDir, credentialHelperFileName))
		// Empty helper resets inherited global/system credential helpers so the
		// host machine's keychain or gh helper is never consulted for this repo.
		// Using a shell-quoted "!" command keeps helper paths containing spaces
		// intact when Git passes the operation ("get") to sh -c.
		b.WriteString("[credential \"https://github.com\"]\n")
		b.WriteString("\tuseHttpPath = true\n")
		b.WriteString("\thelper = \n")
		fmt.Fprintf(b, "\thelper = %s\n", quoteGitConfig("!"+shellSingleQuoted(helperPath)))
	}
}

func writeManagedCommitTrailer(gitDir, trailer string) error {
	content := strings.TrimSpace(trailer)
	if content == "" {
		content = CoAuthorTrailerNone
	}
	path := filepath.Join(gitDir, commitTrailerFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writeManagedCredentialHelper(gitDir, endpointURL string) error {
	script := fmt.Sprintf(`#!/bin/sh
# Multica managed Bot credential helper. Fetches a short-lived repository token
# from the local daemon using MULTICA_TOKEN; no repository token is stored on disk.
[ "$1" = "get" ] || exit 0
# A pooled session outlives its tasks, so the running task's MULTICA_TOKEN is in
# this JSON file instead of the environment. The file wins, as in the CLI, and an
# inactive, missing or unreadable file yields no credential.
if [ -n "$MULTICA_TASK_ENV_FILE" ]; then
  MULTICA_TOKEN=$(sed -n '/"active":true/s/.*"MULTICA_TOKEN":"\([^"]*\)".*/\1/p' "$MULTICA_TASK_ENV_FILE" 2>/dev/null)
fi
[ -n "$MULTICA_TOKEN" ] || exit 0
exec curl -fsS --max-time 10 -X POST \
  -H "Authorization: Bearer $MULTICA_TOKEN" \
  -H "Content-Type: text/plain" \
  --data-binary @- \
  %s
`, shellSingleQuoted(endpointURL))
	path := filepath.Join(gitDir, credentialHelperFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(script), 0o700); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func quoteGitConfig(value string) string {
	replacer := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n", "\t", "\\t", "\b", "\\b")
	return "\"" + replacer.Replace(value) + "\""
}

// ApplyCheckoutIdentityContext writes name and email for user, author and
// committer into checkoutPath's private identity include file so both agent
// and daemon commits use that identity without touching the shared cache.
func ApplyCheckoutIdentityContext(ctx context.Context, checkoutPath, name, email string) error {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(email) == "" {
		return errors.New("git identity requires name and email")
	}
	out, err := runGitOutputContext(ctx, "-C", checkoutPath, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return fmt.Errorf("resolve checkout git directory: %w", err)
	}
	gitDir := strings.TrimSpace(string(out))
	var config strings.Builder
	for _, section := range []string{"user", "author", "committer"} {
		fmt.Fprintf(&config, "[%s]\n\tname = %s\n\temail = %s\n", section, quoteGitConfig(name), quoteGitConfig(email))
	}
	if err := editGitConfigFile(filepath.Join(gitDir, "multica-identity.config"), func(_ []byte, _ string) ([]byte, error) {
		return []byte(config.String()), nil
	}); err != nil {
		return err
	}
	target := filepath.Join(gitDir, "config")
	if isGitWorktree(checkoutPath) {
		target = filepath.Join(gitDir, "config.worktree")
	}
	return editGitConfigFile(target, func(contents []byte, _ string) ([]byte, error) {
		if strings.Contains(string(contents), "path = multica-identity.config") {
			return contents, nil
		}
		return append([]byte(identityConfigInclude), contents...), nil
	})
}

// clearCheckoutIdentityContext removes every daemon-written identity artifact
// from an isolated checkout: the identity include (prepended by
// ApplyCheckoutIdentityContext or appended by Managed Bot mode), the include
// file, the Managed Bot commit trailer and credential helper.
func clearCheckoutIdentityContext(ctx context.Context, checkoutPath string) error {
	out, err := runGitOutputContext(ctx, "-C", checkoutPath, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return fmt.Errorf("resolve checkout git directory: %w", err)
	}
	gitDir := strings.TrimSpace(string(out))
	for _, name := range []string{"multica-identity.config", commitTrailerFileName, credentialHelperFileName} {
		if err := os.Remove(filepath.Join(gitDir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return editGitConfigFile(filepath.Join(gitDir, "config"), func(contents []byte, _ string) ([]byte, error) {
		if !bytes.Contains(contents, []byte(identityConfigInclude)) {
			return contents, nil
		}
		return bytes.ReplaceAll(contents, []byte(identityConfigInclude), nil), nil
	})
}

// Git requires core.bare/core.worktree to move to the main worktree's config
// when enabling worktreeConfig. Publish the extension and removal together so
// existing linked worktrees never see the bare cache's core.bare=true applied
// to themselves. No shared identity keys are removed or rewritten.
func enableWorktreeConfigContext(ctx context.Context, barePath string) error {
	configPath := filepath.Join(barePath, "config")
	// Once migrated, identity setup only needs private worktree files. Do not
	// compete with agent-side git config writers for the common config lock.
	if enabled, err := worktreeConfigEnabledContext(ctx, configPath); err != nil || enabled {
		return err
	}
	return editGitConfigFile(configPath, func(contents []byte, lockPath string) ([]byte, error) {
		// Another writer may have enabled it before we acquired the lock.
		if enabled, err := worktreeConfigEnabledContext(ctx, lockPath); err != nil || enabled {
			return contents, err
		}
		for _, key := range []string{"core.bare", "core.worktree"} {
			out, err := runGitOutputContext(ctx, "config", "--file", lockPath, "--get", key)
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
				continue
			}
			if err != nil {
				return nil, err
			}
			value := strings.TrimSuffix(string(out), "\n")
			if err := runGitContext(ctx, "config", "--file", filepath.Join(barePath, "config.worktree"), key, value); err != nil {
				return nil, err
			}
			if err := runGitContext(ctx, "config", "--file", lockPath, "--unset-all", key); err != nil {
				return nil, err
			}
		}
		if err := runGitContext(ctx, "config", "--file", lockPath, "extensions.worktreeConfig", "true"); err != nil {
			return nil, err
		}
		return os.ReadFile(lockPath)
	})
}

func worktreeConfigEnabledContext(ctx context.Context, path string) (bool, error) {
	out, err := runGitOutputContext(ctx, "config", "--file", path, "--bool", "--get", "extensions.worktreeConfig")
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return strings.TrimSpace(string(out)) == "true", err
}

// Follow Git's lockfile protocol and atomically publish a complete config.
// This also respects concurrent user `git config` writes outside our repo lock.
func editGitConfigFile(path string, edit func([]byte, string) ([]byte, error)) error {
	return editGitConfigFileWithRename(path, edit, os.Rename)
}

// The rename argument lets tests place another writer exactly at lock handoff.
func editGitConfigFileWithRename(path string, edit func([]byte, string) ([]byte, error), rename func(string, string) error) error {
	lockPath := path + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("lock Git config: %w", err)
	}
	owned := true
	defer func() {
		if owned {
			_ = os.Remove(lockPath)
		}
	}()
	contents, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		f.Close()
		return err
	}
	if info, err := os.Stat(path); err == nil {
		if err := f.Chmod(info.Mode().Perm()); err != nil {
			f.Close()
			return err
		}
	}
	_, writeErr := f.Write(contents)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	updated, err := edit(contents, lockPath)
	if err != nil {
		return err
	}
	if string(contents) == string(updated) {
		return nil
	}
	if err := os.WriteFile(lockPath, updated, 0o600); err != nil {
		return err
	}
	if err := rename(lockPath, path); err != nil {
		return err
	}
	// Rename consumes our lock. Its old path may already belong to another
	// writer, so deferred cleanup must only unlink on rollback, never publish.
	owned = false
	return nil
}
