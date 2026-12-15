package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

const mergeTestSHA = "0123456789abcdef0123456789abcdef01234567"

// fakeMergeBroker answers POST /pr/merge on a socket and records the request.
func fakeMergeBroker(t *testing.T, status int, reply string) (sock string, got *broker.MergeRequest) {
	t.Helper()
	dir, err := os.MkdirTemp("", "mb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock = filepath.Join(dir, "b.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	got = &broker.MergeRequest{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /pr/merge", func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(got)
		w.WriteHeader(status)
		w.Write([]byte(reply))
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return sock, got
}

func runMergeCmd(t *testing.T, sock string, ghArgs bool, args ...string) (string, error) {
	t.Helper()
	t.Setenv(broker.SocketEnv, sock)
	cmd := &cobra.Command{}
	f := cmd.Flags()
	f.Int("number", 0, "")
	f.String("title", "", "")
	f.String("body", "", "")
	f.String("base", "", "")
	f.String("body-file", "", "")
	f.Bool("draft", false, "")
	f.Bool("no-precheck", false, "")
	f.String("match-head-commit", "", "")
	f.String("repo", "", "")
	f.Bool("squash", false, "")
	f.Bool("merge", false, "")
	f.Bool("gh-args", ghArgs, "")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	if err := f.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if !ghArgs {
		// split the command's own flags from its positional args
		var pos []string
		for i := 0; i < len(args); i++ {
			if strings.HasPrefix(args[i], "--") {
				name := strings.TrimPrefix(args[i], "--")
				if name == "squash" || name == "merge" {
					f.Set(name, "true")
				} else {
					i++
					f.Set(name, args[i])
				}
				continue
			}
			pos = append(pos, args[i])
		}
		args = pos
	}
	err := runGitPR(cmd, args)
	return out.String(), err
}

func TestGitPRMergeSendsMatchHeadAndMethod(t *testing.T) {
	sock, got := fakeMergeBroker(t, 200, `{"number":7,"url":"u","method":"squash"}`)
	out, err := runMergeCmd(t, sock, false, "merge", "7", "--match-head-commit", mergeTestSHA, "--squash")
	if err != nil || !strings.Contains(out, "#7 merged") {
		t.Fatalf("out %q err %v", out, err)
	}
	if got.Number != 7 || got.MatchHead != mergeTestSHA || got.Method != "squash" {
		t.Fatalf("broker saw %+v", got)
	}
}

func TestGitPRMergeViaGHArgs(t *testing.T) {
	sock, got := fakeMergeBroker(t, 200, `{"number":7,"url":"u","method":"merge","queued":true}`)
	out, err := runMergeCmd(t, sock, true, "pr", "merge", "7", "--merge", "--match-head-commit", mergeTestSHA)
	if err != nil || !strings.Contains(out, "queued for merge") {
		t.Fatalf("out %q err %v", out, err)
	}
	if got.Number != 7 || got.Method != "merge" {
		t.Fatalf("broker saw %+v", got)
	}
}

func TestGitPRMergeRefusalsStopBeforeOrAtTheBroker(t *testing.T) {
	sock, got := fakeMergeBroker(t, 403, "merge_refused: written by this run's agent")
	if _, err := runMergeCmd(t, sock, true, "pr", "merge", "7", "--squash"); err == nil || got.Number != 0 {
		t.Fatalf("a merge with no --match-head-commit reached the broker: %v %+v", err, got)
	}
	_, err := runMergeCmd(t, sock, false, "merge", "7", "--match-head-commit", mergeTestSHA, "--squash")
	if err == nil || !strings.Contains(err.Error(), "merge_refused") {
		t.Fatalf("err = %v, want the broker's refusal", err)
	}
}
