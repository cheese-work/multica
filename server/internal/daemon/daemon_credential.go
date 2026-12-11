package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/cli"
)

const daemonCredentialsFileName = "daemon-tokens.json"

// DaemonCredential holds a daemon-scoped mdt_ credential minted for a
// (server_url, workspace_id, daemon_id) registration. Never an owner PAT.
type DaemonCredential struct {
	Token       string    `json:"token"`
	ExpiresAt   time.Time `json:"expires_at"`
	WorkspaceID string    `json:"workspace_id"`
	DaemonID    string    `json:"daemon_id"`
	ServerURL   string    `json:"server_url"`
}

var daemonCredentialsMu sync.Mutex

func daemonCredentialsPathForProfile(profile string) (string, error) {
	dir, err := cli.ProfileDir(profile)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, daemonCredentialsFileName), nil
}

func normalizeCredentialServerURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	norm, err := NormalizeServerBaseURL(trimmed)
	if err == nil {
		return strings.TrimRight(norm, "/")
	}
	return strings.TrimRight(trimmed, "/")
}

// SaveDaemonCredential persists a daemon mdt_ credential in the profile's
// private 0600 store, keyed by (server_url, workspace_id, daemon_id).
func SaveDaemonCredential(profile string, cred DaemonCredential) error {
	if !strings.HasPrefix(cred.Token, "mdt_") {
		return errors.New("daemon credential must be an mdt_ token")
	}
	cred.WorkspaceID = strings.TrimSpace(cred.WorkspaceID)
	cred.DaemonID = strings.TrimSpace(cred.DaemonID)
	cred.ServerURL = normalizeCredentialServerURL(cred.ServerURL)
	if cred.WorkspaceID == "" || cred.DaemonID == "" || cred.ServerURL == "" {
		return errors.New("daemon credential requires server_url, workspace_id and daemon_id")
	}

	path, err := daemonCredentialsPathForProfile(profile)
	if err != nil {
		return err
	}

	daemonCredentialsMu.Lock()
	defer daemonCredentialsMu.Unlock()

	creds, err := loadDaemonCredentialsLocked(path)
	if err != nil {
		return err
	}

	now := time.Now()
	filtered := make([]DaemonCredential, 0, len(creds)+1)
	for _, existing := range creds {
		if existing.ServerURL == cred.ServerURL && existing.WorkspaceID == cred.WorkspaceID && existing.DaemonID == cred.DaemonID {
			continue
		}
		if !existing.ExpiresAt.IsZero() && !existing.ExpiresAt.After(now) {
			continue
		}
		filtered = append(filtered, existing)
	}
	filtered = append(filtered, cred)
	return writeDaemonCredentialsLocked(path, filtered)
}

// ResolveDaemonCredential loads the matching non-expired mdt_ credential for
// the host daemon. It never falls back to a user PAT or JWT.
func ResolveDaemonCredential(profile, serverURL, workspaceID, daemonID string) (DaemonCredential, error) {
	path, err := daemonCredentialsPathForProfile(profile)
	if err != nil {
		return DaemonCredential{}, err
	}
	daemonCredentialsMu.Lock()
	creds, err := loadDaemonCredentialsLocked(path)
	daemonCredentialsMu.Unlock()
	if err != nil {
		return DaemonCredential{}, err
	}

	normServer := normalizeCredentialServerURL(serverURL)
	ws := strings.TrimSpace(workspaceID)
	did := strings.TrimSpace(daemonID)
	now := time.Now()

	var matches []DaemonCredential
	for _, c := range creds {
		if !strings.HasPrefix(c.Token, "mdt_") {
			continue
		}
		if !c.ExpiresAt.IsZero() && !c.ExpiresAt.After(now) {
			continue
		}
		if normServer != "" && normalizeCredentialServerURL(c.ServerURL) != normServer {
			continue
		}
		if did != "" && c.DaemonID != did {
			continue
		}
		if ws != "" && c.WorkspaceID != ws {
			continue
		}
		matches = append(matches, c)
	}
	if len(matches) == 0 {
		return DaemonCredential{}, errors.New("no active daemon credential (mdt_) found; start or restart the daemon first so it registers and persists its host credential")
	}
	if len(matches) > 1 {
		return DaemonCredential{}, fmt.Errorf("multiple daemon credentials match (%d workspaces); pass --workspace-id", len(matches))
	}
	return matches[0], nil
}

// DaemonCredentialExpiringSoon reports true when a persisted credential for
// (serverURL, workspaceID, daemonID) exists and expires within `within`.
func DaemonCredentialExpiringSoon(profile, serverURL, workspaceID, daemonID string, within time.Duration) bool {
	normServer := normalizeCredentialServerURL(serverURL)
	ws := strings.TrimSpace(workspaceID)
	did := strings.TrimSpace(daemonID)
	if normServer == "" || ws == "" || did == "" {
		return false
	}
	path, err := daemonCredentialsPathForProfile(profile)
	if err != nil {
		return false
	}
	daemonCredentialsMu.Lock()
	creds, err := loadDaemonCredentialsLocked(path)
	daemonCredentialsMu.Unlock()
	if err != nil {
		return false
	}
	cutoff := time.Now().Add(within)
	for _, c := range creds {
		if normalizeCredentialServerURL(c.ServerURL) == normServer && c.WorkspaceID == ws && c.DaemonID == did {
			return c.ExpiresAt.IsZero() || !c.ExpiresAt.After(cutoff)
		}
	}
	return false
}

// ReadDaemonID reads the host's persisted daemon.id without minting a new one.
func ReadDaemonID() (string, error) {
	dir, err := cli.ProfileDir("")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, daemonIDFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read daemon id %s: %w", path, err)
	}
	id := strings.TrimSpace(string(data))
	if _, err := uuid.Parse(id); err != nil {
		return "", fmt.Errorf("invalid daemon id in %s: %w", path, err)
	}
	return id, nil
}

func loadDaemonCredentialsLocked(path string) ([]DaemonCredential, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read daemon credentials: %w", err)
	}
	var creds []DaemonCredential
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, fmt.Errorf("parse daemon credentials: %w", err)
	}
	return creds, nil
}

func writeDaemonCredentialsLocked(path string, creds []DaemonCredential) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create daemon credential dir: %w", err)
	}
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return fmt.Errorf("encode daemon credentials: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".daemon-tokens-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp daemon credential file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp daemon credential file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp daemon credential file: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod temp daemon credential file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename daemon credential file: %w", err)
	}
	return nil
}
