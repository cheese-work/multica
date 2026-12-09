package supervisor

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	RoleCandidate = "candidate"
	RoleActive    = "active"
	RoleDrainer   = "drainer"
)

var (
	ErrBuildDigestMismatch = errors.New("binary sha256 digest mismatch")
	ErrInsecureBinary      = errors.New("worker binary path or permissions failed security check")
	ErrInvalidReceipt      = errors.New("invalid generation receipt")
)

var hexDigestRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

type ProcessIdentity struct {
	PID        int    `json:"pid"`
	StartToken string `json:"start_token"`
	PGID       int    `json:"pgid"`
}

func (p ProcessIdentity) Matches(other ProcessIdentity) bool {
	return p.PID > 0 && p.PID == other.PID && p.StartToken != "" && p.StartToken == other.StartToken
}

type BuildIdentity struct {
	ExecPath string `json:"exec_path"`
	Digest   string `json:"digest"`
}

type GenerationReceipt struct {
	GenerationID string          `json:"generation_id"`
	Role         string          `json:"role"`
	Epoch        uint64          `json:"epoch"`
	Supervisor   ProcessIdentity `json:"supervisor"`
	Worker       ProcessIdentity `json:"worker"`
	BinaryDigest string          `json:"binary_digest"`
	CreatedAt    string          `json:"created_at"`
}

func NewGenerationID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "gen-" + hex.EncodeToString(raw[:]), nil
}

// VerifyBinaryFile checks that path is an absolute, non-symlink regular file
// owned by the current UID (on Unix) without group/world write bits, and matches
// expectedDigest when provided.
func VerifyBinaryFile(path, expectedDigest string) (BuildIdentity, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return BuildIdentity{}, fmt.Errorf("%w: path %q must be absolute and clean", ErrInsecureBinary, path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return BuildIdentity{}, fmt.Errorf("%w: stat %s: %w", ErrInsecureBinary, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return BuildIdentity{}, fmt.Errorf("%w: %s must be a non-symlink regular file", ErrInsecureBinary, path)
	}
	if err := verifyBinaryOwner(info); err != nil {
		return BuildIdentity{}, err
	}
	if info.Mode().Perm()&0o002 != 0 {
		return BuildIdentity{}, fmt.Errorf("%w: %s is world-writable (%o)", ErrInsecureBinary, path, info.Mode().Perm())
	}

	f, err := os.Open(path)
	if err != nil {
		return BuildIdentity{}, fmt.Errorf("open binary %s: %w", path, err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return BuildIdentity{}, fmt.Errorf("hash binary %s: %w", path, err)
	}
	actual := hex.EncodeToString(h.Sum(nil))

	if expectedDigest != "" {
		want := strings.ToLower(strings.TrimSpace(expectedDigest))
		if !hexDigestRe.MatchString(want) {
			return BuildIdentity{}, fmt.Errorf("%w: malformed expected digest %q", ErrBuildDigestMismatch, expectedDigest)
		}
		if subtle.ConstantTimeCompare([]byte(actual), []byte(want)) != 1 {
			return BuildIdentity{}, fmt.Errorf("%w: got %s, want %s", ErrBuildDigestMismatch, actual, want)
		}
	}

	return BuildIdentity{
		ExecPath: path,
		Digest:   actual,
	}, nil
}

func WriteGenerationReceipt(dir string, rec GenerationReceipt) error {
	if rec.GenerationID == "" || strings.ContainsAny(rec.GenerationID, "/\\") || rec.GenerationID == "." || rec.GenerationID == ".." {
		return fmt.Errorf("%w: invalid generation_id %q", ErrInvalidReceipt, rec.GenerationID)
	}
	if !hexDigestRe.MatchString(rec.BinaryDigest) {
		return fmt.Errorf("%w: invalid binary_digest", ErrInvalidReceipt)
	}
	if rec.Supervisor.PID <= 0 || rec.Worker.PID <= 0 {
		return fmt.Errorf("%w: invalid supervisor/worker PID", ErrInvalidReceipt)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create receipt directory: %w", err)
	}
	if info, err := os.Lstat(dir); err != nil {
		return err
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: receipt dir %s must be a non-symlink directory", ErrInvalidReceipt, dir)
	}

	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".receipt-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)

	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, rec.GenerationID+".json"))
}

func ReadGenerationReceipt(path string) (GenerationReceipt, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return GenerationReceipt{}, err
	}
	var rec GenerationReceipt
	if err := json.Unmarshal(data, &rec); err != nil {
		return GenerationReceipt{}, fmt.Errorf("%w: %w", ErrInvalidReceipt, err)
	}
	return rec, nil
}

func ListGenerationReceipts(dir string) ([]GenerationReceipt, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []GenerationReceipt
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		rec, err := ReadGenerationReceipt(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Epoch != out[j].Epoch {
			return out[i].Epoch < out[j].Epoch
		}
		return out[i].GenerationID < out[j].GenerationID
	})
	return out, nil
}
