package rum

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const testCommit = "0123456789abcdef0123456789abcdef01234567"

func okBatch() Batch {
	return Batch{Events: []Event{{Event: "page_ready", Route: "issue", ClientEnv: "web", DurationMS: 1}}}
}

func closeSink(t *testing.T, s *Sink) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// A full 256-batch queue drops the overflow with a bounded reason and never blocks.
func TestSubmitOnFullQueueDropsWithoutBlocking(t *testing.T) {
	s := &Sink{dir: t.TempDir(), commit: testCommit, queue: make(chan record, queueCapacity), done: make(chan struct{}), drops: map[string]uint64{}}
	accepted := 0
	start := time.Now()
	for i := 0; i < queueCapacity+44; i++ {
		if s.Submit(okBatch()) {
			accepted++
		}
	}
	if accepted != queueCapacity {
		t.Fatalf("accepted = %d, want %d", accepted, queueCapacity)
	}
	if got := s.Drops()["queue_full"]; got != 44 {
		t.Fatalf("queue_full drops = %d, want 44", got)
	}
	if time.Since(start) > time.Second {
		t.Fatal("Submit waited on a full queue")
	}
}

// Storage that cannot be written counts a bounded-reason drop and does not crash.
func TestFailingStorageCountsDrop(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rum")
	s, err := NewSink(dir, testCommit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if !s.Submit(okBatch()) {
		t.Fatal("Submit must accept before the worker sees the failure")
	}
	closeSink(t, s)
	if got := s.Drops()["storage"]; got != 1 {
		t.Fatalf("storage drops = %v, want 1", s.Drops())
	}
}

func TestReadOnlyDirectoryCountsDrop(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	s, err := NewSink(dir, testCommit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	s.Submit(okBatch())
	closeSink(t, s)
	if got := s.Drops()["storage"]; got != 1 {
		t.Fatalf("storage drops = %v, want 1", s.Drops())
	}
}

// Submit after Close is a counted drop; Close is idempotent and bounded.
func TestShutdownIsCleanAndIdempotent(t *testing.T) {
	s, err := NewSink(t.TempDir(), testCommit)
	if err != nil {
		t.Fatal(err)
	}
	s.Submit(okBatch())
	closeSink(t, s)
	closeSink(t, s)
	if s.Submit(okBatch()) {
		t.Fatal("Submit accepted after Close")
	}
	if s.Drops()["closed"] != 1 {
		t.Fatalf("drops = %v", s.Drops())
	}
}

func TestCloseHonoursContextDeadline(t *testing.T) {
	s := &Sink{dir: t.TempDir(), commit: testCommit, queue: make(chan record, 1), done: make(chan struct{}), workerStopped: make(chan struct{}), drops: map[string]uint64{}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := s.Close(ctx); err == nil {
		t.Fatal("Close with a stuck worker must return the context error")
	}
}

// The 50 MB cap holds: a batch that would exceed it is dropped, not written.
func TestStorageCapRejectsWriteThatWouldExceedIt(t *testing.T) {
	dir := t.TempDir()
	s, err := NewSink(dir, testCommit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rum-fill.jsonl"), make([]byte, maxStoredBytes-10), 0600); err != nil {
		t.Fatal(err)
	}
	s.Submit(okBatch())
	closeSink(t, s)
	if s.Drops()["storage"] != 1 {
		t.Fatalf("drops = %v, want storage=1", s.Drops())
	}
	total, err := s.totalBytes()
	if err != nil || total != maxStoredBytes-10 {
		t.Fatalf("total = %d err = %v", total, err)
	}
}

// Files older than 14 days are evicted before the next write; newer ones stay.
func TestFourteenDayEviction(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "rum-old.jsonl")
	fresh := filepath.Join(dir, "rum-fresh.jsonl")
	for _, p := range []string{old, fresh} {
		if err := os.WriteFile(p, []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-15 * 24 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	s, err := NewSink(dir, testCommit)
	if err != nil {
		t.Fatal(err)
	}
	s.Submit(okBatch())
	closeSink(t, s)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old file not evicted: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh file removed: %v", err)
	}
}

// The sink stays within its own share of the combined 150,000,000-byte plan budget.
func TestSinkCapFitsPlanBudget(t *testing.T) {
	if maxStoredBytes > 50<<20 || maxStoredBytes >= 150_000_000 {
		t.Fatalf("maxStoredBytes = %d exceeds plan budget share", maxStoredBytes)
	}
}
