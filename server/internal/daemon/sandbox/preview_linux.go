//go:build linux

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	previewMaxRelays = 64
	previewMaxRights = 253 // Linux SCM_MAX_FD.
	previewUpstream  = "127.0.0.1"
	previewMsgLen    = 8
	previewRequest   = "MCPRV1\x00\x00"
)

var ErrClosed = errors.New("sandbox: preview run closed")

var previewReplies = map[byte]string{1: "UPSTREAM_OK", 2: "UPSTREAM_REFUSED", 3: "BUSY"}

type previewInputs struct {
	declared, isolated  bool
	kind, repositoryURL string
	blockStart, port    int
}

type previewProfile struct{ inputs previewInputs }

func newPreviewProfile(p previewInputs) (previewProfile, error) {
	if !p.declared {
		return previewProfile{}, errors.New("local-only: serving profile not declared")
	}
	if !p.isolated {
		return previewProfile{}, errors.New("local-only: serving profile not isolated")
	}
	if p.kind != "http" {
		return previewProfile{}, errors.New("local-only: requires declared HTTP profile")
	}
	if p.repositoryURL != "" {
		return previewProfile{}, errors.New("local-only: repository URL is not a target")
	}
	if p.blockStart < 41000 || p.blockStart > 48990 || p.port < p.blockStart || p.port >= p.blockStart+10 {
		return previewProfile{}, errors.New("local-only: preview port outside allocated block")
	}
	return previewProfile{inputs: p}, nil
}

// WrapPreview gives the sandbox helper one launcher-owned control endpoint.
// Each consumer connection is passed over it with SCM_RIGHTS; no path is used.
func (l *Launcher) WrapPreview(cmd *exec.Cmd, spec Spec, profile previewProfile) (*Run, error) {
	if l.Mode != ModeOn {
		return nil, errors.New("preview requires sandbox mode on")
	}
	if err := checkWrap(cmd, spec); err != nil {
		return nil, err
	}
	if _, err := newPreviewProfile(profile.inputs); err != nil {
		return nil, err
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("preview control socketpair: %w", err)
	}
	parent := os.NewFile(uintptr(fds[0]), "preview-control")
	helper := os.NewFile(uintptr(fds[1]), "preview-helper-control")
	if err := unix.SetNonblock(fds[0], true); err != nil {
		parent.Close()
		helper.Close()
		return nil, err
	}
	spec.previewPort = profile.inputs.port
	run, err := l.Wrap(cmd, spec)
	if err != nil {
		parent.Close()
		helper.Close()
		return nil, err
	}
	cmd.ExtraFiles = append(cmd.ExtraFiles, helper)
	run.previewControl, run.previewChild = parent, helper
	run.previewActive = make(map[net.Conn]struct{})
	return run, nil
}

func (r *Run) DialPreview(ctx context.Context) (net.Conn, error) {
	r.previewDialMu.Lock()
	defer r.previewDialMu.Unlock()
	r.previewMu.Lock()
	if r.previewClosed || r.previewControl == nil {
		r.previewMu.Unlock()
		return nil, ErrClosed
	}
	controlFD := int(r.previewControl.Fd())
	r.previewMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	connFDs, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	clientFile := os.NewFile(uintptr(connFDs[0]), "preview-client")
	helperFD := connFDs[1]
	defer unix.Close(helperFD)
	if err := sendPreviewRequest(ctx, controlFD, helperFD); err != nil {
		clientFile.Close()
		return nil, err
	}
	code, err := receivePreviewReply(ctx, controlFD)
	if err != nil {
		clientFile.Close()
		return nil, err
	}
	if code != 1 {
		clientFile.Close()
		return nil, errors.New(previewReplies[code])
	}
	conn, err := net.FileConn(clientFile)
	clientFile.Close()
	if err != nil {
		return nil, err
	}
	tracked := &previewTrackedConn{Conn: conn, run: r}
	r.previewMu.Lock()
	if r.previewClosed {
		r.previewMu.Unlock()
		conn.Close()
		return nil, ErrClosed
	}
	r.previewActive[tracked] = struct{}{}
	r.previewMu.Unlock()
	return tracked, nil
}

type previewTrackedConn struct {
	net.Conn
	run  *Run
	once sync.Once
}

func (c *previewTrackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		c.run.previewMu.Lock()
		delete(c.run.previewActive, c)
		c.run.previewMu.Unlock()
	})
	return err
}

func (r *Run) closePreview() {
	r.previewMu.Lock()
	r.previewClosed = true
	control, child := r.previewControl, r.previewChild
	r.previewControl, r.previewChild = nil, nil
	active := make([]net.Conn, 0, len(r.previewActive))
	for c := range r.previewActive {
		active = append(active, c)
	}
	r.previewActive = nil
	r.previewMu.Unlock()
	if control != nil {
		// Wake a DialPreview waiting for a broker reply before waiting for its
		// serialization lock. Keep the descriptor open until that call exits.
		_ = unix.Shutdown(int(control.Fd()), unix.SHUT_RDWR)
	}
	r.previewDialMu.Lock()
	defer r.previewDialMu.Unlock()
	if control != nil {
		_ = control.Close()
	}
	if child != nil {
		_ = child.Close()
	}
	for _, c := range active {
		_ = c.Close()
	}
}

func sendPreviewRequest(ctx context.Context, fd, relayFD int) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := unix.SendmsgN(fd, []byte(previewRequest), unix.UnixRights(relayFD), nil, unix.MSG_NOSIGNAL)
		if err == nil {
			if n != previewMsgLen {
				return errors.New("sandbox: short preview control message")
			}
			return nil
		}
		if err != unix.EAGAIN && err != unix.EWOULDBLOCK && err != unix.EINTR {
			return err
		}
		if err := waitPreviewFD(ctx, fd, unix.POLLOUT); err != nil {
			return err
		}
	}
}

func receivePreviewReply(ctx context.Context, fd int) (byte, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := waitPreviewFD(ctx, fd, unix.POLLIN); err != nil {
			return 0, err
		}
		buf := make([]byte, previewMsgLen)
		oob := make([]byte, unix.CmsgSpace(4*4))
		n, oobn, flags, _, err := unix.Recvmsg(fd, buf, oob, unix.MSG_CMSG_CLOEXEC|unix.MSG_DONTWAIT)
		if err == unix.EAGAIN || err == unix.EWOULDBLOCK || err == unix.EINTR {
			continue
		}
		if err != nil {
			return 0, err
		}
		if n != previewMsgLen || oobn != 0 || flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 || string(buf[:4]) != "MCPR" || buf[4] != 1 || buf[5] != 0 || buf[6] != 0 || buf[7] < 1 || buf[7] > 3 {
			return 0, errors.New("sandbox: invalid preview broker reply")
		}
		return buf[7], nil
	}
}

func waitPreviewFD(ctx context.Context, fd int, event int16) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: event | unix.POLLERR | unix.POLLHUP}}
		n, err := unix.Poll(fds, 100)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLHUP) != 0 && fds[0].Revents&event == 0 {
			return ErrClosed
		}
		if fds[0].Revents&event != 0 {
			return nil
		}
	}
}

func protectPreviewHelper() error { return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) }

func validPreviewControl(fd int) bool {
	typ, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil || typ != unix.SOCK_SEQPACKET {
		return false
	}
	domain, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DOMAIN)
	if err != nil || domain != unix.AF_UNIX {
		return false
	}
	if _, err := unix.Getpeername(fd); err != nil {
		return false
	}
	accepting, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN)
	return err == nil && accepting == 0
}

func servePreviewBroker(fd, port int) {
	var mu sync.Mutex
	active := make(map[net.Conn]net.Conn)
	var relays sync.WaitGroup
	defer unix.Close(fd)
	defer func() {
		mu.Lock()
		clients := make([]net.Conn, 0, len(active))
		upstreams := make([]net.Conn, 0, len(active))
		for client, upstream := range active {
			clients = append(clients, client)
			upstreams = append(upstreams, upstream)
		}
		mu.Unlock()
		for _, conn := range clients {
			_ = conn.Close()
		}
		for _, conn := range upstreams {
			_ = conn.Close()
		}
		relays.Wait()
	}()
	for {
		buf := make([]byte, previewMsgLen)
		oob := make([]byte, unix.CmsgSpace(previewMaxRights*4))
		n, oobn, flags, _, err := unix.Recvmsg(fd, buf, oob, unix.MSG_CMSG_CLOEXEC)
		if err != nil {
			return
		}
		if n == 0 && oobn == 0 {
			return
		}
		rights, valid := previewRights(oob[:oobn])
		ok := n == previewMsgLen && string(buf) == previewRequest && flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) == 0 && valid && len(rights) == 1
		if !ok {
			closePreviewRights(rights)
			continue
		}
		relayFD := rights[0]
		if !validPreviewStream(relayFD) {
			unix.Close(relayFD)
			continue
		}
		mu.Lock()
		if len(active) >= previewMaxRelays {
			mu.Unlock()
			unix.Close(relayFD)
			writePreviewReply(fd, 3)
			continue
		}
		mu.Unlock()
		upstream, err := net.DialTimeout("tcp4", net.JoinHostPort(previewUpstream, strconv.Itoa(port)), time.Second)
		if err != nil {
			unix.Close(relayFD)
			writePreviewReply(fd, 2)
			continue
		}
		file := os.NewFile(uintptr(relayFD), "preview-relay")
		client, err := net.FileConn(file)
		file.Close()
		if err != nil {
			upstream.Close()
			continue
		}
		mu.Lock()
		active[client] = upstream
		mu.Unlock()
		if err := writePreviewReply(fd, 1); err != nil {
			client.Close()
			upstream.Close()
			mu.Lock()
			delete(active, client)
			mu.Unlock()
			return
		}
		relays.Add(1)
		go func(client, upstream net.Conn) {
			defer func() {
				client.Close()
				upstream.Close()
				mu.Lock()
				delete(active, client)
				mu.Unlock()
				relays.Done()
			}()
			relayPreviewPair(client, upstream)
		}(client, upstream)
	}
}

func previewRights(oob []byte) ([]int, bool) {
	msgs, err := unix.ParseSocketControlMessage(oob)
	var rights []int
	valid := err == nil && len(msgs) == 1 && msgs[0].Header.Level == unix.SOL_SOCKET && msgs[0].Header.Type == unix.SCM_RIGHTS
	for _, msg := range msgs {
		if msg.Header.Level == unix.SOL_SOCKET && msg.Header.Type == unix.SCM_RIGHTS {
			fds, e := unix.ParseUnixRights(&msg)
			if e != nil {
				valid = false
				continue
			}
			rights = append(rights, fds...)
		} else {
			valid = false
		}
	}
	return rights, valid
}

func closePreviewRights(fds []int) {
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
}

func validPreviewStream(fd int) bool {
	typ, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil || typ != unix.SOCK_STREAM {
		return false
	}
	domain, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DOMAIN)
	if err != nil || domain != unix.AF_UNIX {
		return false
	}
	local, err := unix.Getsockname(fd)
	if err != nil {
		return false
	}
	if _, ok := local.(*unix.SockaddrUnix); !ok {
		return false
	}
	peer, err := unix.Getpeername(fd)
	if err != nil {
		return false
	}
	_, ok := peer.(*unix.SockaddrUnix)
	return ok
}

func writePreviewReply(fd int, code byte) error {
	msg := []byte{'M', 'C', 'P', 'R', 1, 0, 0, code}
	for {
		n, err := unix.SendmsgN(fd, msg, nil, nil, unix.MSG_NOSIGNAL)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n != previewMsgLen {
			return errors.New("sandbox: short preview broker reply")
		}
		return nil
	}
}

func relayPreviewPair(client, upstream net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	copyHalf := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if c, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = c.CloseWrite()
		}
	}
	go copyHalf(upstream, client)
	go copyHalf(client, upstream)
	wg.Wait()
}
