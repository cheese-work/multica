package rum

import (
	"strings"
	"testing"
	"time"
)

func TestDecodeBatchRejectsUnknownFieldsAndInvalidValues(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"unknown field", `{"events":[{"event":"page_ready","route":"issue","duration_ms":12,"url":"https://private.invalid"}]}`},
		{"unknown event", `{"events":[{"event":"arbitrary","route":"issue","duration_ms":12}]}`},
		{"unknown route", `{"events":[{"event":"page_ready","route":"/issues/secret-id","duration_ms":12}]}`},
		{"negative timing", `{"events":[{"event":"page_ready","route":"issue","duration_ms":-1}]}`},
		{"non-finite timing", `{"events":[{"event":"page_ready","route":"issue","duration_ms":1e999}]}`},
		{"too many events", `{"events":[` + strings.Repeat(`{"event":"page_ready","route":"issue","duration_ms":1},`, MaxEvents) + `{"event":"page_ready","route":"issue","duration_ms":1}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := DecodeBatch(strings.NewReader(tt.body)); err == nil {
				t.Fatal("DecodeBatch() accepted invalid input")
			}
		})
	}
}

func TestLimiterAllowsSixtyAndExpiresBuckets(t *testing.T) {
	l := NewLimiter()
	now := time.Unix(100, 0)
	for i := 0; i < 60; i++ {
		if !l.Allow("user", now) {
			t.Fatalf("request %d was rejected", i+1)
		}
	}
	if l.Allow("user", now) {
		t.Fatal("request 61 was accepted")
	}
	if !l.Allow("user", now.Add(time.Minute)) {
		t.Fatal("bucket did not expire")
	}
}

func TestDecodeBatchAcceptsBoundedEvent(t *testing.T) {
	got, err := DecodeBatch(strings.NewReader(`{"events":[{"event":"page_ready","route":"issue","client_env":"web","duration_ms":12.5,"client_commit":"0123456789abcdef0123456789abcdef01234567"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Events) != 1 || got.Events[0].Event != "page_ready" || got.Events[0].DurationMS != 12.5 {
		t.Fatalf("decoded batch = %#v", got)
	}
}
