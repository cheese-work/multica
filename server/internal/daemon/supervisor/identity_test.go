package supervisor

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyBinaryFileEnforcesDigestAndPermissions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	binPath := filepath.Join(dir, "worker-bin")
	payload := []byte("#!/bin/sh\nexit 0\n")
	if err := os.WriteFile(binPath, payload, 0o700); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	wantDigest := hex.EncodeToString(sum[:])

	id, err := VerifyBinaryFile(binPath, wantDigest)
	if err != nil {
		t.Fatalf("VerifyBinaryFile valid binary: %v", err)
	}
	if id.Digest != wantDigest {
		t.Fatalf("digest = %q, want %q", id.Digest, wantDigest)
	}

	if _, err := VerifyBinaryFile(binPath, strings.Repeat("0", 64)); !errors.Is(err, ErrBuildDigestMismatch) {
		t.Fatalf("digest mismatch: expected ErrBuildDigestMismatch, got %v", err)
	}

	if err := os.Chmod(binPath, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBinaryFile(binPath, wantDigest); !errors.Is(err, ErrInsecureBinary) {
		t.Fatalf("world-writable binary: expected ErrInsecureBinary, got %v", err)
	}

	linkPath := filepath.Join(dir, "worker-link")
	if err := os.Symlink(binPath, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBinaryFile(linkPath, wantDigest); !errors.Is(err, ErrInsecureBinary) {
		t.Fatalf("symlink binary: expected ErrInsecureBinary, got %v", err)
	}
}

func TestGenerationReceiptRoundTripAndNoTokens(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	receipt := GenerationReceipt{
		GenerationID: "gen-abc123",
		Role:         RoleActive,
		Epoch:        3,
		Supervisor:   ProcessIdentity{PID: 101, StartToken: "1001", PGID: 101},
		Worker:       ProcessIdentity{PID: 202, StartToken: "2002", PGID: 202},
		BinaryDigest: strings.Repeat("a", 64),
		CreatedAt:    "2026-12-09T01:00:00Z",
	}

	if err := WriteGenerationReceipt(dir, receipt); err != nil {
		t.Fatalf("WriteGenerationReceipt: %v", err)
	}

	receipts, err := ListGenerationReceipts(dir)
	if err != nil {
		t.Fatalf("ListGenerationReceipts: %v", err)
	}
	if len(receipts) != 1 || receipts[0] != receipt {
		t.Fatalf("loaded receipts = %+v, want [%+v]", receipts, receipt)
	}

	raw, err := os.ReadFile(filepath.Join(dir, receipt.GenerationID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"token", "auth_token", "pat", "secret"} {
		if _, ok := fields[forbidden]; ok {
			t.Fatalf("receipt unexpectedly contains %q field", forbidden)
		}
	}
}
