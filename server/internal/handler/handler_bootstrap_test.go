package handler

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestHandlerTestMainDatabaseFailureFollowsCIContract(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// Own the endpoint for the entire test and reject PostgreSQL connections.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	const password = "handler-bootstrap-password-canary"
	dbURL := "postgres://handler_bootstrap:" + password + "@" + listener.Addr().String() + "/handler_bootstrap?sslmode=disable&connect_timeout=2"
	tests := []struct {
		name string
		url  string
	}{
		{
			name: "malformed URL",
			url:  dbURL + "&application_name=%zz",
		},
		{
			name: "invalid configuration",
			url:  dbURL + "&pool_max_conns=invalid",
		},
		{
			name: "connection failure",
			url:  dbURL,
		},
	}
	for _, tt := range tests {
		for _, ci := range []struct {
			name, value, message string
			status               int
		}{
			{name: "CI=true", value: "true", message: "ERROR: integration suite did not run: database is required in CI:", status: 1},
			{name: "CI=1", value: "1", message: "ERROR: integration suite did not run: database is required in CI:", status: 1},
			{name: "CI=false", value: "false", message: "WARNING: integration suite did not run: database unavailable:", status: 0},
			{name: "CI unset", message: "WARNING: integration suite did not run: database unavailable:", status: 0},
		} {
			t.Run(tt.name+"/"+ci.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, executable, "-test.run=^TestCreateSkillSkipsSkillMdFile$", "-test.v")
				cmd.Env = make([]string, 0, len(os.Environ())+1)
				for _, entry := range os.Environ() {
					if !strings.HasPrefix(entry, "CI=") {
						cmd.Env = append(cmd.Env, entry)
					}
				}
				cmd.Env = append(cmd.Env, "DATABASE_URL="+tt.url)
				if ci.value != "" {
					cmd.Env = append(cmd.Env, "CI="+ci.value)
				}
				output, err := cmd.CombinedOutput()
				if ctx.Err() != nil {
					t.Fatalf("test bootstrap timed out: %v", ctx.Err())
				}
				if ci.status == 0 {
					if err != nil {
						t.Fatalf("expected a skip exit, got %v; output: %s", err, output)
					}
				} else {
					var exitErr *exec.ExitError
					if !errors.As(err, &exitErr) || exitErr.ExitCode() != ci.status {
						t.Fatalf("expected exit %d, got %v; output: %s", ci.status, err, output)
					}
				}
				text := string(output)
				if !strings.Contains(text, ci.message) {
					t.Errorf("missing database failure diagnostic; output: %s", text)
				}
				if strings.Contains(text, "=== RUN") {
					t.Errorf("bootstrap reached a test case; output: %s", text)
				}
				if strings.Contains(text, password) {
					t.Error("database failure diagnostic exposed the password")
				}
			})
		}
	}
}
