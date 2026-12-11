package daemon

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/multica-ai/multica/server/internal/cli"
)

func TestSupervisorServicesStartAndStop(t *testing.T) {
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", t.TempDir())
	if err := cli.SaveCLIConfig(cli.CLIConfig{Token: "test-token"}); err != nil {
		t.Fatal(err)
	}
	var renewals atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tokens/current/renew" && r.Header.Get("Authorization") == "Bearer test-token" {
			renewals.Add(1)
			_, _ = io.WriteString(w, `{"renewed":false}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	services := NewSupervisorDataServices(Config{WorkspacesRoot: t.TempDir(), ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	stop, err := services.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	if renewals.Load() != 1 {
		t.Fatalf("startup renewals = %d, want 1", renewals.Load())
	}
	if _, err := services.Start(context.Background()); err == nil {
		t.Fatal("second service owner started")
	}
}
