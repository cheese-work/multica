package rum

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	maxStoredBytes = 50 << 20
	queueCapacity  = 256
)

type record struct {
	ReceivedAt   time.Time `json:"received_at"`
	ServerCommit string    `json:"server_commit"`
	Events       []Event   `json:"events"`
}

// Sink accepts batches without waiting for filesystem work. A single worker
// owns all JSONL writes; a full queue is an intentional best-effort drop.
type Sink struct {
	dir           string
	commit        string
	queue         chan record
	done          chan struct{}
	workerStopped chan struct{}
	once          sync.Once
	mu            sync.Mutex
	drops         map[string]uint64
}

func NewSink(dir, commit string) (*Sink, error) {
	if dir == "" || !validCommit(commit) {
		return nil, errors.New("invalid rum sink configuration")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	s := &Sink{dir: dir, commit: commit, queue: make(chan record, queueCapacity), done: make(chan struct{}), workerStopped: make(chan struct{}), drops: map[string]uint64{}}
	go s.run()
	return s, nil
}

func (s *Sink) Enabled() bool { return s != nil }

func (s *Sink) Submit(batch Batch) bool {
	if s == nil {
		return false
	}
	r := record{ReceivedAt: time.Now().UTC(), ServerCommit: s.commit, Events: batch.Events}
	select {
	case <-s.done:
		s.drop("closed")
		return false
	default:
	}
	select {
	case s.queue <- r:
		return true
	default:
		s.drop("queue_full")
		return false
	}
}

func (s *Sink) Drops() map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make(map[string]uint64, len(s.drops))
	for k, v := range s.drops {
		result[k] = v
	}
	return result
}

func (s *Sink) drop(reason string) { s.mu.Lock(); s.drops[reason]++; s.mu.Unlock() }

func (s *Sink) Close(ctx context.Context) error {
	s.once.Do(func() { close(s.done) })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.workerDone():
		return nil
	}
}

func (s *Sink) workerDone() <-chan struct{} { return s.workerStopped }

func (s *Sink) run() {
	defer close(s.workerStopped)
	for {
		select {
		case <-s.done:
			for {
				select {
				case r := <-s.queue:
					s.write(r)
				default:
					return
				}
			}
		case r := <-s.queue:
			s.write(r)
		}
	}
}

func (s *Sink) write(r record) {
	if err := s.evictExpired(r.ReceivedAt); err != nil {
		s.drop("storage")
		return
	}
	data, err := json.Marshal(r)
	if err != nil {
		s.drop("storage")
		return
	}
	data = append(data, '\n')
	if n, err := s.totalBytes(); err != nil || n+int64(len(data)) > maxStoredBytes {
		s.drop("storage")
		return
	}
	path := filepath.Join(s.dir, "rum-"+r.ReceivedAt.Format("2006-01-02")+".jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		s.drop("storage")
		return
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		s.drop("storage")
	}
}

func (s *Sink) evictExpired(now time.Time) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	cutoff := now.Add(-14 * 24 * time.Hour)
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".jsonl" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().Before(cutoff) {
			if err := os.Remove(filepath.Join(s.dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Sink) totalBytes() (int64, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".jsonl" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return 0, err
		}
		total += info.Size()
	}
	return total, nil
}
