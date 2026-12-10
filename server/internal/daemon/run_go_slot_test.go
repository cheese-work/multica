//go:build !windows

package daemon

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

func makeValidGoSlotDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "slots")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < goSlotCount; i++ {
		p := filepath.Join(dir, fmt.Sprintf("slot-%d", i))
		f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Chmod(0o600); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
	}
	return dir
}

func tryHostFlock(t *testing.T, path string) (*os.File, bool) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		return f, true
	}
	f.Close()
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return nil, false
	}
	t.Fatalf("flock %s: %v", path, err)
	return nil, false
}

func unixHTTPClient(sock string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sock)
			},
		},
	}
}

func postJSON(t *testing.T, client *http.Client, path string, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://run"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return resp, data
}

func TestGoSlotUnconfiguredFailsClosed(t *testing.T) {
	d := runAPIDaemon(t)
	mgr := d.goSlotManager()
	t.Cleanup(d.closeGoSlots)
	if mgr.dir != "" {
		t.Fatalf("unconfigured manager has directory %q; must not open a file", mgr.dir)
	}
	run := mgr.openRun("task")
	t.Cleanup(func() { mgr.closeRun(run) })
	w := httptest.NewRecorder()
	d.runAPIMuxForRun(time.Now(), run).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/go-slot/acquire", strings.NewReader(`{}`)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("acquire = %d (%s), want 503", w.Code, w.Body.String())
	}
	if len(mgr.leases) != 0 {
		t.Fatalf("unconfigured acquire granted %d leases", len(mgr.leases))
	}
}

func TestGoSlotConfiguredDirectory(t *testing.T) {
	d := runAPIDaemon(t)
	d.cfg.GoSlotDir = makeValidGoSlotDir(t)
	t.Cleanup(d.closeGoSlots)
	w := httptest.NewRecorder()
	d.runAPIMux(time.Now(), "task").ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/go-slot/acquire", strings.NewReader(`{}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("acquire = %d (%s), want 200", w.Code, w.Body.String())
	}
}

func TestGoSlotMixedHostFlockAndTwoRunSocketsContention(t *testing.T) {
	slotDir := makeValidGoSlotDir(t)
	d := runAPIDaemon(t)
	d.goSlots = newGoSlotManager(slotDir)
	t.Cleanup(d.closeGoSlots)

	// Hold slot-0 directly via host flock.
	hostLock0, ok := tryHostFlock(t, filepath.Join(slotDir, "slot-0"))
	if !ok {
		t.Fatal("failed to acquire initial host flock on slot-0")
	}
	defer func() {
		if hostLock0 != nil {
			hostLock0.Close()
		}
	}()

	dirA, err := os.MkdirTemp("", "rapi-a-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dirA) })
	sockA, stopA, err := d.startRunAPI(dirA, "task-a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stopA)

	dirB, err := os.MkdirTemp("", "rapi-b-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dirB) })
	sockB, stopB, err := d.startRunAPI(dirB, "task-b")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stopB)

	clientA := unixHTTPClient(sockA)
	clientB := unixHTTPClient(sockB)

	respA, bodyA := postJSON(t, clientA, "/go-slot/acquire", `{}`)
	if respA.StatusCode != http.StatusOK {
		t.Fatalf("run A acquire = %d (%s), want 200", respA.StatusCode, bodyA)
	}
	var acqA goSlotAcquireResponse
	if err := json.Unmarshal(bodyA, &acqA); err != nil {
		t.Fatalf("unmarshal A: %v", err)
	}
	if acqA.Slot == 0 || acqA.Slot < 0 || acqA.Slot >= goSlotCount {
		t.Fatalf("run A got slot %d, want 1 or 2 (slot-0 is host-locked)", acqA.Slot)
	}

	respB, bodyB := postJSON(t, clientB, "/go-slot/acquire", `{}`)
	if respB.StatusCode != http.StatusOK {
		t.Fatalf("run B acquire = %d (%s), want 200", respB.StatusCode, bodyB)
	}
	var acqB goSlotAcquireResponse
	if err := json.Unmarshal(bodyB, &acqB); err != nil {
		t.Fatalf("unmarshal B: %v", err)
	}
	if acqB.Slot == 0 || acqB.Slot == acqA.Slot {
		t.Fatalf("run B got slot %d (A=%d), want distinct unlocked slot", acqB.Slot, acqA.Slot)
	}

	// All 3 slots are held (slot-0 by host, other 2 by run A and run B).
	// A 4th acquire from either socket must return 429 and must not drop held locks.
	for name, cl := range map[string]*http.Client{"run A": clientA, "run B": clientB} {
		resp4, body4 := postJSON(t, cl, "/go-slot/acquire", `{}`)
		if resp4.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("4th acquire (%s) = %d (%s), want 429", name, resp4.StatusCode, body4)
		}
	}
	for i := 0; i < goSlotCount; i++ {
		if f, locked := tryHostFlock(t, filepath.Join(slotDir, fmt.Sprintf("slot-%d", i))); locked {
			f.Close()
			t.Fatalf("slot-%d was unexpectedly unlocked while all 3 slots were held", i)
		}
	}

	// Release run A's lease -> host flock can take that slot, then run B can acquire it.
	respRelA, _ := postJSON(t, clientA, "/go-slot/release", fmt.Sprintf(`{"lease_id":%q}`, acqA.LeaseID))
	if respRelA.StatusCode != http.StatusNoContent {
		t.Fatalf("release A = %d, want 204", respRelA.StatusCode)
	}
	fA, locked := tryHostFlock(t, filepath.Join(slotDir, fmt.Sprintf("slot-%d", acqA.Slot)))
	if !locked {
		t.Fatalf("slot-%d still locked after run A release", acqA.Slot)
	}
	fA.Close()

	// Release host lock on slot-0 -> run A can now acquire slot-0.
	hostLock0.Close()
	hostLock0 = nil
	respA2, bodyA2 := postJSON(t, clientA, "/go-slot/acquire", `{}`)
	if respA2.StatusCode != http.StatusOK {
		t.Fatalf("run A re-acquire after host release = %d (%s), want 200", respA2.StatusCode, bodyA2)
	}
	var acqA2 goSlotAcquireResponse
	if err := json.Unmarshal(bodyA2, &acqA2); err != nil {
		t.Fatal(err)
	}
	if acqA2.Slot != 0 {
		t.Fatalf("run A re-acquire slot = %d, want 0", acqA2.Slot)
	}
}

func TestGoSlotValidationErrorsReturn503(t *testing.T) {
	t.Run("missing dir", func(t *testing.T) {
		d := runAPIDaemon(t)
		d.goSlots = newGoSlotManager(filepath.Join(t.TempDir(), "does-not-exist"))
		mux := d.runAPIMux(time.Now(), "task-1")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/go-slot/acquire", strings.NewReader(`{}`)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("missing dir = %d, want 503", rec.Code)
		}
	})

	t.Run("symlink dir", func(t *testing.T) {
		realDir := makeValidGoSlotDir(t)
		linkDir := filepath.Join(t.TempDir(), "slots-link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		d := runAPIDaemon(t)
		d.goSlots = newGoSlotManager(linkDir)
		mux := d.runAPIMux(time.Now(), "task-1")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/go-slot/acquire", strings.NewReader(`{}`)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("symlink dir = %d, want 503", rec.Code)
		}
	})

	t.Run("wrong dir mode", func(t *testing.T) {
		slotDir := makeValidGoSlotDir(t)
		if err := os.Chmod(slotDir, 0o755); err != nil {
			t.Fatal(err)
		}
		d := runAPIDaemon(t)
		d.goSlots = newGoSlotManager(slotDir)
		mux := d.runAPIMux(time.Now(), "task-1")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/go-slot/acquire", strings.NewReader(`{}`)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("wrong dir mode = %d, want 503", rec.Code)
		}
	})

	t.Run("wrong owner uid", func(t *testing.T) {
		slotDir := makeValidGoSlotDir(t)
		d := runAPIDaemon(t)
		mgr := newGoSlotManager(slotDir)
		mgr.expectedUID = os.Geteuid() + 1
		d.goSlots = mgr
		mux := d.runAPIMux(time.Now(), "task-1")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/go-slot/acquire", strings.NewReader(`{}`)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("wrong owner uid = %d, want 503", rec.Code)
		}
	})

	t.Run("symlink slot file", func(t *testing.T) {
		slotDir := makeValidGoSlotDir(t)
		target := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		slot1 := filepath.Join(slotDir, "slot-1")
		if err := os.Remove(slot1); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, slot1); err != nil {
			t.Fatal(err)
		}
		d := runAPIDaemon(t)
		d.goSlots = newGoSlotManager(slotDir)
		mux := d.runAPIMux(time.Now(), "task-1")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/go-slot/acquire", strings.NewReader(`{}`)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("symlink slot-1 = %d, want 503", rec.Code)
		}
		// Must not have granted a lease on slot-0 either.
		if f, locked := tryHostFlock(t, filepath.Join(slotDir, "slot-0")); !locked {
			t.Fatal("slot-0 was locked despite slot-1 validation failure")
		} else {
			f.Close()
		}
	})

	t.Run("wrong slot file mode", func(t *testing.T) {
		slotDir := makeValidGoSlotDir(t)
		if err := os.Chmod(filepath.Join(slotDir, "slot-2"), 0o644); err != nil {
			t.Fatal(err)
		}
		d := runAPIDaemon(t)
		d.goSlots = newGoSlotManager(slotDir)
		mux := d.runAPIMux(time.Now(), "task-1")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/go-slot/acquire", strings.NewReader(`{}`)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("wrong slot-2 mode = %d, want 503", rec.Code)
		}
	})

	t.Run("empty task id", func(t *testing.T) {
		slotDir := makeValidGoSlotDir(t)
		d := runAPIDaemon(t)
		d.goSlots = newGoSlotManager(slotDir)
		mux := d.runAPIMux(time.Now(), "")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/go-slot/acquire", strings.NewReader(`{}`)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("empty taskID = %d, want 503", rec.Code)
		}
	})
}

func TestGoSlotMethodsBodyLimitsAndInputIsolation(t *testing.T) {
	slotDir := makeValidGoSlotDir(t)
	d := runAPIDaemon(t)
	d.goSlots = newGoSlotManager(slotDir)
	t.Cleanup(d.closeGoSlots)
	mux := d.runAPIMux(time.Now(), "task-owner")

	// Non-POST returns 405 + Allow: POST on all /go-slot/* routes.
	for _, path := range []string{"/go-slot/acquire", "/go-slot/heartbeat", "/go-slot/release"} {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d, want 405", method, path, rec.Code)
			}
			if got := rec.Header().Get("Allow"); got != http.MethodPost {
				t.Errorf("%s %s Allow = %q, want POST", method, path, got)
			}
		}
	}

	// Oversized body (> 1 KiB) returns 413.
	oversized := `{"lease_id":"` + strings.Repeat("a", 1025) + `"}`
	for _, path := range []string{"/go-slot/acquire", "/go-slot/heartbeat", "/go-slot/release"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(oversized)))
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("POST %s oversized = %d, want 413", path, rec.Code)
		}
	}

	// Malformed JSON and missing lease_id return 400.
	for _, path := range []string{"/go-slot/acquire", "/go-slot/heartbeat", "/go-slot/release"} {
		for _, bad := range []string{"{not-json", `{"a":1} trailing`, `null`, `[]`} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(bad)))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("POST %s body=%q = %d, want 400", path, bad, rec.Code)
			}
		}
	}
	for _, path := range []string{"/go-slot/heartbeat", "/go-slot/release"} {
		for _, bad := range []string{``, `{}`, `{"lease_id":""}`} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(bad)))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("POST %s missing lease_id (%q) = %d, want 400", path, bad, rec.Code)
			}
		}
	}

	// Caller-supplied task_id and path in acquire are ignored.
	evilDir := filepath.Join(t.TempDir(), "evil-slots")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/go-slot/acquire",
		strings.NewReader(fmt.Sprintf(`{"task_id":"task-spoof","path":%q}`, evilDir))))
	if rec.Code != http.StatusOK {
		t.Fatalf("acquire with extra fields = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var acq goSlotAcquireResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &acq); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(evilDir); !os.IsNotExist(err) {
		t.Fatalf("caller-supplied path %s should never be touched", evilDir)
	}
	// Spoofed task cannot use the lease; owning task can.
	spoofMux := d.runAPIMux(time.Now(), "task-spoof")
	recSpoof := httptest.NewRecorder()
	spoofMux.ServeHTTP(recSpoof, httptest.NewRequest(http.MethodPost, "/go-slot/heartbeat",
		strings.NewReader(fmt.Sprintf(`{"lease_id":%q}`, acq.LeaseID))))
	if recSpoof.Code != http.StatusNotFound {
		t.Fatalf("spoofed task heartbeat = %d, want 404", recSpoof.Code)
	}
}

func TestGoSlotProtocolParallelCrossRunExpiryAndContextLifetime(t *testing.T) {
	slotDir := makeValidGoSlotDir(t)
	d := runAPIDaemon(t)
	d.goSlots = newGoSlotManager(slotDir)
	t.Cleanup(d.closeGoSlots)

	muxA := d.runAPIMux(time.Now(), "task-a")
	muxB := d.runAPIMux(time.Now(), "task-b")

	// Acquire two parallel leases from the same run, cancelling request context immediately.
	ctx1, cancel1 := context.WithCancel(context.Background())
	req1 := httptest.NewRequest(http.MethodPost, "/go-slot/acquire", strings.NewReader(`{}`)).WithContext(ctx1)
	rec1 := httptest.NewRecorder()
	before := time.Now()
	muxA.ServeHTTP(rec1, req1)
	cancel1() // acquire r.Context() ends right after HTTP response
	if rec1.Code != http.StatusOK {
		t.Fatalf("acquire 1 = %d (%s), want 200", rec1.Code, rec1.Body.String())
	}
	var acq1 goSlotAcquireResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &acq1); err != nil {
		t.Fatal(err)
	}
	rawID, err := hex.DecodeString(acq1.LeaseID)
	if err != nil || len(rawID) != 16 {
		t.Fatalf("lease_id %q is not 128-bit hex", acq1.LeaseID)
	}
	exp1, err := time.Parse(time.RFC3339Nano, acq1.ExpiresAt)
	if err != nil {
		t.Fatalf("parse expires_at %q: %v", acq1.ExpiresAt, err)
	}
	ttl := exp1.Sub(before)
	if ttl < 25*time.Second || ttl > 35*time.Second {
		t.Fatalf("default TTL = %v, want ~30s", ttl)
	}

	// Second parallel acquire from same run gets distinct lease_id and distinct slot.
	rec2 := httptest.NewRecorder()
	muxA.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/go-slot/acquire", strings.NewReader(`{}`)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("acquire 2 = %d, want 200", rec2.Code)
	}
	var acq2 goSlotAcquireResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &acq2); err != nil {
		t.Fatal(err)
	}
	if acq2.LeaseID == acq1.LeaseID || acq2.Slot == acq1.Slot {
		t.Fatalf("parallel leases collided: %+v vs %+v", acq1, acq2)
	}

	// Cancelled acquire context did not release lease 1.
	if f, locked := tryHostFlock(t, filepath.Join(slotDir, fmt.Sprintf("slot-%d", acq1.Slot))); locked {
		f.Close()
		t.Fatal("lease 1 lock was released when acquire request context ended")
	}

	// Cross-run heartbeat and release with exact lease_id return 404 and change no lock.
	for _, path := range []string{"/go-slot/heartbeat", "/go-slot/release"} {
		recCross := httptest.NewRecorder()
		muxB.ServeHTTP(recCross, httptest.NewRequest(http.MethodPost, path,
			strings.NewReader(fmt.Sprintf(`{"lease_id":%q}`, acq1.LeaseID))))
		if recCross.Code != http.StatusNotFound {
			t.Fatalf("cross-run %s = %d, want 404", path, recCross.Code)
		}
	}
	// Unknown lease_id returns 404.
	for _, path := range []string{"/go-slot/heartbeat", "/go-slot/release"} {
		recUnk := httptest.NewRecorder()
		muxA.ServeHTTP(recUnk, httptest.NewRequest(http.MethodPost, path,
			strings.NewReader(`{"lease_id":"00000000000000000000000000000000"}`)))
		if recUnk.Code != http.StatusNotFound {
			t.Fatalf("unknown %s = %d, want 404", path, recUnk.Code)
		}
	}

	// Owner heartbeat still succeeds on lease 1.
	recHB := httptest.NewRecorder()
	muxA.ServeHTTP(recHB, httptest.NewRequest(http.MethodPost, "/go-slot/heartbeat",
		strings.NewReader(fmt.Sprintf(`{"lease_id":%q}`, acq1.LeaseID))))
	if recHB.Code != http.StatusOK {
		t.Fatalf("owner heartbeat = %d (%s), want 200", recHB.Code, recHB.Body.String())
	}

	// Release lease 1 twice: both return 204 (idempotent), lease 2 remains held,
	// heartbeat on explicitly released lease returns 404.
	for i := 0; i < 2; i++ {
		recRel := httptest.NewRecorder()
		muxA.ServeHTTP(recRel, httptest.NewRequest(http.MethodPost, "/go-slot/release",
			strings.NewReader(fmt.Sprintf(`{"lease_id":%q}`, acq1.LeaseID))))
		if recRel.Code != http.StatusNoContent {
			t.Fatalf("release attempt %d = %d, want 204", i+1, recRel.Code)
		}
	}
	if f, locked := tryHostFlock(t, filepath.Join(slotDir, fmt.Sprintf("slot-%d", acq2.Slot))); locked {
		f.Close()
		t.Fatal("releasing lease 1 unexpectedly released lease 2")
	}
	recHBAfterRel := httptest.NewRecorder()
	muxA.ServeHTTP(recHBAfterRel, httptest.NewRequest(http.MethodPost, "/go-slot/heartbeat",
		strings.NewReader(fmt.Sprintf(`{"lease_id":%q}`, acq1.LeaseID))))
	if recHBAfterRel.Code != http.StatusNotFound {
		t.Fatalf("heartbeat after release = %d, want 404", recHBAfterRel.Code)
	}

	// Short-TTL expiry test: heartbeat extends TTL, then expiry closes lock fd and heartbeat returns 410.
	shortDir := makeValidGoSlotDir(t)
	dShort := runAPIDaemon(t)
	dShort.goSlots = newGoSlotManager(shortDir)
	dShort.goSlots.ttl = 120 * time.Millisecond
	t.Cleanup(dShort.closeGoSlots)
	muxS := dShort.runAPIMux(time.Now(), "task-short")

	recS := httptest.NewRecorder()
	muxS.ServeHTTP(recS, httptest.NewRequest(http.MethodPost, "/go-slot/acquire", strings.NewReader(`{}`)))
	if recS.Code != http.StatusOK {
		t.Fatalf("short acquire = %d, want 200", recS.Code)
	}
	var acqS goSlotAcquireResponse
	if err := json.Unmarshal(recS.Body.Bytes(), &acqS); err != nil {
		t.Fatal(err)
	}

	time.Sleep(60 * time.Millisecond)
	recSHB := httptest.NewRecorder()
	muxS.ServeHTTP(recSHB, httptest.NewRequest(http.MethodPost, "/go-slot/heartbeat",
		strings.NewReader(fmt.Sprintf(`{"lease_id":%q}`, acqS.LeaseID))))
	if recSHB.Code != http.StatusOK {
		t.Fatalf("short renew heartbeat = %d, want 200", recSHB.Code)
	}
	var hbS goSlotHeartbeatResponse
	if err := json.Unmarshal(recSHB.Body.Bytes(), &hbS); err != nil {
		t.Fatal(err)
	}
	if hbS.ExpiresAt <= acqS.ExpiresAt {
		t.Fatalf("heartbeat did not extend expires_at: before=%s after=%s", acqS.ExpiresAt, hbS.ExpiresAt)
	}

	// Let TTL expire without heartbeating; timer must close the lock fd automatically.
	deadline := time.Now().Add(2 * time.Second)
	var freed bool
	for time.Now().Before(deadline) {
		if f, ok := tryHostFlock(t, filepath.Join(shortDir, fmt.Sprintf("slot-%d", acqS.Slot))); ok {
			f.Close()
			freed = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !freed {
		t.Fatal("expired lease lock fd was not closed automatically")
	}

	recExpHB := httptest.NewRecorder()
	muxS.ServeHTTP(recExpHB, httptest.NewRequest(http.MethodPost, "/go-slot/heartbeat",
		strings.NewReader(fmt.Sprintf(`{"lease_id":%q}`, acqS.LeaseID))))
	if recExpHB.Code != http.StatusGone {
		t.Fatalf("heartbeat on expired lease = %d, want 410", recExpHB.Code)
	}
	// Release on expired lease from same run is still idempotent 204.
	recExpRel := httptest.NewRecorder()
	muxS.ServeHTTP(recExpRel, httptest.NewRequest(http.MethodPost, "/go-slot/release",
		strings.NewReader(fmt.Sprintf(`{"lease_id":%q}`, acqS.LeaseID))))
	if recExpRel.Code != http.StatusNoContent {
		t.Fatalf("release on expired lease = %d, want 204", recExpRel.Code)
	}
}

func TestGoSlotStopAPIAndRunLaunchCloseReleaseLeasesIdempotently(t *testing.T) {
	slotDir := makeValidGoSlotDir(t)
	d := runAPIDaemon(t)
	d.goSlots = newGoSlotManager(slotDir)
	t.Cleanup(d.closeGoSlots)

	apiDir, err := os.MkdirTemp("", "mrd-close-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(apiDir) })
	sock, stop, err := d.startRunAPI(apiDir, "task-close")
	if err != nil {
		t.Fatal(err)
	}
	rl := &runLaunch{stopAPI: stop, apiDir: apiDir}
	client := unixHTTPClient(sock)

	// Acquire 2 leases; release 1 explicitly, leave 1 abandoned.
	resp1, body1 := postJSON(t, client, "/go-slot/acquire", `{}`)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("acquire 1 = %d, want 200", resp1.StatusCode)
	}
	var acq1 goSlotAcquireResponse
	if err := json.Unmarshal(body1, &acq1); err != nil {
		t.Fatal(err)
	}
	resp2, body2 := postJSON(t, client, "/go-slot/acquire", `{}`)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("acquire 2 = %d, want 200", resp2.StatusCode)
	}
	var acq2 goSlotAcquireResponse
	if err := json.Unmarshal(body2, &acq2); err != nil {
		t.Fatal(err)
	}
	respRel, _ := postJSON(t, client, "/go-slot/release", fmt.Sprintf(`{"lease_id":%q}`, acq1.LeaseID))
	if respRel.StatusCode != http.StatusNoContent {
		t.Fatalf("explicit release = %d, want 204", respRel.StatusCode)
	}

	// Close runLaunch twice (idempotent) -> stops requests, releases abandoned lease, removes apiDir.
	rl.Close(quietLog())
	rl.Close(quietLog())

	if _, err := os.Stat(apiDir); !os.IsNotExist(err) {
		t.Fatalf("apiDir still present after runLaunch.Close: %v", err)
	}
	if _, err := client.Post("http://run/go-slot/acquire", "application/json", strings.NewReader(`{}`)); err == nil {
		t.Fatal("request succeeded after runLaunch.Close")
	}
	for i := 0; i < goSlotCount; i++ {
		f, ok := tryHostFlock(t, filepath.Join(slotDir, fmt.Sprintf("slot-%d", i)))
		if !ok {
			t.Fatalf("slot-%d remained locked after runLaunch.Close (abandoned slot=%d)", i, acq2.Slot)
		}
		f.Close()
	}

	// Daemon exit cleanup closes active leases across runs.
	apiDir2, err := os.MkdirTemp("", "mrd-exit-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(apiDir2) })
	sock2, stop2, err := d.startRunAPI(apiDir2, "task-exit")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop2)
	respExit, _ := postJSON(t, unixHTTPClient(sock2), "/go-slot/acquire", `{}`)
	if respExit.StatusCode != http.StatusOK {
		t.Fatalf("acquire before daemon exit = %d, want 200", respExit.StatusCode)
	}
	d.closeGoSlots()
	for i := 0; i < goSlotCount; i++ {
		f, ok := tryHostFlock(t, filepath.Join(slotDir, fmt.Sprintf("slot-%d", i)))
		if !ok {
			t.Fatalf("slot-%d remained locked after daemon closeGoSlots", i)
		}
		f.Close()
	}
}

type slowRepoCache struct {
	recordingRepoCache
	delay time.Duration
}

func (c *slowRepoCache) CreateWorktree(params repocache.WorktreeParams) (*repocache.WorktreeResult, error) {
	time.Sleep(c.delay)
	return c.recordingRepoCache.CreateWorktree(params)
}

func TestRunAPIServerAllowsRepoCheckoutBeyondTwoSeconds(t *testing.T) {
	slotDir := makeValidGoSlotDir(t)
	const workspaceID = "ws-slow"
	const repoURL = "https://github.com/org/repo.git"
	cache := &slowRepoCache{
		recordingRepoCache: recordingRepoCache{lookupPath: "/cache/org/repo.git"},
		delay:              2200 * time.Millisecond,
	}
	workDir := t.TempDir()
	d := newRepoCheckoutTestDaemon(t, workspaceID, repoURL, workDir, cache)
	d.goSlots = newGoSlotManager(slotDir)
	t.Cleanup(d.closeGoSlots)

	// Verify server-wide timeout configuration: ReadHeaderTimeout=1s, IdleTimeout=10s, no ReadTimeout/WriteTimeout.
	srv := d.newRunAPIServer(d.runAPIMux(time.Now(), "task-1"))
	if srv.ReadHeaderTimeout != time.Second || srv.IdleTimeout != 10*time.Second || srv.ReadTimeout != 0 || srv.WriteTimeout != 0 {
		t.Fatalf("runAPI server timeouts = (ReadHeader=%v Idle=%v Read=%v Write=%v), want (1s, 10s, 0, 0)",
			srv.ReadHeaderTimeout, srv.IdleTimeout, srv.ReadTimeout, srv.WriteTimeout)
	}

	apiDir, err := os.MkdirTemp("", "rapi-slow-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(apiDir) })
	sock, stop, err := d.startRunAPI(apiDir, "task-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)

	// Reuse ONE keep-alive client: call /go-slot/acquire + /go-slot/release first,
	// then call /repo/checkout (>2s) to ensure per-route deadlines do not leak onto the connection.
	client := unixHTTPClient(sock)
	respAcq, bodyAcq := postJSON(t, client, "/go-slot/acquire", `{}`)
	if respAcq.StatusCode != http.StatusOK {
		t.Fatalf("acquire = %d (%s), want 200", respAcq.StatusCode, bodyAcq)
	}
	var acq goSlotAcquireResponse
	if err := json.Unmarshal(bodyAcq, &acq); err != nil {
		t.Fatal(err)
	}
	respRel, _ := postJSON(t, client, "/go-slot/release", fmt.Sprintf(`{"lease_id":%q}`, acq.LeaseID))
	if respRel.StatusCode != http.StatusNoContent {
		t.Fatalf("release = %d, want 204", respRel.StatusCode)
	}

	start := time.Now()
	body := fmt.Sprintf(`{"url":%q,"workspace_id":%q,"workdir":%q,"task_id":"task-1"}`, repoURL, workspaceID, workDir)
	req, err := http.NewRequest(http.MethodPost, "http://run/repo/checkout", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer mat_repo_checkout_test")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("slow /repo/checkout failed: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	elapsed := time.Since(start)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("slow /repo/checkout = %d (%s), want 200", resp.StatusCode, respBody)
	}
	if elapsed < 2*time.Second {
		t.Fatalf("slow /repo/checkout elapsed %v, expected >2s", elapsed)
	}
}

func TestGoSlotPerRouteReadDeadlineEnforced(t *testing.T) {
	slotDir := makeValidGoSlotDir(t)
	d := runAPIDaemon(t)
	d.goSlots = newGoSlotManager(slotDir)
	d.goSlots.handlerTimeout = 200 * time.Millisecond
	t.Cleanup(d.closeGoSlots)

	apiDir, err := os.MkdirTemp("", "rapi-ddl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(apiDir) })
	sock, stop, err := d.startRunAPI(apiDir, "task-ddl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)

	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if defaultGoSlotHandlerTimeout != 2*time.Second {
		t.Fatalf("defaultGoSlotHandlerTimeout = %v, want 2s", defaultGoSlotHandlerTimeout)
	}
	// Send headers promising 32 bytes of body, then stall without sending the body.
	rawReq := "POST /go-slot/acquire HTTP/1.1\r\nHost: run\r\nConnection: close\r\nContent-Length: 32\r\n\r\n"
	start := time.Now()
	if _, err := conn.Write([]byte(rawReq)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, conn)
	elapsed := time.Since(start)
	out := buf.String()
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("stalled /go-slot/acquire did not time out promptly (%v): %s", elapsed, out)
	}
	if !strings.Contains(out, "408") {
		t.Fatalf("stalled /go-slot/acquire response = %q, want 408 Request Timeout", out)
	}
	for i := 0; i < goSlotCount; i++ {
		f, ok := tryHostFlock(t, filepath.Join(slotDir, fmt.Sprintf("slot-%d", i)))
		if !ok {
			t.Fatalf("slot-%d locked after stalled request timed out", i)
		}
		f.Close()
	}
}

func TestGoSlotSandboxWithEgressProxyAndDaemonSocket(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("sandbox integration test is Linux-only")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	l := &sandbox.Launcher{Mode: sandbox.ModeOn, BridgeExe: exe, Logger: quietLog()}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := l.SelfCheck(ctx); err != nil {
		t.Skipf("host cannot run sandbox: %v", err)
	}

	slotDir := makeValidGoSlotDir(t)
	d := runAPIDaemon(t)
	d.goSlots = newGoSlotManager(slotDir)
	t.Cleanup(d.closeGoSlots)

	apiDir, err := os.MkdirTemp("", "mrd-sbx-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(apiDir) })
	daemonSock, stopAPI, err := d.startRunAPI(apiDir, "task-sbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stopAPI)

	eg, err := startRunEgress(sandbox.ModeOn, []string{"example.test"}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eg.Close)

	root := t.TempDir()
	work := filepath.Join(root, "work")
	tmp := filepath.Join(root, "tmp")
	home := filepath.Join(root, "home")
	for _, dir := range []string{work, tmp, home} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Verify HTTP_PROXY/http_proxy point to 127.0.0.1:3128 inside the sandbox,
	// while direct loopback reaches /go-slot/acquire, /heartbeat, /release and /shutdown stays 404.
	pyScript := `
import http.client, json, os, sys
assert os.environ.get("HTTP_PROXY") == "http://127.0.0.1:3128", os.environ.get("HTTP_PROXY")
assert os.environ.get("http_proxy") == "http://127.0.0.1:3128", os.environ.get("http_proxy")
port = int(os.environ["MULTICA_DAEMON_PORT"])
def req(method, path, body=None):
    c = http.client.HTTPConnection("127.0.0.1", port, timeout=2.0)
    raw = json.dumps(body).encode() if body is not None else None
    hdrs = {"Content-Type": "application/json"} if raw is not None else {}
    c.request(method, path, body=raw, headers=hdrs)
    r = c.getresponse()
    data = r.read()
    c.close()
    return r.status, data
st, data = req("POST", "/go-slot/acquire", {})
assert st == 200, (st, data)
acq = json.loads(data)
assert acq["lease_id"] and 0 <= acq["slot"] < 3 and acq["expires_at"], acq
st, data = req("POST", "/go-slot/heartbeat", {"lease_id": acq["lease_id"]})
assert st == 200, (st, data)
st, _ = req("POST", "/shutdown", {})
assert st == 404, st
st, _ = req("POST", "/go-slot/release", {"lease_id": acq["lease_id"]})
assert st == 204, st
print("SANDBOX_GO_SLOT_OK", acq["slot"])
`
	cmd := exec.Command("python3", "-c", pyScript)
	spec := sandbox.Spec{
		WorkDir:      work,
		TempDir:      tmp,
		Home:         home,
		EgressSocket: eg.Socket,
		DaemonSocket: daemonSock,
		DaemonPort:   "19514",
		Env:          []string{"PATH=/usr/bin:/bin", "HOME=" + home, "TMPDIR=" + tmp},
	}
	run, err := l.Wrap(cmd, spec)
	if err != nil {
		t.Fatalf("sandbox Wrap: %v", err)
	}
	defer run.Close()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sandbox command failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "SANDBOX_GO_SLOT_OK") {
		t.Fatalf("unexpected sandbox output:\n%s", out)
	}
	// After release inside sandbox, all 3 host slot files must be unlocked.
	for i := 0; i < goSlotCount; i++ {
		f, ok := tryHostFlock(t, filepath.Join(slotDir, fmt.Sprintf("slot-%d", i)))
		if !ok {
			t.Fatalf("slot-%d still locked after sandbox release", i)
		}
		f.Close()
	}
}
