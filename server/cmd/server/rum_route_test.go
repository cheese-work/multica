package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/realtime"
	"github.com/multica-ai/multica/server/internal/rum"
)

func TestRUMRouteRequiresAuthenticationAndConfigReflectsSink(t *testing.T) {
	sink, err := rum.NewSink(t.TempDir(), "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close(t.Context())
	router, _ := NewRouterWithOptions(nil, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil, RouterOptions{RUMSink: sink})

	request := httptest.NewRequest(http.MethodPost, "/api/telemetry/rum?workspace_id=00000000-0000-0000-0000-000000000001", strings.NewReader(`{"events":[]}`))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous ingest status = %d, want 401", response.Code)
	}

	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"rum_enabled":true`) {
		t.Fatalf("config response = %d %s", response.Code, response.Body.String())
	}
}
