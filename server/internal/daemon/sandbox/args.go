package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Spec describes one sandboxed run. The three writable directories and the
// ReadOnly paths are bound at their own absolute paths; nothing else from the
// host is mounted except the fixed system allowlist below.
type Spec struct {
	WorkDir         string   // read-write, becomes the working directory
	TempDir         string   // read-write, TMPDIR
	Home            string   // read-write, per-run HOME
	CodexHome       string   // read-write, per-run CODEX_HOME when separate from Home
	ClaudeConfigDir string   // read-write, managed Claude config when separate from other writable dirs
	ReadOnly        []string // extra read-only binds: toolchains, repo cache objects dir
	// Env is the complete environment of the command. Nothing is inherited.
	// HOME and TMPDIR are always set from Home and TempDir.
	Env  []string
	Argv []string
	// EgressSocket is the host Unix socket of the egress proxy. When set, the
	// run gets a loopback forwarder to it and proxy variables (see bridge.go).
	EgressSocket string
	// BrokerSocket is the host Unix socket of the run's push/read broker. Its
	// directory is bound read-only at brokerDir and MULTICA_BROKER_SOCKET names
	// the socket there, overriding any value in Env.
	BrokerSocket string
	// CredentialSocket is the host Unix socket of the per-task model gateway.
	// The bridge exposes it only on loopback inside the run namespace.
	CredentialSocket string
	// DaemonSocket is the host Unix socket of the run's restricted daemon API
	// (/repo/checkout and /health). DaemonPort is the loopback port the run's
	// MULTICA_DAEMON_PORT names; the bridge forwards it to the socket.
	DaemonSocket string
	DaemonPort   string
	// NoDaemonAPI opts out of the daemon API forward: output-only runs and the
	// self-check. Without it, an enforcement-on launch needs DaemonSocket.
	NoDaemonAPI bool

	chdir string // working directory inside WorkDir; Wrap sets it from cmd.Dir
}

var (
	// systemBinds are mounted read-only when present on the host.
	systemBinds = []string{"/bin", "/sbin", "/lib", "/lib32", "/lib64"}
	// etcEntries is the filtered /etc: no resolver config, no credentials.
	etcEntries = []string{
		"/etc/alternatives", "/etc/ca-certificates", "/etc/group", "/etc/hosts", "/etc/ld.so.cache",
		"/etc/localtime", "/etc/nsswitch.conf", "/etc/os-release", "/etc/passwd", "/etc/ssl",
	}
	envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// DefaultDeny lists host paths that must never be the source of, or sit
// inside or beneath, a bind mount. It guards callers that build ReadOnly
// lists; the sandbox itself is safe because it mounts only what a Spec names.
func DefaultDeny() []string {
	deny := []string{"/var/run/docker.sock", "/run/docker.sock"}
	// The credential journal (its entries and journal.key) is daemon-private.
	// Denying the base covers every profile's root beneath it.
	if base := CredJournalBase(); base != "" {
		deny = append(deny, base)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, rel := range []string{".ssh", ".config/gh", ".config/github-apps", ".claude", ".codex"} {
			deny = append(deny, filepath.Join(home, rel))
		}
	}
	return deny
}

// CredJournalBase is the directory that holds one credential journal root per
// daemon profile: $XDG_STATE_HOME/multica/cred-journal, or
// ~/.local/state/multica/cred-journal. It is empty when neither a state home
// nor a user home is known.
func CredJournalBase() string {
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" || !filepath.IsAbs(state) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "multica", "cred-journal")
}

// bind is one host path mounted at dest, or at its own path when dest is empty.
type bind struct {
	path string
	dest string
	ro   bool
}

func (b bind) target() string {
	if b.dest != "" {
		return b.dest
	}
	return b.path
}

// binds lists the spec's mounts in argument order. bridgeExe is the helper
// binary mounted when the spec has an egress socket.
func (s Spec) binds(bridgeExe string) []bind {
	bs := []bind{{path: s.WorkDir}, {path: s.Home}, {path: s.TempDir}}
	for _, p := range []string{s.CodexHome, s.ClaudeConfigDir} {
		if p != "" && !within(p, s.WorkDir) && !within(p, s.Home) && !within(p, s.TempDir) {
			bs = append(bs, bind{path: p})
		}
	}
	for _, p := range s.ReadOnly {
		bs = append(bs, bind{path: p, ro: true})
	}
	if s.EgressSocket != "" {
		bs = append(bs,
			bind{path: filepath.Dir(s.EgressSocket), dest: egressDir, ro: true},
			bind{path: bridgeExe, dest: bridgeMount, ro: true})
	}
	if s.DaemonSocket != "" {
		bs = append(bs, bind{path: filepath.Dir(s.DaemonSocket), dest: daemonDir, ro: true})
		if s.EgressSocket == "" {
			bs = append(bs, bind{path: bridgeExe, dest: bridgeMount, ro: true})
		}
	}
	if s.BrokerSocket != "" {
		bs = append(bs, bind{path: filepath.Dir(s.BrokerSocket), dest: brokerDir, ro: true})
	}
	if s.CredentialSocket != "" {
		bs = append(bs, bind{path: filepath.Dir(s.CredentialSocket), dest: credentialDir, ro: true})
	}
	return bs
}

// Args returns the bwrap argument vector for spec, ending with "-- argv...".
// Environment values never appear in it: they travel in the process
// environment (see environ), not on a world-readable command line.
// Mounts name their sources by path; a launched run uses pinned descriptors
// instead (see pinned).
func (l *Launcher) Args(spec Spec) ([]string, error) {
	if err := l.validate(spec); err != nil {
		return nil, err
	}
	return spec.args(nil, l.bridgeExe()), nil
}

// args builds the argument vector. With pins, mount i names descriptor 3+i
// (exec.Cmd.ExtraFiles order) instead of a host path.
func (s Spec) args(pins []*os.File, bridgeExe string) []string {
	args := []string{
		"--unshare-user", "--unshare-pid", "--unshare-net", "--unshare-ipc", "--unshare-uts", "--unshare-cgroup",
		"--die-with-parent", "--new-session",
		"--ro-bind", "/usr", "/usr",
	}
	for _, p := range append(append([]string{}, systemBinds...), etcEntries...) {
		args = append(args, "--ro-bind-try", p, p)
	}
	args = append(args, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp")
	for i, b := range s.binds(bridgeExe) {
		flag, src := "--bind", b.path
		if b.ro {
			flag = "--ro-bind"
		}
		if pins != nil {
			flag, src = flag+"-fd", strconv.Itoa(3+i)
		}
		args = append(args, flag, src, b.target())
	}
	chdir := s.WorkDir
	if s.chdir != "" {
		chdir = s.chdir
	}
	args = append(args, "--chdir", chdir, "--")
	return append(args, s.command()...)
}

// environ is the exact environment handed to bwrap and, through it, to the
// command. A non-nil empty slice means "empty", never "inherit".
func (s Spec) environ() []string {
	env := make([]string, 0, len(s.Env)+8)
	stripNoProxy := s.EgressSocket != "" || s.CredentialSocket != ""
	for _, kv := range s.Env {
		if s.EgressSocket != "" && isProxyVar(kv) {
			continue
		}
		if stripNoProxy && isNoProxyVar(kv) {
			continue
		}
		if s.BrokerSocket != "" && strings.HasPrefix(kv, "MULTICA_BROKER_SOCKET=") {
			continue
		}
		if s.DaemonSocket != "" && strings.HasPrefix(kv, "MULTICA_DAEMON_PORT=") {
			continue
		}
		if s.CredentialSocket != "" && (strings.HasPrefix(kv, "MULTICA_CREDENTIAL_GATEWAY_SOCKET=") || strings.HasPrefix(kv, "ANTHROPIC_BASE_URL=") || strings.HasPrefix(kv, "OPENAI_BASE_URL=")) {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "HOME="+s.Home, "TMPDIR="+s.TempDir)
	if s.EgressSocket != "" {
		env = append(env, proxyEnv()...)
	}
	if s.DaemonSocket != "" {
		env = append(env, "MULTICA_DAEMON_PORT="+s.DaemonPort)
	}
	if s.BrokerSocket != "" {
		env = append(env, "MULTICA_BROKER_SOCKET="+brokerDir+"/"+filepath.Base(s.BrokerSocket))
	}
	if s.CredentialSocket != "" {
		env = append(env, "MULTICA_CREDENTIAL_GATEWAY_SOCKET="+credentialDir+"/"+filepath.Base(s.CredentialSocket),
			"ANTHROPIC_BASE_URL=http://127.0.0.1:"+credentialPort,
			"OPENAI_BASE_URL=http://127.0.0.1:"+credentialPort+"/v1",
			"NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost")
	}
	return env
}

func isNoProxyVar(kv string) bool {
	return strings.HasPrefix(strings.ToUpper(kv), "NO_PROXY=")
}

func (l *Launcher) validate(spec Spec) error {
	if len(spec.Argv) == 0 {
		return errors.New("sandbox: empty command")
	}
	if spec.EgressSocket != "" {
		if err := checkSocket("egress", spec.EgressSocket); err != nil {
			return err
		}
	}
	if spec.CredentialSocket != "" {
		if err := checkSocket("credential gateway", spec.CredentialSocket); err != nil {
			return err
		}
	}
	if spec.DaemonSocket == "" && !spec.NoDaemonAPI {
		return errors.New("sandbox: no daemon socket: an enforced launch needs the daemon API forward (or NoDaemonAPI)")
	}
	if spec.DaemonSocket != "" {
		if err := checkSocket("daemon", spec.DaemonSocket); err != nil {
			return err
		}
		if err := checkDaemonPort(spec.DaemonPort); err != nil {
			return err
		}
	}
	for _, kv := range spec.Env {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || !envName.MatchString(name) {
			return fmt.Errorf("sandbox: invalid env entry %q", envNameOnly(kv))
		}
	}
	writable := []string{spec.WorkDir, spec.Home, spec.TempDir}
	for _, p := range []string{spec.CodexHome, spec.ClaudeConfigDir} {
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return fmt.Errorf("sandbox: path %q is not absolute and clean", p)
		}
		if bad := l.denied(p); bad != "" {
			return fmt.Errorf("sandbox: %s overlaps never-mounted path %s", p, bad)
		}
		for _, w := range writable {
			if within(w, p) {
				return fmt.Errorf("sandbox: provider home %s would expose writable dir %s", p, w)
			}
		}
		writable = append(writable, p)
	}
	for _, b := range spec.binds(l.bridgeExe()) {
		p := b.path
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return fmt.Errorf("sandbox: path %q is not absolute and clean", p)
		}
		if bad := l.denied(p); bad != "" {
			return fmt.Errorf("sandbox: %s overlaps never-mounted path %s", p, bad)
		}
	}
	for _, b := range spec.binds(l.bridgeExe()) {
		if !b.ro {
			continue
		}
		for _, w := range writable {
			if within(w, b.path) {
				return fmt.Errorf("sandbox: read-only bind %s would expose writable dir %s", b.path, w)
			}
		}
	}
	return nil
}

// denied returns the DefaultDeny or l.Deny entry that p equals, sits inside or contains,
// judged on both the literal and the symlink-resolved path.
func (l *Launcher) denied(p string) string {
	return PathDenied(p, l.Deny...)
}

// PathDenied returns the never-mounted path from DefaultDeny or extraDeny that
// p overlaps (either literally or after symlink resolution), or "".
// Package release directories under ~/.codex/packages/ are exempt from the
// ~/.codex default-deny entry when both p and its symlink target remain inside
// ~/.codex/packages/, keeping ~/.codex/auth.json and state hidden.
func PathDenied(p string, extraDeny ...string) string {
	home, _ := os.UserHomeDir()
	var codexDir string
	if home != "" {
		codexDir = filepath.Join(home, ".codex")
	}
	pkgExempt := isCodexPackageSubpath(p, home)
	for _, d := range append(DefaultDeny(), extraDeny...) {
		if pkgExempt && codexDir != "" && d == codexDir {
			continue
		}
		for _, cand := range []string{p, resolve(p)} {
			for _, dd := range []string{d, resolve(d)} {
				if within(cand, dd) || within(dd, cand) {
					return d
				}
			}
		}
	}
	return ""
}

func isCodexPackageSubpath(p, home string) bool {
	if home == "" || p == "" || filepath.Clean(p) != p {
		return false
	}
	codexDir := filepath.Join(home, ".codex")
	pkgDir := filepath.Join(codexDir, "packages")
	rp := resolve(p)
	rCodex := resolve(codexDir)
	rPkg := resolve(pkgDir)
	if within(rCodex, rPkg) {
		return false
	}
	return (within(p, pkgDir) || within(p, rPkg)) && within(rp, rPkg)
}

// within reports whether p is dir or lies beneath it.
func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

func resolve(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// envNameOnly keeps a malformed entry's value out of error text.
func envNameOnly(kv string) string {
	name, _, _ := strings.Cut(kv, "=")
	return name
}

// pinned validates spec, then opens every mount source once and returns the
// argument vector that mounts those descriptors. A path swapped after this
// point cannot change what is mounted. The caller owns the returned files.
func (l *Launcher) pinned(spec Spec) ([]string, []*os.File, error) {
	if err := l.validate(spec); err != nil {
		return nil, nil, err
	}
	var pins []*os.File
	closeAll := func() { closeFiles(pins) }
	for _, b := range spec.binds(l.bridgeExe()) {
		f, real, err := pin(b.path)
		if err != nil {
			closeAll()
			return nil, nil, fmt.Errorf("sandbox: pin %s: %w", b.path, err)
		}
		pins = append(pins, f)
		if bad := l.denied(real); bad != "" {
			closeAll()
			return nil, nil, fmt.Errorf("sandbox: %s resolves to %s, which overlaps never-mounted path %s", b.path, real, bad)
		}
	}
	return spec.args(pins, l.bridgeExe()), pins, nil
}
