package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// CHE-12617: bot-mode git identity must route correctly in both daemon modes.
// Standalone: task routes ride HealthPort. Supervised worker: the supervisor
// owns HealthPort and tasks reach the daemon on the generation-private task
// listener. With a push broker configured, both modes stay broker-confined:
// host identity, no credential helper, no raw token.

type daemonMode struct {
	name   string
	worker bool
}

var daemonModes = []daemonMode{{"standalone", false}, {"worker", true}}

// newModeDaemon returns a daemon in the given mode plus the handler its task
// routes are served by (healthMux standalone, taskMux in worker mode) and the
// port tasks are told to use.
func newModeDaemon(t *testing.T, serverURL string, broker bool, m daemonMode) (*Daemon, http.Handler, int) {
	t.Helper()
	d := newBrokerRefusalTestDaemon(t, serverURL, broker)
	if !m.worker {
		h := d.healthMux(time.Now())
		return d, h, d.cfg.HealthPort
	}
	d.cfg.WorkerMode = true
	d.cfg.TaskListenAddr = "127.0.0.1:0"
	addr, err := d.StartTaskListener()
	if err != nil {
		t.Fatalf("StartTaskListener: %v", err)
	}
	t.Cleanup(d.closeTaskListener)
	_, portStr, _ := net.SplitHostPort(addr)
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil || port == d.cfg.HealthPort {
		t.Fatalf("task listener port %q must be set and differ from HealthPort %d", portStr, d.cfg.HealthPort)
	}
	h := d.taskMux(time.Now())
	return d, h, port
}

func checkoutVia(t *testing.T, h http.Handler, workDir string) *httptest.ResponseRecorder {
	t.Helper()
	payload, _ := json.Marshal(repoCheckoutRequest{
		URL: "https://github.com/acme/demo", WorkspaceID: "ws-1", TaskID: "task-1", WorkDir: workDir,
	})
	req := httptest.NewRequest(http.MethodPost, "/repo/checkout", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer mat_bot_mode")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func botTask(workDir string) activeRepoCheckoutTask {
	return activeRepoCheckoutTask{
		WorkspaceID: "ws-1", TaskID: "task-1", AgentName: "Emacs", WorkDir: workDir,
		RuntimeOwnerID: "owner-1", InitiatorID: "owner-1", AgentGitIdentityMode: "bot",
	}
}

func TestBrokerConfinedPushInStandaloneAndWorkerModes(t *testing.T) {
	for _, m := range daemonModes {
		t.Run(m.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := tokenCountingServer(t, &calls)
			d, h, _ := newModeDaemon(t, srv.URL, true, m)
			cache := &recordingRepoCache{lookupPath: t.TempDir()}
			d.repoCache = cache
			workDir := t.TempDir()
			d.registerActiveRepoCheckoutTask("mat_bot_mode", botTask(workDir))

			if rec := checkoutVia(t, h, workDir); rec.Code != http.StatusOK {
				t.Fatalf("checkout status = %d; body = %s", rec.Code, rec.Body.String())
			}
			if len(cache.params) != 1 || cache.params[0].GitIdentity != nil {
				t.Fatalf("broker-configured checkout must keep host identity, got %+v", cache.params)
			}

			req := httptest.NewRequest(http.MethodPost, "/repo/git-credential", strings.NewReader("protocol=https\nhost=github.com\npath=acme/demo.git\n\n"))
			req.Header.Set("Authorization", "Bearer mat_bot_mode")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "ghs_raw_contents_write") {
				t.Fatalf("credential helper = %d %q, want 403 without a token", rec.Code, rec.Body.String())
			}
			if n := calls.Load(); n != 0 {
				t.Fatalf("raw Bot token requested %d times", n)
			}
		})
	}
}

// Without a broker, bot mode wires the credential helper to the port tasks
// actually reach: HealthPort standalone, the task listener in worker mode.
func TestBotCredentialHelperTargetsTaskPortInEachMode(t *testing.T) {
	for _, m := range daemonModes {
		t.Run(m.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := tokenCountingServer(t, &calls)
			d, h, port := newModeDaemon(t, srv.URL, false, m)
			cache := &recordingRepoCache{lookupPath: t.TempDir()}
			d.repoCache = cache
			workDir := t.TempDir()
			d.registerActiveRepoCheckoutTask("mat_bot_mode", botTask(workDir))

			if rec := checkoutVia(t, h, workDir); rec.Code != http.StatusOK {
				t.Fatalf("checkout status = %d; body = %s", rec.Code, rec.Body.String())
			}
			if len(cache.params) != 1 || cache.params[0].GitIdentity == nil {
				t.Fatalf("expected bot identity, got %+v", cache.params)
			}
			want := fmt.Sprintf("http://127.0.0.1:%d/repo/git-credential", port)
			if got := cache.params[0].GitIdentity.CredentialHelperURL; got != want {
				t.Fatalf("credential helper URL = %q, want %q", got, want)
			}
		})
	}
}
