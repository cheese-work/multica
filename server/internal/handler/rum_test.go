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
