package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

// fakeBrokerCI serves POST /ci-rerun on a unix socket with a canned answer.
func fakeBrokerCI(t *testing.T, status int, reply string) *broker.CIRerunRequest {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "b.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var got broker.CIRerunRequest
	mux := http.NewServeMux()
	mux.HandleFunc("POST /ci-rerun", func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
		fmt.Fprint(w, reply)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	t.Setenv("MULTICA_BROKER_SOCKET", sock)
	return &got
}

func resetCIRerunFlags() {
	gitCIRerunCmd.Flags().VisitAll(func(f *pflag.Flag) {
		_ = f.Value.Set(f.DefValue)
		f.Changed = false
	})
}

func TestGitCIRerunPrintsReceipt(t *testing.T) {
	got := fakeBrokerCI(t, 200, `{"pr":7,"url":"https://github.com/o/r/pull/7","head_sha":"abcdef1234567890","runs":[{"run_id":1001,"name":"ci","attempt":2}]}`)
	resetCIRerunFlags()
	if err := gitCIRerunCmd.ParseFlags([]string{"--pr", "7"}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	gitCIRerunCmd.SetOut(&out)
	gitCIRerunCmd.SetContext(context.Background())
	if err := runGitCIRerun(gitCIRerunCmd, nil); err != nil {
		t.Fatal(err)
	}
	if got.PR != 7 {
		t.Fatalf("broker saw %+v", got)
	}
	for _, want := range []string{"#7", "abcdef123456", "run 1001", "attempt 2"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output %q lacks %q", out.String(), want)
		}
	}
}

func TestGitCIRerunWithoutPRAsksForTaskBranchPR(t *testing.T) {
	got := fakeBrokerCI(t, 200, `{"pr":3,"url":"u","head_sha":"abc","runs":[{"run_id":9,"attempt":2}]}`)
	resetCIRerunFlags()
	gitCIRerunCmd.SetOut(&bytes.Buffer{})
	gitCIRerunCmd.SetContext(context.Background())
	if err := runGitCIRerun(gitCIRerunCmd, nil); err != nil {
		t.Fatal(err)
	}
	if got.PR != 0 {
		t.Fatalf("broker saw %+v, want no PR number", got)
	}
}

func TestGitCIRerunRefusalReasonReachesTheAgent(t *testing.T) {
	fakeBrokerCI(t, 409, "ci_already_reran: the failed run of PR #7 was already rerun once")
	resetCIRerunFlags()
	gitCIRerunCmd.SetOut(&bytes.Buffer{})
	gitCIRerunCmd.SetContext(context.Background())
	err := runGitCIRerun(gitCIRerunCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "ci_already_reran") {
		t.Fatalf("error %v", err)
	}
}

func TestGitCIRerunNoBroker(t *testing.T) {
	t.Setenv("MULTICA_BROKER_SOCKET", "")
	resetCIRerunFlags()
	gitCIRerunCmd.SetContext(context.Background())
	if err := runGitCIRerun(gitCIRerunCmd, nil); err == nil || !strings.Contains(err.Error(), "no push broker") {
		t.Fatalf("error %v", err)
	}
}

func TestGitCIRerunRejectsBadPR(t *testing.T) {
	fakeBrokerCI(t, 200, `{}`)
	resetCIRerunFlags()
	gitCIRerunCmd.ParseFlags([]string{"--pr", "-3"})
	gitCIRerunCmd.SetContext(context.Background())
	if err := runGitCIRerun(gitCIRerunCmd, nil); err == nil || !strings.Contains(err.Error(), "--pr") {
		t.Fatalf("error %v", err)
	}
}
