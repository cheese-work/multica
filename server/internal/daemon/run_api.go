package daemon

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// runAPIMux is the daemon API a sandboxed run may reach: /health,
// /repo/checkout, and the per-run /go-slot/* admission lease routes (CHE-6503,
// CHE-10883). Every other daemon route, including /shutdown, /maintenance/*,
// /environments/*, and /browser/lease, answers 404.
func (d *Daemon) runAPIMux(startedAt time.Time, taskID string) *http.ServeMux {
	return d.runAPIMuxForRun(startedAt, d.goSlotManager().openRun(taskID))
}

func (d *Daemon) runAPIMuxForRun(startedAt time.Time, run *goSlotRun) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", d.healthHandler(startedAt))
	mux.HandleFunc("/repo/checkout", d.repoCheckoutHandler())
	mux.HandleFunc("/go-slot/acquire", d.goSlotAcquireHandler(run))
	mux.HandleFunc("/go-slot/heartbeat", d.goSlotHeartbeatHandler(run))
	mux.HandleFunc("/go-slot/release", d.goSlotReleaseHandler(run))
	return mux
}

// newRunAPIServer configures the shared per-run HTTP server with
// ReadHeaderTimeout=1s and IdleTimeout=10s only. No server-wide ReadTimeout or
// WriteTimeout is set so /repo/checkout keeps its full lock-wait and worktree
// lifetime; /go-slot/* enforces its own 2-second per-route deadlines.
func (d *Daemon) newRunAPIServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: time.Second,
		IdleTimeout:       10 * time.Second,
	}
}

// startRunAPI serves runAPIMux on a Unix socket created inside dir (mode 0600)
// bound to taskID and returns its path and an idempotent stop func that stops
// new requests, releases every remaining go-slot lease bound to that run, and
// removes the socket directory. The caller binds dir, and only dir, into one
// run's sandbox.
func (d *Daemon) startRunAPI(dir, taskID string) (sock string, stop func(), err error) {
	sock = filepath.Join(dir, "daemon.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return "", nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		ln.Close()
		return "", nil, err
	}
	run := d.goSlotManager().openRun(taskID)
	srv := d.newRunAPIServer(d.runAPIMuxForRun(time.Now(), run))
	go func() { _ = srv.Serve(ln) }() // returns http.ErrServerClosed on stop
	var stopOnce sync.Once
	stop = func() {
		stopOnce.Do(func() {
			_ = srv.Close() // stops new requests and unlinks the socket
			d.goSlotManager().closeRun(run)
			_ = os.RemoveAll(dir)
		})
	}
	return sock, stop, nil
}
