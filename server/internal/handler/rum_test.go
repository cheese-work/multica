package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/rum"
)

func TestPostRUMValidatesAndAcceptsBestEffort(t *testing.T) {
	sink, err := rum.NewSink(t.TempDir(), "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close(context.Background())
	h := &Handler{RUM: sink, RUMLimiter: rum.NewLimiter()}
	request := httptest.NewRequest(http.MethodPost, "/api/telemetry/rum", strings.NewReader(`{"events":[{"event":"page_ready","route":"issue","client_env":"web","duration_ms":12}]}`))
	request.Header.Set("X-User-ID", "user")
	response := httptest.NewRecorder()
	h.PostRUM(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
}

func TestPostRUMReturns413ForOversizedBody(t *testing.T) {
	sink, err := rum.NewSink(t.TempDir(), "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close(context.Background())
	h := &Handler{RUM: sink, RUMLimiter: rum.NewLimiter()}
	request := httptest.NewRequest(http.MethodPost, "/api/telemetry/rum", strings.NewReader(strings.Repeat("x", rum.MaxBatchBytes+1)))
	request.Header.Set("X-User-ID", "user")
	response := httptest.NewRecorder()
	h.PostRUM(response, request)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", response.Code)
	}
}

func postRUM(h *Handler, wrap func(http.Handler) http.Handler, body string, setup func(*http.Request)) int {
	request := httptest.NewRequest(http.MethodPost, "/api/telemetry/rum", strings.NewReader(body))
	request.Header.Set("X-User-ID", "user")
	if setup != nil {
		setup(request)
	}
	response := httptest.NewRecorder()
	var next http.Handler = http.HandlerFunc(h.PostRUM)
	if wrap != nil {
		next = wrap(next)
	}
	next.ServeHTTP(response, request)
	return response.Code
}

const rumOK = `{"events":[{"event":"page_ready","route":"issue","client_env":"web","duration_ms":12}]}`

func TestPostRUMRejectsMachineCredentials(t *testing.T) {
	sink, err := rum.NewSink(t.TempDir(), "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close(context.Background())
	h := &Handler{RUM: sink, RUMLimiter: rum.NewLimiter()}
	for _, source := range []string{"task_token", "cloud_pat"} {
		got := postRUM(h, RequireHumanActor, rumOK, func(r *http.Request) { r.Header.Set("X-Actor-Source", source) })
		if got != http.StatusForbidden {
			t.Errorf("%s = %d, want 403", source, got)
		}
	}
}

func TestPostRUMReturns400ForInvalidBatch(t *testing.T) {
	sink, err := rum.NewSink(t.TempDir(), "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close(context.Background())
	h := &Handler{RUM: sink, RUMLimiter: rum.NewLimiter()}
	if got := postRUM(h, nil, `{"events":[{"event":"page_ready","route":"issue","client_env":"web","duration_ms":-5}]}`, nil); got != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", got)
	}
}

func TestPostRUMReturns429AfterPerUserBurst(t *testing.T) {
	sink, err := rum.NewSink(t.TempDir(), "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close(context.Background())
	h := &Handler{RUM: sink, RUMLimiter: rum.NewLimiter()}
	for i := 0; i < 60; i++ {
		if got := postRUM(h, nil, rumOK, nil); got != http.StatusAccepted {
			t.Fatalf("request %d = %d, want 202", i, got)
		}
	}
	if got := postRUM(h, nil, rumOK, nil); got != http.StatusTooManyRequests {
		t.Fatalf("61st = %d, want 429", got)
	}
}

func TestPostRUMDisabledReturns404(t *testing.T) {
	if got := postRUM(&Handler{}, nil, rumOK, nil); got != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", got)
	}
}

// Storage failure and a closed sink never change a valid batch's 202.
func TestPostRUMReturns202WhenSinkCannotStore(t *testing.T) {
	sink, err := rum.NewSink(t.TempDir(), "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	sink.Close(context.Background())
	h := &Handler{RUM: sink, RUMLimiter: rum.NewLimiter()}
	if got := postRUM(h, nil, rumOK, nil); got != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 after sink closed", got)
	}
	if sink.Drops()["closed"] != 1 {
		t.Fatalf("drops = %v", sink.Drops())
	}
}
