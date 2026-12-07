package rum

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSinkWritesServerDerivedCommitAndNoUserIdentity(t *testing.T) {
	dir := t.TempDir()
	commit := "0123456789abcdef0123456789abcdef01234567"
	sink, err := NewSink(dir, commit)
	if err != nil {
		t.Fatal(err)
	}
	if !sink.Submit(Batch{Events: []Event{{Event: "page_ready", Route: "issue", ClientEnv: "web", DurationMS: 10}}}) {
		t.Fatal("Submit rejected a valid batch")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries = %v, err = %v", entries, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	var got record
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.ServerCommit != commit || len(got.Events) != 1 {
		t.Fatalf("record = %#v", got)
	}
	if string(data) == "" || containsAny(string(data), "user_id", "workspace_id", "token", "url") {
		t.Fatalf("stored record contains disallowed data: %s", data)
	}
}

func containsAny(value string, forbidden ...string) bool {
	for _, part := range forbidden {
		if strings.Contains(value, part) {
			return true
		}
	}
	return false
}
