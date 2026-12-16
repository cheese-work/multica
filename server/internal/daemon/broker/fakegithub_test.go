package broker

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type mintReq struct {
	RepositoryIDs []int64           `json:"repository_ids"`
	Permissions   map[string]string `json:"permissions"`
}

type fakePR struct {
	Number  int
	HeadRef string
	RepoID  int64
	Title   string
	Body    string
	Base    string
	Draft   bool
	Ready   bool
	Closed  bool
	Merged  bool
	Comment []string
	// Conflicting makes the ready gate's merge-state read answer CONFLICTING.
	Conflicting bool
	// Checks are the check results the ready gate reads for the PR's head.
	Checks []fakeCheck
	// StatusesForbidden makes the statusCheckRollup read answer FORBIDDEN, as
	// GitHub does for an installation token without statuses: read. The
	// checkSuites read, which needs checks: read only, still answers.
	StatusesForbidden bool
	// ForbiddenElsewhere moves the FORBIDDEN error off the status rollup, onto
	// an unrelated field of the commit.
	ForbiddenElsewhere bool
	// Mergeable overrides the merge state both ready reads answer.
	Mergeable string
	// SuitesPaged makes the checkSuites read claim a further page.
	SuitesPaged bool
	// Pager misbehaves the paging of the checks: "endless" always has a next
	// page with a fresh cursor, "stuck" repeats the cursor it was given, and
	// "nocursor" has a next page but no cursor.
	Pager string
	// Reads counts the ready gate's reads of this PR's merge and check state.
	Reads int
	// HeadSHA is the PR's head commit; the merge calls compare it with the
	// sha they were given, as GitHub does.
	HeadSHA string
	// Queue makes the base branch enforce a merge queue: the REST merge is
	// refused and only enqueuePullRequest works.
	Queue bool
	// MergeMethod is the merge_method of the REST merge that landed; Enqueued
	// is set by a merge-queue enqueue.
	MergeMethod string
	Enqueued    bool
	Sha         string // head commit; empty means "sha-<number>"
	// MoveAfter, when > 0, makes the head change after that many GETs of this PR.
	MoveAfter int
	gets      int
}

type fakeRun struct {
	ID         int64
	HeadSHA    string
	Status     string // completed, in_progress
	Conclusion string
	Attempt    int
	Reran      int // times rerun-failed-jobs landed
}

// fakeCheck is one check result: a CheckRun (Conclusion) or a StatusContext (State).
type fakeCheck struct {
	Name, Conclusion, State string
	StatusContext, Required bool
}

// fakeGitHub stands in for api.github.com and for the git smart-HTTP remote.
// Every call that carries a token is checked against the set of live tokens,
// so a call after revoke fails the way it would on GitHub.
type fakeGitHub struct {
	t       testing.TB
	srv     *httptest.Server
	key     *rsa.PrivateKey
	mu      sync.Mutex
	seq     int
	live    map[string]time.Time
	mints   []mintReq
	minted  []string
	revoked []string
	calls   []string // "METHOD path" of every authorized API call
	prs     map[int]*fakePR
	repoIDs map[string]int64 // owner/repo -> ID of the repository a created PR belongs to; default o/r = 42
	runs    map[int64]*fakeRun
	perms   map[string]map[string]string // token -> minted permissions
	// rerunStatus, when non-zero, makes rerun-failed-jobs answer that status.
	rerunStatus int
	// rerunDrop makes rerun-failed-jobs close the connection with no answer.
	rerunDrop bool
	failMint,
	failRevoke int // next N mint / DELETE calls answer 500; -1 means always
	// revokeSeen, when set, is signalled as a DELETE arrives; the DELETE then
	// waits for revokeGate to close.
	stallRevoke bool // DELETE hangs until the client gives up
	revokeSeen  chan struct{}
	revokeGate  chan struct{}
	// dropReply makes a comment land and then cut the connection before any
	// reply; refuse makes it answer 422 without landing.
	dropReply, refuse bool
	// mintStatus, when non-zero, makes the next mint answer that status with
	// mintHeader and mintBody instead of a token.
	mintStatus int
	mintHeader map[string]string
	mintBody   string
	// gqlReply replaces the GraphQL answer; the mutation still applies.
	gqlReply string
	// limit, when set, answers every authorized API call with a GitHub 403.
	limit *fakeLimit
}

type fakeLimit struct {
	reset     time.Time
	notALimit bool // a permission 403 with no rate-limit signal
}

func newFakeGitHub(t testing.TB, remote string) *fakeGitHub {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeGitHub{t: t, key: key, live: map[string]time.Time{}, prs: map[int]*fakePR{}, runs: map[int64]*fakeRun{}, perms: map[string]map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/77/access_tokens", f.handleMint)
	mux.HandleFunc("DELETE /installation/token", f.handleRevoke)
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{n}", f.api(f.getPR))
	mux.HandleFunc("POST /repos/{owner}/{repo}/pulls", f.api(f.createPR))
	mux.HandleFunc("PATCH /repos/{owner}/{repo}/pulls/{n}", f.api(f.editPR))
	mux.HandleFunc("PUT /repos/{owner}/{repo}/pulls/{n}/merge", f.api(f.mergePR))
	mux.HandleFunc("POST /repos/{owner}/{repo}/issues/{n}/comments", f.api(f.comment))
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls", f.api(f.listPRs))
	mux.HandleFunc("POST /graphql", f.api(f.graphql))
	mux.HandleFunc("GET /repos/o/r/actions/runs", f.api(f.listRuns))
	mux.HandleFunc("POST /repos/o/r/actions/runs/{id}/rerun-failed-jobs", f.api(f.rerunFailed))
	if remote != "" {
		exec.Command("git", "-C", remote, "config", "http.receivepack", "true").Run()
		git := &cgi.Handler{Path: mustLook(t, "git"), Root: "/git", Args: []string{"http-backend"},
			Env: []string{"GIT_PROJECT_ROOT=" + filepath.Dir(remote), "GIT_HTTP_EXPORT_ALL=1"}, InheritEnv: []string{"PATH", "HOME"}, Stderr: io.Discard}
		mux.HandleFunc("/git/", func(w http.ResponseWriter, r *http.Request) {
			if user, pass, ok := r.BasicAuth(); !ok || user != "x-access-token" || !f.isLive(pass) {
				http.Error(w, "bad credentials", http.StatusUnauthorized)
				return
			}
			git.ServeHTTP(w, r)
		})
	}
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func mustLook(t testing.TB, name string) string {
	p, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *fakeGitHub) tokens() *Tokens {
	return &Tokens{APIBase: f.srv.URL, AppID: "123", InstallationID: 77, Key: f.key,
		RetryBase: time.Millisecond, RetryFor: time.Second}
}

func (f *fakeGitHub) isLive(tok string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.live[tok]
	return ok
}

func (f *fakeGitHub) liveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.live)
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	for _, p := range []string{"Bearer ", "token "} {
		if s, ok := strings.CutPrefix(h, p); ok {
			return s
		}
	}
	return ""
}

func (f *fakeGitHub) fail(counter *int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if *counter == 0 {
		return false
	}
	if *counter > 0 {
		*counter--
	}
	return true
}

func (f *fakeGitHub) handleMint(w http.ResponseWriter, r *http.Request) {
	_, err := jwt.Parse(bearer(r), func(*jwt.Token) (any, error) { return &f.key.PublicKey, nil },
		jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer("123"))
	if err != nil {
		http.Error(w, "bad app jwt: "+err.Error(), http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	status, hdr, body := f.mintStatus, f.mintHeader, f.mintBody
	f.mu.Unlock()
	if status != 0 {
		for k, v := range hdr {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
		return
	}
	if f.fail(&f.failMint) {
		http.Error(w, "boom", http.StatusInternalServerError)
		return
	}
	var req mintReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.seq++
	tok := fmt.Sprintf("ghs_fake%d", f.seq)
	exp := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	f.live[tok] = exp
	f.mints = append(f.mints, req)
	f.minted = append(f.minted, tok)
	f.perms[tok] = req.Permissions
	f.mu.Unlock()
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{"token": tok, "expires_at": exp.Format(time.RFC3339)})
}

func (f *fakeGitHub) handleRevoke(w http.ResponseWriter, r *http.Request) {
	tok := bearer(r)
	if f.stallRevoke {
		<-r.Context().Done()
		return
	}
	if f.revokeSeen != nil {
		f.revokeSeen <- struct{}{}
		<-f.revokeGate
	}
	if f.fail(&f.failRevoke) {
		http.Error(w, "boom", http.StatusInternalServerError)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.live[tok]; !ok {
		http.Error(w, "bad credentials", http.StatusUnauthorized)
		return
	}
	delete(f.live, tok)
	f.revoked = append(f.revoked, tok)
	w.WriteHeader(http.StatusNoContent)
}

// api wraps a handler with the live-token check and the call log.
func (f *fakeGitHub) api(h func(http.ResponseWriter, *http.Request, []byte)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !f.isLive(bearer(r)) {
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		if l := f.limit; l != nil {
			if l.notALimit {
				w.Header().Set("X-RateLimit-Remaining", "4000")
				http.Error(w, `{"message":"Resource not accessible by integration"}`, http.StatusForbidden)
				return
			}
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(l.reset.Unix(), 10))
			http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
			return
		}
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		w.Header().Set("X-RateLimit-Remaining", "4000")
		h(w, r, body)
	}
}

func (f *fakeGitHub) prJSON(p *fakePR) map[string]any {
	return map[string]any{
		"number": p.Number, "node_id": fmt.Sprintf("PR_node%d", p.Number),
		"html_url": fmt.Sprintf("https://github.com/o/r/pull/%d", p.Number),
		"head":     map[string]any{"ref": p.HeadRef, "sha": f.prHeadSHA(p), "repo": map[string]any{"id": p.RepoID}},
		"base":     map[string]any{"ref": p.Base},
		"title":    p.Title,
		"draft":    p.Draft,
		"state":    map[bool]string{true: "closed", false: "open"}[p.Closed || p.Merged],
		"merged":   p.Merged,
	}
}

func (f *fakeGitHub) addPR(headRef string, repoID int64) *fakePR {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := &fakePR{Number: len(f.prs) + 1, HeadRef: headRef, RepoID: repoID, Title: "t", Body: "b", Base: "main"}
	f.prs[p.Number] = p
	return p
}

func (f *fakeGitHub) pr(r *http.Request) *fakePR {
	var n int
	fmt.Sscan(r.PathValue("n"), &n)
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prs[n]
}

func (f *fakeGitHub) getPR(w http.ResponseWriter, r *http.Request, _ []byte) {
	p := f.pr(r)
	if p == nil {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	p.gets++
	moved := p.MoveAfter > 0 && p.gets > p.MoveAfter
	f.mu.Unlock()
	out := f.prJSON(p)
	if moved {
		out["head"].(map[string]any)["sha"] = "moved-head"
	}
	json.NewEncoder(w).Encode(out)
}

// mergePR is the REST merge: sha must be the head, a merge queue refuses it.
func (f *fakeGitHub) mergePR(w http.ResponseWriter, r *http.Request, body []byte) {
	var in struct {
		SHA         string `json:"sha"`
		MergeMethod string `json:"merge_method"`
	}
	json.Unmarshal(body, &in)
	p := f.pr(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case p == nil:
		http.NotFound(w, r)
	case p.Queue:
		http.Error(w, `{"message":"Changes must be made through the merge queue"}`, http.StatusMethodNotAllowed)
	case in.SHA != p.HeadSHA:
		http.Error(w, `{"message":"Head branch was modified. Review and try the merge again."}`, http.StatusConflict)
	default:
		p.Merged, p.MergeMethod = true, in.MergeMethod
		json.NewEncoder(w).Encode(map[string]any{"merged": true, "sha": "merge1"})
	}
}

func (f *fakeGitHub) createPR(w http.ResponseWriter, r *http.Request, body []byte) {
	var in struct {
		Title, Body, Head, Base string
		Draft                   bool
	}
	json.Unmarshal(body, &in)
	repoID := int64(42) // o/r, unless the test registered the repository in repoIDs
	f.mu.Lock()
	if id, ok := f.repoIDs[r.PathValue("owner")+"/"+r.PathValue("repo")]; ok {
		repoID = id
	}
	f.mu.Unlock()
	p := f.addPR(in.Head, repoID)
	f.mu.Lock()
	p.Title, p.Body, p.Base, p.Draft = in.Title, in.Body, in.Base, in.Draft
	f.mu.Unlock()
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(f.prJSON(p))
}

func (f *fakeGitHub) editPR(w http.ResponseWriter, r *http.Request, body []byte) {
	var in map[string]any
	json.Unmarshal(body, &in)
	p := f.pr(r)
	f.mu.Lock()
	for k, v := range in {
		switch k {
		case "title":
			p.Title, _ = v.(string)
		case "body":
			p.Body, _ = v.(string)
		case "state":
			p.Closed = v == "closed"
		default:
			f.mu.Unlock()
			http.Error(w, "unexpected field "+k, http.StatusUnprocessableEntity)
			return
		}
	}
	f.mu.Unlock()
	json.NewEncoder(w).Encode(f.prJSON(p))
}

func (f *fakeGitHub) comment(w http.ResponseWriter, r *http.Request, body []byte) {
	var in struct{ Body string }
	json.Unmarshal(body, &in)
	p := f.pr(r)
	f.mu.Lock()
	refuse, drop := f.refuse, f.dropReply
	if !refuse {
		p.Comment = append(p.Comment, in.Body)
	}
	f.mu.Unlock()
	if refuse {
		http.Error(w, `{"message":"Validation Failed"}`, http.StatusUnprocessableEntity)
		return
	}
	if drop {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
		return
	}
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]any{"id": 1})
}

// fakePageSize is the most contexts one page of the ready gate's read holds.
const fakePageSize = 100

// readState answers the ready gate's query for one PR.
func (f *fakeGitHub) readState(w http.ResponseWriter, id, after string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.prs {
		if fmt.Sprintf("PR_node%d", p.Number) != id {
			continue
		}
		// Like GitHub, answer one page of at most fakePageSize contexts; the
		// cursor is the index of the first context on the next page.
		p.Reads++
		start := 0
		if after != "" {
			start, _ = strconv.Atoi(after)
		}
		start = min(start, len(p.Checks))
		end := min(start+fakePageSize, len(p.Checks))
		pageInfo := map[string]any{"hasNextPage": end < len(p.Checks), "endCursor": strconv.Itoa(end)}
		switch p.Pager {
		case "endless":
			pageInfo = map[string]any{"hasNextPage": true, "endCursor": strconv.Itoa(p.Reads)}
		case "stuck":
			pageInfo = map[string]any{"hasNextPage": true, "endCursor": "1"}
		case "nocursor":
			pageInfo = map[string]any{"hasNextPage": true, "endCursor": ""}
		}
		var nodes []map[string]any
		for _, c := range p.Checks[start:end] {
			n := map[string]any{"isRequired": c.Required}
			if c.StatusContext {
				n["__typename"], n["context"], n["state"] = "StatusContext", c.Name, c.State
			} else {
				n["__typename"], n["name"], n["conclusion"] = "CheckRun", c.Name, c.Conclusion
			}
			nodes = append(nodes, n)
		}
		mergeable := "MERGEABLE"
		if p.Conflicting {
			mergeable = "CONFLICTING"
		}
		if p.Mergeable != "" {
			mergeable = p.Mergeable
		}
		if p.StatusesForbidden {
			// GitHub names the denied status context: the path runs below the rollup.
			path := []any{"node", "commits", "nodes", 0, "commit", "statusCheckRollup", "contexts", "nodes", 0}
			if p.ForbiddenElsewhere {
				path = []any{"node", "commits", "nodes", 0, "commit", "author"}
			}
			json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"node": map[string]any{"mergeable": mergeable,
					"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"statusCheckRollup": nil}}}}}},
				"errors": []any{map[string]any{"type": "FORBIDDEN", "message": "Resource not accessible by integration",
					"path": path}},
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"node": map[string]any{"mergeable": mergeable,
			"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{
				"statusCheckRollup": map[string]any{"contexts": map[string]any{"pageInfo": pageInfo, "nodes": nodes}}}}}}}}})
		return
	}
	http.Error(w, "no such node", http.StatusNotFound)
}

// readSuites answers the ready gate's checks-only read: the check runs of the
// latest commit, with no commit statuses.
func (f *fakeGitHub) readSuites(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.prs {
		if fmt.Sprintf("PR_node%d", p.Number) != id {
			continue
		}
		p.Reads++
		var runs []map[string]any
		for _, c := range p.Checks {
			if !c.StatusContext {
				runs = append(runs, map[string]any{"name": c.Name, "conclusion": c.Conclusion, "isRequired": c.Required})
			}
		}
		mergeable := "MERGEABLE"
		if p.Conflicting {
			mergeable = "CONFLICTING"
		}
		if p.Mergeable != "" {
			mergeable = p.Mergeable
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"node": map[string]any{"mergeable": mergeable,
			"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{
				"checkSuites": map[string]any{
					"pageInfo": map[string]any{"hasNextPage": p.SuitesPaged},
					"nodes": []any{map[string]any{"checkRuns": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false}, "nodes": runs}}}}}}}}}}})
		return
	}
	http.Error(w, "no such node", http.StatusNotFound)
}

// graphql knows the ready gate's read and two mutations, the only way GitHub marks a PR ready or draft.
func (f *fakeGitHub) graphql(w http.ResponseWriter, _ *http.Request, body []byte) {
	var in struct {
		Query     string
		Variables map[string]string
	}
	json.Unmarshal(body, &in)
	if strings.Contains(in.Query, "statusCheckRollup") {
		f.readState(w, in.Variables["id"], in.Variables["after"])
		return
	}
	if strings.Contains(in.Query, "checkSuites") {
		f.readSuites(w, in.Variables["id"])
		return
	}
	if strings.Contains(in.Query, "mergeQueue {") {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range f.prs {
			if fmt.Sprintf("PR_node%d", p.Number) == in.Variables["id"] {
				var q any
				if p.Queue {
					q = map[string]any{"id": "MQ1"}
				}
				json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"node": map[string]any{"mergeQueue": q}}})
				return
			}
		}
		http.Error(w, "no such node", http.StatusNotFound)
		return
	}
	if strings.Contains(in.Query, "enqueuePullRequest") {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range f.prs {
			if fmt.Sprintf("PR_node%d", p.Number) != in.Variables["id"] {
				continue
			}
			if in.Variables["oid"] != p.HeadSHA {
				w.Write([]byte(`{"errors":[{"message":"Head branch was modified"}]}`))
				return
			}
			p.Enqueued = true
			w.Write([]byte(`{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"id":"MQE1"}}}}`))
			return
		}
		http.Error(w, "no such node", http.StatusNotFound)
		return
	}
	mutation := "markPullRequestReadyForReview"
	if strings.Contains(in.Query, "convertPullRequestToDraft") {
		mutation = "convertPullRequestToDraft"
	} else if !strings.Contains(in.Query, mutation) {
		http.Error(w, "unexpected query", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	reply := f.gqlReply
	for _, p := range f.prs {
		if fmt.Sprintf("PR_node%d", p.Number) == in.Variables["id"] {
			if mutation == "convertPullRequestToDraft" {
				p.Draft, p.Ready = true, false
			} else {
				p.Ready = true
			}
		}
	}
	f.mu.Unlock()
	if reply == "" {
		reply = `{"data":{"` + mutation + `":{"pullRequest":{"id":"` + in.Variables["id"] + `"}}}}`
	}
	w.Write([]byte(reply))
}

// writeCalls lists the authorized calls that change something on GitHub.
func (f *fakeGitHub) writeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if !strings.HasPrefix(c, "GET ") {
			out = append(out, c)
		}
	}
	return out
}

// prHeadSHA is the head the PR JSON reports: HeadSHA when set, else headSHA.
func (f *fakeGitHub) prHeadSHA(p *fakePR) string {
	if p.HeadSHA != "" {
		return p.HeadSHA
	}
	return f.headSHA(p)
}

func (f *fakeGitHub) headSHA(p *fakePR) string {
	if p.Sha != "" {
		return p.Sha
	}
	return fmt.Sprintf("sha-%d", p.Number)
}

func (f *fakeGitHub) addRun(headSHA, conclusion string, attempt int) *fakeRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	run := &fakeRun{ID: int64(1000 + len(f.runs)), HeadSHA: headSHA, Status: "completed", Conclusion: conclusion, Attempt: attempt}
	if conclusion == "" {
		run.Status = "in_progress"
	}
	f.runs[run.ID] = run
	return run
}

func (f *fakeGitHub) listRuns(w http.ResponseWriter, r *http.Request, _ []byte) {
	sha := r.URL.Query().Get("head_sha")
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, run := range f.runs {
		if sha != "" && run.HeadSHA != sha {
			continue
		}
		out = append(out, map[string]any{"id": run.ID, "head_sha": run.HeadSHA, "status": run.Status,
			"conclusion": run.Conclusion, "run_attempt": run.Attempt, "name": "ci"})
	}
	json.NewEncoder(w).Encode(map[string]any{"total_count": len(out), "workflow_runs": out})
}

func (f *fakeGitHub) rerunFailed(w http.ResponseWriter, r *http.Request, _ []byte) {
	var id int64
	fmt.Sscan(r.PathValue("id"), &id)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.perms[bearer(r)]["actions"] != "write" {
		http.Error(w, `{"message":"Resource not accessible by integration"}`, http.StatusForbidden)
		return
	}
	run := f.runs[id]
	if run == nil {
		http.NotFound(w, r)
		return
	}
	if f.rerunDrop {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
		return
	}
	if f.rerunStatus != 0 {
		http.Error(w, `{"message":"nope"}`, f.rerunStatus)
		return
	}
	run.Reran++
	run.Attempt++
	run.Status, run.Conclusion = "in_progress", ""
	w.WriteHeader(http.StatusCreated)
	w.Write([]byte("{}"))
}

// listPRs answers GET /pulls?head=owner:branch&state=open.
func (f *fakeGitHub) listPRs(w http.ResponseWriter, r *http.Request, _ []byte) {
	_, branch, _ := strings.Cut(r.URL.Query().Get("head"), ":")
	f.mu.Lock()
	var prs []*fakePR
	for _, p := range f.prs {
		if p.HeadRef == branch && !p.Closed && !p.Merged {
			prs = append(prs, p)
		}
	}
	f.mu.Unlock()
	out := []map[string]any{}
	for _, p := range prs {
		out = append(out, f.prJSON(p))
	}
	json.NewEncoder(w).Encode(out)
}
