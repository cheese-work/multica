//go:build linux

package sandbox

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestPreviewCandidateDialPreviewUsesLauncherBroker(t *testing.T) {
	l := bridgeLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
	profile, err := newPreviewProfile(previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: 41567})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bridgeMount, "__preview-fixture")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	run, err := l.WrapPreview(cmd, Spec{WorkDir: ly.work, Home: ly.home, TempDir: ly.tmp, NoDaemonAPI: true}, profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		run.Started()
		t.Fatal(err)
	}
	run.Started()
	defer func() {
		_ = run.Kill()
		_ = cmd.Wait()
		_ = run.Close()
	}()
	client := http.Client{
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return run.DialPreview(ctx)
		}},
		Timeout: time.Second,
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		resp, err := client.Get("http://fixture/ready")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(body) == "fixture-ready" {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("DialPreview did not reach the fixture through the launcher broker")
}

type previewBrokerHarness struct {
	control   *os.File
	upstream  net.Listener
	accepted  chan net.Conn
	brokerEnd chan struct{}
	once      sync.Once
}

func startPreviewBrokerHarness(t *testing.T) *previewBrokerHarness {
	t.Helper()
	upstream, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		upstream.Close()
		t.Fatal(err)
	}
	h := &previewBrokerHarness{
		control:   os.NewFile(uintptr(fds[0]), "preview-test-control"),
		upstream:  upstream,
		accepted:  make(chan net.Conn, previewMaxRelays+8),
		brokerEnd: make(chan struct{}),
	}
	port := upstream.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := upstream.Accept()
			if err != nil {
				return
			}
			h.accepted <- c
		}
	}()
	go func() {
		servePreviewBroker(fds[1], port)
		close(h.brokerEnd)
	}()
	t.Cleanup(func() { h.close(t) })
	return h
}

func (h *previewBrokerHarness) close(t *testing.T) {
	t.Helper()
	h.once.Do(func() {
		_ = unix.Shutdown(int(h.control.Fd()), unix.SHUT_RDWR)
		_ = h.control.Close()
		select {
		case <-h.brokerEnd:
		case <-time.After(2 * time.Second):
			t.Error("preview broker did not stop within 2 seconds")
		}
		_ = h.upstream.Close()
		for {
			select {
			case c := <-h.accepted:
				_ = c.Close()
			default:
				return
			}
		}
	})
}

func previewTestStreamPair(t *testing.T) (net.Conn, int) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(fds[0]), "preview-test-client")
	client, err := net.FileConn(file)
	_ = file.Close()
	if err != nil {
		_ = unix.Close(fds[1])
		t.Fatal(err)
	}
	return client, fds[1]
}

func previewTestSend(t *testing.T, control *os.File, data []byte, fds ...int) {
	t.Helper()
	var oob []byte
	if len(fds) != 0 {
		oob = unix.UnixRights(fds...)
	}
	_, err := unix.SendmsgN(int(control.Fd()), data, oob, nil, unix.MSG_NOSIGNAL)
	if err != nil {
		t.Fatal(err)
	}
}

func previewTestReply(t *testing.T, control *os.File) byte {
	t.Helper()
	data := make([]byte, previewMsgLen)
	n, oobn, flags, _, err := unix.Recvmsg(int(control.Fd()), data, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n != previewMsgLen || oobn != 0 || flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 || !strings.HasPrefix(string(data), "MCPR\x01\x00\x00") {
		t.Fatalf("invalid preview test reply %q, n=%d oob=%d flags=%#x", data, n, oobn, flags)
	}
	return data[7]
}

func previewTestPipe(t *testing.T) (reader, writer int) {
	t.Helper()
	fds := make([]int, 2)
	if err := unix.Pipe2(fds, unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		t.Fatal(err)
	}
	return fds[0], fds[1]
}

func previewTestPipeEOF(t *testing.T, fd int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN | unix.POLLHUP}}
		_, err := unix.Poll(fds, 50)
		if err != nil && err != unix.EINTR {
			t.Fatal(err)
		}
		if fds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0 {
			var b [1]byte
			n, err := unix.Read(fd, b[:])
			if n == 0 && err == nil {
				return
			}
			if err != nil && err != unix.EAGAIN && err != unix.EINTR {
				t.Fatal(err)
			}
		}
	}
	t.Fatal("received pipe descriptor was not closed")
}

func previewTestFDCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestPreviewBrokerRejectsMalformedMessagesAndClosesRights(t *testing.T) {
	h := startPreviewBrokerHarness(t)
	// Warm procfs reads before taking the descriptor baseline.
	_ = previewTestFDCount(t)
	before := previewTestFDCount(t)
	previewTestSend(t, h.control, []byte(previewRequest)) // no descriptor

	readers := make([]int, 0, 6)
	writers := make([]int, 0, 6)
	for i := 0; i < 2; i++ { // exactly two descriptors is invalid
		r, w := previewTestPipe(t)
		readers, writers = append(readers, r), append(writers, w)
	}
	previewTestSend(t, h.control, []byte(previewRequest), writers[0], writers[1])
	for _, w := range writers[:2] {
		_ = unix.Close(w)
	}
	for _, r := range readers[:2] {
		previewTestPipeEOF(t, r)
		_ = unix.Close(r)
	}

	file, err := os.CreateTemp(t.TempDir(), "preview-forged-file-")
	if err != nil {
		t.Fatal(err)
	}
	previewTestSend(t, h.control, []byte(previewRequest), int(file.Fd()))
	_ = file.Close()

	dgram, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	previewTestSend(t, h.control, []byte(previewRequest), dgram[0])
	_ = unix.Close(dgram[0])
	_ = unix.Close(dgram[1])

	inetFD, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	previewTestSend(t, h.control, []byte(previewRequest), inetFD)
	_ = unix.Close(inetFD)
	barrierReader, barrierWriter := previewTestPipe(t)
	previewTestSend(t, h.control, []byte(previewRequest), barrierWriter)
	_ = unix.Close(barrierWriter)
	previewTestPipeEOF(t, barrierReader)
	_ = unix.Close(barrierReader)
	if after := previewTestFDCount(t); after != before {
		t.Fatalf("forged descriptors leaked: fd count before=%d after=%d", before, after)
	}

	longReader, longWriter := previewTestPipe(t)
	previewTestSend(t, h.control, append([]byte(previewRequest), 'x'), longWriter)
	_ = unix.Close(longWriter)
	previewTestPipeEOF(t, longReader)
	_ = unix.Close(longReader)

	// Three rights exceed the helper's former small control buffer. Each copy
	// must still be closed, and the request must not create an upstream dial.
	var truncReaders, truncWriters []int
	for i := 0; i < 3; i++ {
		r, w := previewTestPipe(t)
		truncReaders, truncWriters = append(truncReaders, r), append(truncWriters, w)
	}
	previewTestSend(t, h.control, []byte(previewRequest), truncWriters...)
	for _, w := range truncWriters {
		_ = unix.Close(w)
	}
	for _, r := range truncReaders {
		previewTestPipeEOF(t, r)
		_ = unix.Close(r)
	}

	client, helperFD := previewTestStreamPair(t)
	previewTestSend(t, h.control, []byte(previewRequest), helperFD)
	_ = unix.Close(helperFD)
	if code := previewTestReply(t, h.control); code != 1 {
		t.Fatalf("valid request reply = %d, want UPSTREAM_OK", code)
	}
	select {
	case upstream := <-h.accepted:
		_ = upstream.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("valid request did not dial the configured upstream")
	}
	_ = client.Close()
	select {
	case extra := <-h.accepted:
		_ = extra.Close()
		t.Fatal("malformed request dialed the upstream")
	default:
	}
}

func TestPreviewBrokerCapsRelaysAndClosesThemOnControlLoss(t *testing.T) {
	h := startPreviewBrokerHarness(t)
	clients := make([]net.Conn, 0, previewMaxRelays)
	upstreams := make([]net.Conn, 0, previewMaxRelays)
	for i := 0; i < previewMaxRelays; i++ {
		client, helperFD := previewTestStreamPair(t)
		previewTestSend(t, h.control, []byte(previewRequest), helperFD)
		_ = unix.Close(helperFD)
		if code := previewTestReply(t, h.control); code != 1 {
			t.Fatalf("relay %d reply = %d, want UPSTREAM_OK", i, code)
		}
		select {
		case upstream := <-h.accepted:
			upstreams = append(upstreams, upstream)
			clients = append(clients, client)
		case <-time.After(2 * time.Second):
			t.Fatalf("upstream did not accept relay %d", i)
		}
	}

	busyClient, busyFD := previewTestStreamPair(t)
	previewTestSend(t, h.control, []byte(previewRequest), busyFD)
	_ = unix.Close(busyFD)
	if code := previewTestReply(t, h.control); code != 3 {
		t.Fatalf("relay above cap reply = %d, want BUSY", code)
	}
	_ = busyClient.Close()

	started := time.Now()
	_ = unix.Shutdown(int(h.control.Fd()), unix.SHUT_RDWR)
	_ = h.control.Close()
	select {
	case <-h.brokerEnd:
	case <-time.After(2 * time.Second):
		t.Fatal("broker did not close active relays on control loss")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("relay cleanup took %s, over 2 seconds", elapsed)
	}
	for i, client := range clients {
		_ = client.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		var b [1]byte
		if _, err := client.Read(b[:]); !errors.Is(err, io.EOF) {
			t.Fatalf("client %d remained open after broker shutdown", i)
		}
		_ = client.Close()
	}
	for _, upstream := range upstreams {
		_ = upstream.Close()
	}
}

func TestPreviewCandidateRunCloseClosesActiveRelay(t *testing.T) {
	l := bridgeLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
	profile, err := newPreviewProfile(previewInputs{declared: true, isolated: true, kind: "http", blockStart: 41560, port: 41567})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bridgeMount, "__preview-fixture")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	run, err := l.WrapPreview(cmd, Spec{WorkDir: ly.work, Home: ly.home, TempDir: ly.tmp, NoDaemonAPI: true}, profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		run.Started()
		_ = run.Close()
		t.Fatal(err)
	}
	run.Started()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waited := false
	closed := false
	defer func() {
		if !waited {
			_ = run.Kill()
			<-done
		}
		if !closed {
			_ = run.Close()
		}
	}()

	var active net.Conn
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		active, err = run.DialPreview(context.Background())
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("could not establish preview relay: %v", err)
	}
	started := time.Now()
	if err := run.Close(); err != nil {
		t.Fatal(err)
	}
	closed = true
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("Run.Close took %s with an active relay", elapsed)
	}
	_ = active.SetReadDeadline(time.Now().Add(2 * time.Second))
	var b [1]byte
	if _, err := active.Read(b[:]); err == nil {
		t.Fatal("active preview connection remained open after Run.Close")
	}
	_ = active.Close()
	if _, err := run.DialPreview(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("DialPreview after Run.Close = %v, want ErrClosed", err)
	}
	<-done
	waited = true
}
