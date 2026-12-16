// Package broker is the host side of the sandbox push path (CHE-2216 slice
// A3a). The run holds no GitHub credential. It hands a git bundle of its task
// branch to a per-run Unix socket; the broker checks the ref and repository
// against the pin it was built with, then pushes from the host.
package broker

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxBundle caps one request body. Bundles stream to disk, never into memory.
const maxBundle = 1 << 30

// Pin is everything a run may push to. It comes from the daemon, never from
// the run.
type Pin struct {
	Repo      string `json:"repo"` // numeric repository ID from the claim
	Ref       string `json:"ref"`  // the only ref that may be pushed, refs/heads/...
	Base      string `json:"base"` // commit the task branch started from (bundle prerequisite)
	RemoteURL string `json:"-"`    // push target; the run never supplies a URL
	Objects   string `json:"-"`    // cache object directory, borrowed so bundle prerequisites resolve
	// Tokens, Slug and Bases switch on GitHub access: a token per push and the
	// run's own-PR operations. Slug is owner/repo; Bases are the branches a PR
	// may target (the default branch, or a stack base named on the issue).
	Tokens *Tokens  `json:"-"`
	Slug   string   `json:"-"`
	Bases  []string `json:"-"`
	// Deadline bounds one operation; zero means 10 minutes.
	Deadline time.Duration `json:"-"`
	Task     string        `json:"-"` // task ID, written into every receipt
	// Policy returns the workspace protected-path patterns, read from the server
	// on every push so an admin edit applies at once. An error or an empty list
	// refuses the push: no policy is never "no protected paths".
	Policy func(context.Context) ([]string, error) `json:"-"`
	// Exceptions returns the live one-time exceptions for this run (CHE-13084),
	// read on a push that changes a protected path. An error covers nothing. Nil
	// means the run has none.
	Exceptions func(context.Context) ([]Exception, error) `json:"-"`
	// RecordPins stores, once, the content an exception approved: for each
	// protected path its commit changed, the path's entry (CHE-13227). A push
	// under an exact exception that has no pins yet calls it before it writes; an
	// error refuses the push. Nil means pins are not recorded.
	RecordPins func(ctx context.Context, exceptionID, headSHA string, entries map[string]PathPin) error `json:"-"`
	// ReceiptLog, when set, is a JSON-lines file each receipt is appended to.
	ReceiptLog string `json:"-"`
	// MaxCommits caps the commits one push may add; zero means the default.
	MaxCommits int `json:"-"`
	// MaxPaths caps the paths one push may change, and so the work the
	// protected-path check does; zero means the default.
	MaxPaths int `json:"-"`
	// Elevation, when set, makes every push and PR operation an elevated one.
	Elevation *Elevation `json:"-"`
	// Synthetic, when set, marks an elevated run whose checkout is a synthetic
	// base (plan 3.5): Base is then Synthetic.Root, and a push is translated
	// onto the real history before any check or write.
	Synthetic *Synthetic `json:"-"`
	// CIRerun switches on `multica git ci rerun`. Without it POST /ci-rerun
	// refuses: a rerun needs the shared API budget and a durable receipt.
	CIRerun *CIRerunConfig `json:"-"`
	// OnRateLimited is told when a refused operation hit a GitHub rate limit and
	// when it resets. It must return at once; the daemon reports it to the server.
	OnRateLimited func(resetAt time.Time) `json:"-"`
}

// Synthetic ties a synthetic root commit to the real commit whose tree it holds.
type Synthetic struct {
	Root   string // the synthetic root, SyntheticBase.Root
	Parent string // the real commit that replaces it as a parent: SyntheticBase.Source
}

// gitEnv keeps host git config, hooks and prompts out of broker git runs.
var gitEnv = []string{
	"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
	"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "LC_ALL=C",
}

// Broker serves one run's pin on one Unix socket.
type Broker struct {
	tokens *Tokens
	task   string
	launch LaunchAuthority

	log    *slog.Logger
	ln     net.Listener
	srv    *http.Server
	socket string
	mu     sync.Mutex // one operation at a time per run
	bg     context.Context
	stop   context.CancelFunc // ends background token-revoke retries
	wg     sync.WaitGroup     // those retries
	opsMu  sync.Mutex         // guards closed and ops.Add against Close
	closed bool
	ops    sync.WaitGroup // requests in flight, including their token revoke

	rmu      sync.Mutex
	receipts []Receipt

	pinMu    sync.RWMutex // guards pinned, pin, extra, Base, Synthetic, baseRepo and guards
	guards   MergeGuards
	pinned   bool
	pin      Pin            // the run's first owned checkout: the default for requests that name no repository
	extra    map[string]Pin // further owned checkouts of other repositories, by lower-case owner/repo
	baseRepo string         // bare repo holding refreshed default-branch tips; "" until the first refresh

	// active is the pin the operation in flight runs against. It is set by
	// activate and read only while b.mu is held, so one operation never sees
	// another repository's pin.
	active Pin

	fmu     sync.Mutex // guards fenced, open, changed and the elevOp fields
	fenced  bool
	open    map[*elevOp]struct{} // authorized, not yet acknowledged by the server
	changed chan struct{}        // closed and replaced when open or its state changes

	refmu         sync.Mutex            // one read-token refresh at a time
	rdmu          sync.Mutex            // guards reads, pending, unrevoked, knownReadRepo
	reads         []grant               // read tokens handed to the run, revoked by Close
	pending       int                   // mints in flight that hold a slot under maxReadTokens
	unrevoked     map[string]*staleRead // replaced read tokens whose revoke has not succeeded yet, by token id
	knownReadRepo map[string]int64      // token hash prefix -> repoID for every read grant issued by this broker

	beforeWrite, afterWrite func() // test hooks around the remote write
}

// UnpinnedConfig starts a broker listener in explicit read-only/unpinned mode
// with immutable LaunchAuthority derived from the Task at launch time.
type UnpinnedConfig struct {
	Task   string
	Tokens *Tokens
	Launch LaunchAuthority
}

// NewUnpinned starts a read-only/unpinned broker listening on socket (mode 0600).
func NewUnpinned(cfg UnpinnedConfig, socket string, log *slog.Logger) (*Broker, error) {
	return newBroker(cfg, nil, socket, log)
}

// New starts a broker listening on socket (mode 0600) already pinned to p.
func New(p Pin, socket string, log *slog.Logger) (*Broker, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	var allowed map[string]int64
	if p.Tokens != nil {
		if id, err := p.repoID(); err == nil {
			allowed = map[string]int64{strings.ToLower(p.Slug): id}
		}
	}
	cfg := UnpinnedConfig{
		Task:   p.Task,
		Tokens: p.Tokens,
		Launch: LaunchAuthority{
			TaskID:       p.Task,
			Elevated:     p.Elevation != nil,
			AllowedRepos: allowed,
		},
	}
	cfg.Launch.AgentSegment, _ = agentOfBranch(strings.TrimPrefix(p.Ref, "refs/heads/"))
	return newBroker(cfg, &p, socket, log)
}

func newBroker(cfg UnpinnedConfig, initialPin *Pin, socket string, log *slog.Logger) (*Broker, error) {
	if log == nil {
		log = slog.Default()
	}
	_ = os.Remove(socket)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return nil, fmt.Errorf("broker: %w", err)
	}
	if err := os.Chmod(socket, 0o600); err != nil {
		ln.Close()
		return nil, fmt.Errorf("broker: %w", err)
	}
	b := &Broker{
		tokens:  cfg.Tokens,
		task:    cfg.Task,
		launch:  cfg.Launch.Clone(),
		log:     log,
		ln:      ln,
		socket:  socket,
		open:    map[*elevOp]struct{}{},
		changed: make(chan struct{}),
	}
	if initialPin != nil {
		b.pin = *initialPin
		b.pinned = true
	}
	b.bg, b.stop = context.WithCancel(context.Background())
	mux := http.NewServeMux()
	mux.HandleFunc("GET /pin", b.track(b.handlePin))
	mux.HandleFunc("POST /push", b.track(b.handlePush))
	mux.HandleFunc("POST /pr", b.track(b.handlePR))
	mux.HandleFunc("POST /pr/merge", b.track(b.handleMerge))
	mux.HandleFunc("POST /ci-rerun", b.track(b.handleCIRerun))
	mux.HandleFunc("POST /readtoken", b.track(b.handleReadToken))
	mux.HandleFunc("POST /readtoken/refresh", b.track(b.handleReadRefresh))
	mux.HandleFunc("POST /readtoken/current", b.track(b.handleReadCurrent))
	mux.HandleFunc("POST /base-refresh", b.track(b.handleRefresh))
	b.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := b.srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			log.Error("broker serve", "error", err)
		}
	}()
	return b, nil
}

// Pin atomically transitions an unpinned broker to its first owned checkout pin.
// Later calls leave the existing pin unchanged. A closed broker or a fenced
// elevated broker lacking Elevation refuses to pin.
func (b *Broker) Pin(p Pin) error {
	if err := p.validate(); err != nil {
		return err
	}
	b.opsMu.Lock()
	defer b.opsMu.Unlock()
	if b.closed {
		return errors.New("broker is closed")
	}
	b.fmu.Lock()
	fenced := b.fenced
	b.fmu.Unlock()
	if fenced && b.launch.Elevated && p.Elevation == nil {
		return errors.New("fenced elevated broker cannot pin without elevation")
	}
	b.pinMu.Lock()
	defer b.pinMu.Unlock()
	if b.pinned {
		return b.addPinLocked(p)
	}
	if b.launch.IntakeRun {
		if !b.launch.IntakeValid || (p.Slug != "" && strings.ToLower(p.Slug) != b.launch.PinnedRepo) {
			return errors.New("checkout repository does not match intake pin")
		}
	}
	if p.Tokens == nil && b.tokens != nil {
		p.Tokens = b.tokens
	}
	if b.task == "" && p.Task != "" {
		b.task = p.Task
	}
	b.pin = p
	b.pinned = true
	return nil
}

// addPinLocked adds the owned checkout of a further repository to a pinned
// broker. The first pin stays the default and is never replaced. A second pin
// is accepted only for a plain run (not intake, not elevated) and only for a
// repository the launch authority allows under the same repository ID, so a
// repository outside the run's set stays refused. The launch allowlist is the
// only bound on how many repositories that is. A repeat for a pinned
// repository changes nothing. The caller holds pinMu.
func (b *Broker) addPinLocked(p Pin) error {
	slug := strings.ToLower(p.Slug)
	if slug == "" || slug == strings.ToLower(b.pin.Slug) {
		return nil
	}
	if _, ok := b.extra[slug]; ok {
		return nil
	}
	if b.launch.IntakeRun {
		return errors.New("checkout repository does not match intake pin")
	}
	if b.launch.Elevated || b.pin.Elevation != nil || p.Elevation != nil {
		return nil
	}
	id, err := p.repoID()
	if err != nil {
		return err
	}
	if want, ok := b.launch.repoIDForSlug(slug); !ok || want != id {
		return fmt.Errorf("repository %q is not allowed for this run", p.Slug)
	}
	if p.Tokens == nil && b.tokens != nil {
		p.Tokens = b.tokens
	}
	if b.extra == nil {
		b.extra = map[string]Pin{}
	}
	b.extra[slug] = p
	return nil
}

// pinForSlug returns the pin of the repository slug names. An empty slug
// selects the first pin. ok is false when the run has no such pin.
func (b *Broker) pinForSlug(slug string) (Pin, bool) {
	b.pinMu.RLock()
	defer b.pinMu.RUnlock()
	if !b.pinned {
		return Pin{}, false
	}
	slug = strings.ToLower(slug)
	if slug == "" || slug == strings.ToLower(b.pin.Slug) {
		return b.pin, true
	}
	p, ok := b.extra[slug]
	return p, ok
}

// pinForRepoID is pinForSlug for a numeric repository ID, the form the push
// request carries. An empty id selects the first pin.
func (b *Broker) pinForRepoID(id string) (Pin, bool) {
	b.pinMu.RLock()
	defer b.pinMu.RUnlock()
	if !b.pinned {
		return Pin{}, false
	}
	if id == "" || id == b.pin.Repo {
		return b.pin, true
	}
	for _, p := range b.extra {
		if p.Repo == id {
			return p, true
		}
	}
	return Pin{}, false
}

// activate makes pin the one the operation in flight runs against. The caller
// holds b.mu.
func (b *Broker) activate(pin Pin) { b.active = pin }

// IsPinned reports whether the broker has been pinned to an owned checkout.
func (b *Broker) IsPinned() bool {
	b.pinMu.RLock()
	defer b.pinMu.RUnlock()
	return b.pinned
}

func (b *Broker) snapshotPin() (Pin, bool) {
	b.pinMu.RLock()
	defer b.pinMu.RUnlock()
	return b.pin, b.pinned
}

func (b *Broker) pinRepo() string {
	b.pinMu.RLock()
	defer b.pinMu.RUnlock()
	return b.pin.Repo
}

// track counts a request so Close can wait for it and its token revoke.
func (b *Broker) track(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b.opsMu.Lock()
		if b.closed {
			b.opsMu.Unlock()
			http.Error(w, "broker is closing", http.StatusServiceUnavailable)
			return
		}
		b.ops.Add(1)
		b.opsMu.Unlock()
		defer b.ops.Done()
		h(w, r)
	}
}

// Close stops the broker and removes the socket. It returns after every
// request in flight has revoked its token. A token still waiting to be
// revoked gets one last try, then an alert.
func (b *Broker) Close() error {
	b.opsMu.Lock()
	b.closed = true
	b.opsMu.Unlock()
	err := b.srv.Close()
	_ = os.Remove(b.socket)
	b.ops.Wait()
	b.revokeReads()
	b.stop()
	b.wg.Wait()
	b.revokeLeftovers()
	b.pinMu.RLock()
	baseRepo := b.baseRepo
	b.pinMu.RUnlock()
	if baseRepo != "" {
		_ = os.RemoveAll(baseRepo)
	}
	return err
}

func (p Pin) validate() error {
	switch {
	case p.Repo == "":
		return errors.New("broker: pin has no repository")
	case p.RemoteURL == "":
		return errors.New("broker: pin has no remote")
	case !strings.HasPrefix(p.Ref, "refs/heads/") || !validRef(p.Ref):
		return fmt.Errorf("broker: pin ref %q is not a branch", p.Ref)
	case !filepath.IsAbs(p.Objects):
		return errors.New("broker: pin objects directory is not absolute")
	case p.Tokens != nil:
		if _, err := p.repoID(); err != nil {
			return err
		}
		if !slugRE.MatchString(p.Slug) || len(p.Bases) == 0 {
			return errors.New("broker: pin needs an owner/repo slug and at least one base branch for GitHub access")
		}
	case p.Policy == nil:
		return errors.New("broker: pin has no protected-path policy source")
	}
	return nil
}

var slugRE = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

func (p Pin) repoID() (int64, error) {
	id, err := strconv.ParseInt(p.Repo, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("broker: pin repository %q is not a numeric ID", p.Repo)
	}
	return id, nil
}

func (p Pin) deadline() time.Duration { return or(p.Deadline, operationDeadline) }

func validRef(ref string) bool {
	return exec.Command("git", "check-ref-format", ref).Run() == nil
}

// handlePin tells the in-sandbox client what to bundle.
// The optional "slug" query names the repository the caller works in; without
// it the reply is the run's first pin.
func (b *Broker) handlePin(w http.ResponseWriter, r *http.Request) {
	if _, pinned := b.snapshotPin(); !pinned {
		http.Error(w, errUnpinned().Error(), http.StatusForbidden)
		return
	}
	pin, ok := b.pinForSlug(r.URL.Query().Get("slug"))
	if !ok {
		http.Error(w, refuse(codeWrongRepo, "repository %q is not pinned for this run", r.URL.Query().Get("slug")).Error(), http.StatusForbidden)
		return
	}
	_ = json.NewEncoder(w).Encode(pin)
}

func (b *Broker) handlePush(w http.ResponseWriter, r *http.Request) {
	began := time.Now()
	sha, status, err := b.push(r)
	pin, ok := b.pinForRepoID(r.URL.Query().Get("repo"))
	if !ok {
		pin, _ = b.snapshotPin()
	}
	ref := r.URL.Query().Get("ref")
	b.log.Info("broker push", "task", b.task, "repo", pin.Repo, "ref", ref, "sha", sha, "status", status, "elapsed", time.Since(began), "error", err)
	if err != nil {
		writeRefusal(w, err, status, pin.OnRateLimited)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"ref": ref, "sha": sha})
}

// push runs the pin checks, unpacks the bundle in a scratch repository and
// pushes the one pinned ref. It forces only with a lease: the "lease" query
// value is the remote tip the caller expects to replace. It returns an HTTP
// status for a refusal or failure.
func (b *Broker) push(r *http.Request) (sha string, status int, err error) {
	pin, pinned := b.snapshotPin()
	if !pinned {
		return "", http.StatusForbidden, errUnpinned()
	}
	q := r.URL.Query()
	if p, ok := b.pinForRepoID(q.Get("repo")); ok {
		pin = p
	}
	ref := q.Get("ref")
	sibling := ref != pin.Ref && sameIssueBranch(strings.TrimPrefix(pin.Ref, "refs/heads/"), strings.TrimPrefix(ref, "refs/heads/")) && strings.HasPrefix(ref, "refs/heads/")
	if ref != pin.Ref && !sibling {
		return "", http.StatusForbidden, refuse(codeWrongRef, "ref %q is not this run's task branch %q, nor another task branch of the same issue", ref, pin.Ref)
	}
	if repo := q.Get("repo"); repo != "" && repo != pin.Repo {
		return "", http.StatusForbidden, refuse(codeWrongRepo, "repository %q is not this run's repository", repo)
	}
	lease := q.Get("lease")
	if lease != "" && !validOID(lease) {
		return "", http.StatusBadRequest, errors.New("lease must be a full commit ID")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.activate(pin)
	ctx := r.Context()
	patterns, err := b.active.Policy(ctx)
	if err != nil || len(patterns) == 0 {
		b.log.Error("broker protected-path policy unavailable", "task", b.active.Task, "error", err)
		return "", http.StatusServiceUnavailable, errors.New("protected-path policy unavailable; push refused")
	}
	// The token covers every network step: the default-branch lookup, the
	// protected-path fetch and the push. The deadline starts once it is live.
	var auth []string
	if b.active.Tokens != nil {
		g, status, err := b.mint(ctx, false)
		if err != nil {
			return "", status, err
		}
		defer b.revoke(g)
		auth = basicAuthEnv(g.token)
	}
	ctx, cancel := context.WithTimeout(ctx, b.active.deadline())
	defer cancel()
	expired := func(sha string) (string, int, error) {
		return sha, http.StatusGatewayTimeout, fmt.Errorf("push: operation deadline of %v passed", b.active.deadline())
	}
	defRef, err := b.defaultBranch(ctx, auth)
	if ctx.Err() == context.DeadlineExceeded {
		return expired("")
	}
	if err != nil {
		return "", http.StatusServiceUnavailable, err
	}
	if defRef == ref {
		return "", http.StatusForbidden, errors.New("the task branch is the repository default branch")
	}
	if sibling && lease != "" {
		return "", http.StatusForbidden, refuse(codeWrongRef, "ref %q belongs to another run of the issue: it takes fast-forward pushes only, never a forced replace", ref)
	}
	if sibling {
		// Another run's branch is continued, never created: a push there must
		// find the branch already on the remote.
		if out, err := b.git(ctx, "", auth, "ls-remote", "--exit-code", "--heads", b.active.RemoteURL, ref); err != nil {
			if rl, ok := rateLimitedFromGit(out, time.Now()); ok {
				return "", http.StatusTooManyRequests, notApplied{rl}
			}
			var ee *exec.ExitError
			if errors.As(err, &ee) && ee.ExitCode() == 2 { // --exit-code: no matching ref
				return "", http.StatusForbidden, refuse(codeWrongRef, "ref %q is not on the remote: only an existing task branch of the same issue may be continued", ref)
			}
			return "", http.StatusServiceUnavailable, fmt.Errorf("branch lookup: %s", b.scrub(firstLine(out)))
		}
	}
	scratch, err := os.MkdirTemp("", "multica-broker-")
	if err != nil {
		return "", http.StatusInternalServerError, err
	}
	defer os.RemoveAll(scratch)

	bundle := filepath.Join(scratch, "in.bundle")
	if err := saveBody(bundle, http.MaxBytesReader(nil, r.Body, maxBundle)); err != nil {
		return "", http.StatusBadRequest, err
	}
	work := filepath.Join(scratch, "work.git")
	if out, err := b.git(ctx, "", nil, "init", "--bare", "--template=", work); err != nil {
		return "", http.StatusInternalServerError, fmt.Errorf("init: %s", out)
	}
	if err := os.MkdirAll(filepath.Join(work, "objects", "info"), 0o755); err != nil {
		return "", http.StatusInternalServerError, err
	}
	if err := os.WriteFile(filepath.Join(work, "objects", "info", "alternates"), b.alternates(), 0o644); err != nil {
		return "", http.StatusInternalServerError, err
	}
	heads, err := bundleHeads(bundle)
	if err != nil {
		return "", http.StatusBadRequest, err
	}
	if len(heads) != 1 || heads[0].ref != ref {
		return "", http.StatusBadRequest, errors.New("bundle must hold exactly the task branch")
	}
	sha = heads[0].sha
	if b.active.Synthetic != nil {
		if status, err := b.seedRoot(ctx, work); err != nil {
			return "", status, err
		}
	}
	if out, err := b.git(ctx, work, nil, "-c", "transfer.fsckObjects=true", "bundle", "unbundle", bundle); err != nil {
		return "", http.StatusBadRequest, fmt.Errorf("unbundle: %s", b.scrub(firstLine(out)))
	}
	var runSHA map[string]string
	if b.active.Synthetic != nil {
		if sha, runSHA, status, err = b.translate(ctx, work, sha, filepath.Join(scratch, "msg")); err != nil {
			return "", status, err
		}
	}
	// A path under .github/workflows that an exception covers also needs a token
	// with workflows:write (CHE-13226). Note the exception and the paths; the
	// token is minted once the push is authorized, right before the write.
	var workflowsEx *Exception
	var workflowsPaths []string
	var workflowsSplit bool
	type pinNote struct {
		sha     string
		entries map[string]PathPin
		broken  bool // a path could not be read: record nothing
	}
	pinNotes := map[string]*pinNote{}
	noteUse := func(e Exception, p string, cur PathPin, pinErr error) {
		if e.Pins == nil && b.active.RecordPins != nil {
			n := pinNotes[e.ID]
			if n == nil {
				n = &pinNote{sha: e.SHA, entries: map[string]PathPin{}}
				pinNotes[e.ID] = n
			}
			switch {
			case pinErr == nil:
				n.entries[p] = cur
			case !errors.Is(pinErr, errUnpinnable):
				n.broken = true
			}
		}
		if !ChangesWorkflows(p) {
			return
		}
		if workflowsEx == nil {
			workflowsEx = &e
		}
		if workflowsEx.ID != e.ID {
			workflowsSplit = true
		}
		if !slices.Contains(workflowsPaths, p) {
			workflowsPaths = append(workflowsPaths, p)
		}
	}
	if status, err := b.checkProtected(ctx, work, defRef, sha, patterns, auth, b.exemptionUsed(ctx, ref, sha, noteUse)); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return expired(sha)
		}
		return sha, status, err
	}
	if workflowsEx != nil && workflowsSplit {
		return sha, http.StatusForbidden, refuse(codeWorkflowsInvalid, "the workflow files of this push are covered by more than one exception; one exception must cover them all")
	}
	if len(workflowsPaths) > MaxWorkflowPaths {
		return sha, http.StatusRequestEntityTooLarge, refuse(codeWorkflowsInvalid, "this push changes more than %d workflow files", MaxWorkflowPaths)
	}
	commits, err := b.commitReceipts(ctx, work, sha, runSHA)
	if errors.Is(err, errTooManyCommits) {
		return sha, http.StatusRequestEntityTooLarge, err
	}
	if err != nil {
		return sha, http.StatusInternalServerError, err
	}
	bundleSum, err := fileSHA256(bundle)
	if err != nil {
		return sha, http.StatusInternalServerError, err
	}
	op, status, err := b.authorize(ctx, inputHash("push", b.active.Repo, ref, sha, lease, bundleSum))
	if err != nil {
		return sha, status, err
	}
	defer func() { b.finish(op, err) }()
	for id, n := range pinNotes {
		if n.broken || len(n.entries) == 0 {
			continue // nothing recorded: the exception stays exact-commit only
		}
		// The approved content is stored before the write, so a follow-up push can
		// rely on it; with no record, no push goes out under this exception.
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := b.active.RecordPins(rctx, id, n.sha, n.entries)
		cancel()
		if err != nil {
			b.log.Error("broker could not record the approved content of an exception", "task", b.active.Task, "exception", id, "error", err)
			return sha, http.StatusServiceUnavailable, fmt.Errorf("could not record the approved content of the protected-path exception: %w", err)
		}
	}
	if workflowsEx != nil && b.active.Tokens != nil {
		// The push passed every check and holds its authority; only now does the
		// server get asked for the extra permission, and before the write starts,
		// so a refusal here leaves an operation that never wrote.
		g, status, err := b.mintWorkflows(ctx, *workflowsEx, sha, workflowsPaths)
		if err != nil {
			return sha, status, err
		}
		// The widened token lives for this one push and is revoked with it.
		defer b.revoke(g)
		auth = basicAuthEnv(g.token)
	}
	if err := b.write(op); err != nil {
		return sha, http.StatusForbidden, err
	}
	args := []string{"push", b.active.RemoteURL, sha + ":" + ref}
	if lease != "" {
		args = []string{"push", "--force-with-lease=" + ref + ":" + lease, b.active.RemoteURL, sha + ":" + ref}
	}
	if out, err := b.git(ctx, work, auth, args...); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return expired(sha)
		}
		if rl, ok := rateLimitedFromGit(out, time.Now()); ok {
			return sha, http.StatusTooManyRequests, notApplied{rl}
		}
		err = fmt.Errorf("push: %s", b.scrub(pushReason(out)))
		if strings.Contains(out, "rejected]") { // git names a ref the remote refused
			err = notApplied{err}
		}
		return sha, http.StatusConflict, err
	}
	b.record(Receipt{Task: b.active.Task, Repo: b.active.Repo, Ref: ref, Time: time.Now().UTC(), Forced: lease != "", Commits: commits})
	return sha, http.StatusOK, nil
}

// basicAuthEnv hands a token to git as an HTTP header through the environment,
// so it never appears in a command line or in .git/config.
func basicAuthEnv(token string) []string {
	return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))}
}

// mint returns a one-repository token for the pinned repository and the HTTP
// status to answer with if that fails. The operation deadline starts once the
// token exists, because that is when the credential is live.
func (b *Broker) mint(ctx context.Context, pr bool) (grant, int, error) {
	perms := map[string]string{"contents": "write"}
	if pr {
		perms["pull_requests"] = "write"
	}
	return b.mintWith(ctx, perms)
}

// mintWorkflows has the server authorize this push, then returns a push token
// that also carries workflows:write, bound to the one exception that covers its
// workflow paths. Every refusal other than GitHub's own permission refusal
// carries a validation code, so the permission code means one thing.
func (b *Broker) mintWorkflows(ctx context.Context, e Exception, sha string, paths []string) (grant, int, error) {
	if _, pinned := b.snapshotPin(); !pinned {
		return grant{}, http.StatusForbidden, errUnpinned()
	}
	id, _ := b.active.repoID()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ex := ExceptionRef{ID: e.ID, Branch: strings.TrimPrefix(e.Ref, "refs/heads/"), HeadSHA: sha, Paths: paths}
	if err := b.tokens.authorizeWorkflowsPush(ctx, id, ex); err != nil {
		return grant{}, http.StatusForbidden, refuse(codeWorkflowsNotAuthorized, "%s", err)
	}
	g, err := b.tokens.mintWorkflows(ctx, id, ex)
	if err != nil {
		var throttled *ThrottledError
		if errors.As(err, &throttled) {
			return grant{}, http.StatusTooManyRequests, err
		}
		var up *UpstreamError
		if errors.As(err, &up) {
			if up.Reason == reasonPermissions && !up.rateLimited() {
				return grant{}, http.StatusForbidden, refuse(codeWorkflowsPermission,
					"GitHub refused a token with workflows:write, so the GitHub App installation probably lacks \"Workflows: Read and write\"; a workspace owner must enable that permission on the App and accept it for the installation, then retry the push (GitHub said: %s)", up.Message)
			}
			status, err := up.classify()
			return grant{}, status, err
		}
		return grant{}, http.StatusForbidden, refuse(codeWorkflowsNotAuthorized, "%s", err)
	}
	g.repoID = id
	g.permsKey = canonicalPermsKey(workflowsPerms)
	b.log.Info("broker workflows token minted", "repo", id, "token", g.id(), "exception", e.ID, "expires_at", g.expires)
	return g, 0, nil
}

func (b *Broker) mintWith(ctx context.Context, perms map[string]string) (grant, int, error) {
	if _, pinned := b.snapshotPin(); !pinned {
		return grant{}, http.StatusForbidden, errUnpinned()
	}
	id, _ := b.active.repoID() // checked in New/Pin; the caller holds b.mu and has activated the pin
	return b.mintFor(ctx, id, perms)
}

// ThrottledError is a token source's refusal because the shared GitHub quota is
// below the write-headroom floor. RetryAfter is how long the source asked to
// wait; zero when it gave no time.
type ThrottledError struct {
	RetryAfter time.Duration
	Message    string
}

func (e *ThrottledError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return "GitHub quota is below the write-headroom floor; retry later"
}

// writeMintError answers a failed token mint, passing a throttle's Retry-After on.
func writeMintError(w http.ResponseWriter, err error, status int) {
	var throttled *ThrottledError
	if errors.As(err, &throttled) && throttled.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(throttled.RetryAfter.Seconds()+0.999)))
	}
	http.Error(w, err.Error(), status)
}

func (b *Broker) mintFor(ctx context.Context, repoID int64, perms map[string]string) (grant, int, error) {
	if b.tokens == nil {
		return grant{}, http.StatusNotImplemented, errors.New("this run has no GitHub access")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	g, err := b.tokens.mint(ctx, repoID, perms)
	if err != nil {
		var throttled *ThrottledError
		if errors.As(err, &throttled) {
			return grant{}, http.StatusTooManyRequests, err
		}
		var up *UpstreamError
		if errors.As(err, &up) {
			status, err := up.classify()
			return grant{}, status, err
		}
		return grant{}, http.StatusBadGateway, err
	}
	g.repoID = repoID
	g.permsKey = canonicalPermsKey(perms)
	b.log.Info("broker token minted", "repo", repoID, "token", g.id(), "expires_at", g.expires, "perms", perms)
	return g, 0, nil
}

// git runs git with the hardened environment plus env; dir may be empty.
func (b *Broker) git(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	if dir != "" {
		args = append([]string{"--git-dir", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(append(os.Environ(), gitEnv...), env...)
	cmd.WaitDelay = time.Second // a hook that outlives the killed git must not hold the deadline open
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

type head struct{ sha, ref string }

// bundleHeads reads the ref list from a bundle's text header, so no git
// process is needed to learn what the bundle claims to hold.
func bundleHeads(path string) ([]head, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(io.LimitReader(f, 1<<20))
	if !sc.Scan() || (sc.Text() != "# v2 git bundle" && sc.Text() != "# v3 git bundle") {
		return nil, errors.New("not a git bundle")
	}
	var heads []head
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			return heads, nil
		case line[0] == '-' || line[0] == '@': // prerequisite or capability
		default:
			sha, ref, ok := strings.Cut(line, " ")
			if !ok {
				return nil, errors.New("malformed bundle header")
			}
			heads = append(heads, head{sha, ref})
		}
	}
	return nil, errors.New("malformed bundle header")
}

func saveBody(path string, body io.Reader) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// pushReason picks the line of git push output that says why it failed.
func pushReason(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "!") || strings.HasPrefix(l, "error:") || strings.HasPrefix(l, "fatal:") {
			return l
		}
	}
	return firstLine(out)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
