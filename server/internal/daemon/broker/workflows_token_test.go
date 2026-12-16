package broker

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// CHE-13226: a push that an exception lets change .github/workflows needs a
// token with workflows:write. Only the server can bind that token to the
// exception; every other push keeps the plain contents:write token.

// workflowsSource is a server token source that can also mint for an exception.
type workflowsSource struct {
	fakeServerTokenSource
	refs     []ExceptionRef // the pushes the token was minted for
	authed   []ExceptionRef // the pushes the server was told about
	authErr  error          // the server refuses the push
	err      error          // GitHub refuses the mint
	sequence []string       // "authorize" and "mint", in order
}

func (s *workflowsSource) AuthorizePush(_ context.Context, _ int64, ex ExceptionRef) error {
	s.sequence = append(s.sequence, "authorize")
	if s.authErr != nil {
		return s.authErr
	}
	s.authed = append(s.authed, ex)
	return nil
}

func (s *workflowsSource) MintForException(ctx context.Context, repoID int64, perms map[string]string, ex ExceptionRef) (string, time.Time, GitIdentity, error) {
	s.sequence = append(s.sequence, "mint")
	s.refs = append(s.refs, ex)
	if s.err != nil {
		return "", time.Time{}, GitIdentity{}, s.err
	}
	grant, err := s.issuer.mint(ctx, repoID, perms)
	return grant.token, grant.expires, grant.identity, err
}

// workflowsRig is a token rig whose exception covers paths on the head commit.
func workflowsRig(t *testing.T, tokens func(issuer *Tokens) TokenSource, paths ...string) (*rig, *fakeGitHub) {
	t.Helper()
	var r *rig
	r, f, _ := tokenRig(t, func(p *Pin) {
		issuer := p.Tokens
		p.Tokens = &Tokens{APIBase: issuer.APIBase, Source: tokens(issuer)}
		p.Exceptions = func(context.Context) ([]Exception, error) {
			return []Exception{{ID: "g1", Repo: p.Repo, Ref: p.Ref, SHA: r.headSHA(t), Paths: paths, ExpiresAt: time.Now().Add(time.Hour)}}, nil
		}
	})
	return r, f
}

func TestWorkflowsExceptionMintsBoundWorkflowsToken(t *testing.T) {
	t.Parallel()
	var src *workflowsSource
	r, f := workflowsRig(t, func(i *Tokens) TokenSource {
		src = &workflowsSource{fakeServerTokenSource: fakeServerTokenSource{issuer: i}}
		return src
	}, ".github/workflows/**")
	r.write(t, ".github/workflows/ci.yml", "on: push\n")
	if code, body := r.pushStatus(t); code != http.StatusOK {
		t.Fatalf("status %d (%s), want 200", code, body)
	}
	want := []ExceptionRef{{ID: "g1", Branch: strings.TrimPrefix(r.pin.Ref, "refs/heads/"), HeadSHA: r.headSHA(t), Paths: []string{".github/workflows/ci.yml"}}}
	if !reflect.DeepEqual(src.refs, want) || !reflect.DeepEqual(src.authed, want) {
		t.Fatalf("minted for %+v, authorized %+v, want both %+v", src.refs, src.authed, want)
	}
	if !reflect.DeepEqual(src.sequence, []string{"authorize", "mint"}) {
		t.Fatalf("sequence %v, want the push authorized, then the token minted", src.sequence)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	plain := mintReq{RepositoryIDs: []int64{42}, Permissions: map[string]string{"contents": "write"}}
	wide := mintReq{RepositoryIDs: []int64{42}, Permissions: map[string]string{"contents": "write", "workflows": "write"}}
	if len(f.mints) != 2 || !reflect.DeepEqual(f.mints[0], plain) || !reflect.DeepEqual(f.mints[1], wide) {
		t.Fatalf("mint requests %+v, want the plain token then one workflows token for the one repository", f.mints)
	}
	if len(f.revoked) != 2 || len(f.live) != 0 {
		t.Fatalf("minted %v, revoked %v: the workflows token must be revoked with the push", f.minted, f.revoked)
	}
}

func TestExceptionWithoutWorkflowPathKeepsPlainToken(t *testing.T) {
	t.Parallel()
	var src *workflowsSource
	r, f := workflowsRig(t, func(i *Tokens) TokenSource {
		src = &workflowsSource{fakeServerTokenSource: fakeServerTokenSource{issuer: i}}
		return src
	}, "AGENTS.md")
	r.write(t, "AGENTS.md", "reviewed\n")
	if code, body := r.pushStatus(t); code != http.StatusOK {
		t.Fatalf("status %d (%s), want 200", code, body)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(src.refs) != 0 || len(f.mints) != 1 || f.mints[0].Permissions["workflows"] != "" {
		t.Fatalf("exception refs %+v, mints %+v: a push that changes no workflow path must not ask for workflows", src.refs, f.mints)
	}
}

func TestWorkflowsPushRefusedWhenSourceCannotBindException(t *testing.T) {
	t.Parallel()
	r, f := workflowsRig(t, func(i *Tokens) TokenSource { return fakeServerTokenSource{issuer: i} }, ".github/workflows/**")
	r.write(t, ".github/workflows/ci.yml", "on: push\n")
	code, body := r.pushStatus(t)
	if code != http.StatusForbidden || !strings.Contains(body, codeWorkflowsNotAuthorized) || strings.Contains(body, codeWorkflowsPermission) {
		t.Fatalf("status %d (%s), want 403 %s, not the permission code", code, body, codeWorkflowsNotAuthorized)
	}
	if got := r.remoteRef(t, r.pin.Ref); got != "" {
		t.Fatalf("refused push changed the remote ref to %s", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.mints {
		if m.Permissions["workflows"] != "" {
			t.Fatalf("mint %+v carries workflows without a server source", m)
		}
	}
}

func TestWorkflowsPermissionRefusalIsActionable(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err      *UpstreamError
		wantCode string
		wantAct  bool
	}{
		"confirmed permission refusal": {&UpstreamError{Status: http.StatusUnprocessableEntity, Reason: reasonPermissions, Message: "The permissions requested are not granted to this installation."}, codeWorkflowsPermission, true},
		"bare 403":                     {&UpstreamError{Status: http.StatusForbidden, Message: "Resource not accessible by integration"}, codeForbidden, false},
		"bare 422":                     {&UpstreamError{Status: http.StatusUnprocessableEntity, Message: "Validation Failed"}, codeUpstream, false},
		"repository ids refusal":       {&UpstreamError{Status: http.StatusUnprocessableEntity, Reason: "repository_ids", Message: "repository not found"}, codeUpstream, false},
		"rate limit":                   {&UpstreamError{Status: http.StatusForbidden, Reason: "rate_limit", Limited: true, Message: "rate limit"}, codeRateLimited, false},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := workflowsRig(t, func(i *Tokens) TokenSource {
				return &workflowsSource{fakeServerTokenSource: fakeServerTokenSource{issuer: i}, err: tc.err}
			}, ".github/workflows/**")
			r.write(t, ".github/workflows/ci.yml", "on: push\n")
			code, body := r.pushStatus(t)
			if code < 400 || !strings.Contains(body, tc.wantCode) {
				t.Fatalf("status %d (%s), want a refusal naming %s", code, body, tc.wantCode)
			}
			if got := strings.Contains(body, "Workflows: Read and write"); got != tc.wantAct {
				t.Fatalf("body %q names the App permission = %t, want %t: only a confirmed permission refusal says it", body, got, tc.wantAct)
			}
			if got := r.remoteRef(t, r.pin.Ref); got != "" {
				t.Fatalf("refused push changed the remote ref to %s", got)
			}
		})
	}
}

func TestNoWorkflowsTokenWhenAnotherProtectedPathIsUncovered(t *testing.T) {
	t.Parallel()
	var src *workflowsSource
	r, f := workflowsRig(t, func(i *Tokens) TokenSource {
		src = &workflowsSource{fakeServerTokenSource: fakeServerTokenSource{issuer: i}}
		return src
	}, ".github/workflows/**")
	r.write(t, ".github/workflows/ci.yml", "on: push\n")
	r.write(t, "AGENTS.md", "not approved\n")
	if code, body := r.pushStatus(t); code != http.StatusForbidden {
		t.Fatalf("status %d (%s), want 403", code, body)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(src.refs) != 0 {
		t.Fatalf("workflows token requested %+v for a push the protected-path check refused", src.refs)
	}
}

func TestWorkflowsPathsCoveredByTwoExceptionsAreRefused(t *testing.T) {
	t.Parallel()
	var src *workflowsSource
	var r *rig
	r, _, _ = tokenRig(t, func(p *Pin) {
		issuer := p.Tokens
		src = &workflowsSource{fakeServerTokenSource: fakeServerTokenSource{issuer: issuer}}
		p.Tokens = &Tokens{APIBase: issuer.APIBase, Source: src}
		p.Exceptions = func(context.Context) ([]Exception, error) {
			sha := r.headSHA(t)
			exp := time.Now().Add(time.Hour)
			return []Exception{
				{ID: "g1", Repo: p.Repo, Ref: p.Ref, SHA: sha, Paths: []string{".github/workflows/a.yml"}, ExpiresAt: exp},
				{ID: "g2", Repo: p.Repo, Ref: p.Ref, SHA: sha, Paths: []string{".github/workflows/b.yml"}, ExpiresAt: exp},
			}, nil
		}
	})
	r.write(t, ".github/workflows/a.yml", "on: push\n")
	r.write(t, ".github/workflows/b.yml", "on: push\n")
	if code, body := r.pushStatus(t); code != http.StatusForbidden || len(src.refs) != 0 || len(src.authed) != 0 || !strings.Contains(body, codeWorkflowsInvalid) || strings.Contains(body, codeWorkflowsPermission) {
		t.Fatalf("status %d (%s) refs %+v authorized %+v, want 403 %s without a server call", code, body, src.refs, src.authed, codeWorkflowsInvalid)
	}
	if got := r.remoteRef(t, r.pin.Ref); got != "" {
		t.Fatalf("refused push changed the remote ref to %s", got)
	}
}

func TestServerRefusalOfTheWorkflowsPushMintsNothing(t *testing.T) {
	t.Parallel()
	var src *workflowsSource
	r, f := workflowsRig(t, func(i *Tokens) TokenSource {
		src = &workflowsSource{fakeServerTokenSource: fakeServerTokenSource{issuer: i}, authErr: errors.New("server refused the workflows push: the protected-path exception covers another commit")}
		return src
	}, ".github/workflows/**")
	r.write(t, ".github/workflows/ci.yml", "on: push\n")
	code, body := r.pushStatus(t)
	if code != http.StatusForbidden || !strings.Contains(body, codeWorkflowsNotAuthorized) || strings.Contains(body, codeWorkflowsPermission) {
		t.Fatalf("status %d (%s), want 403 %s and not the permission code", code, body, codeWorkflowsNotAuthorized)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(src.refs) != 0 || len(f.mints) != 1 {
		t.Fatalf("minted for %+v, mint requests %+v: a refused authorization must mint no workflows token", src.refs, f.mints)
	}
	if got := r.remoteRef(t, r.pin.Ref); got != "" {
		t.Fatalf("refused push changed the remote ref to %s", got)
	}
}

// A refused authorization or mint comes before the write: the elevated
// operation reports aborted, never an unknown remote write.
func TestWorkflowsRefusalAbortsTheOperationBeforeTheWrite(t *testing.T) {
	t.Parallel()
	for name, src := range map[string]func(*Tokens) *workflowsSource{
		"server refuses the push": func(i *Tokens) *workflowsSource {
			return &workflowsSource{fakeServerTokenSource: fakeServerTokenSource{issuer: i}, authErr: errors.New("refused")}
		},
		"github refuses the mint": func(i *Tokens) *workflowsSource {
			return &workflowsSource{fakeServerTokenSource: fakeServerTokenSource{issuer: i}, err: &UpstreamError{Status: http.StatusUnprocessableEntity, Reason: reasonPermissions}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := &fakeAuthority{}
			var r *rig
			r, _, _ = tokenRig(t, func(p *Pin) {
				issuer := p.Tokens
				p.Tokens = &Tokens{APIBase: issuer.APIBase, Source: src(issuer)}
				p.Elevation = &Elevation{Authority: a, Scope: "repo_write:42", ReportFor: 100 * time.Millisecond}
				p.Exceptions = func(context.Context) ([]Exception, error) {
					return []Exception{{ID: "g1", Repo: p.Repo, Ref: p.Ref, SHA: r.headSHA(t), Paths: []string{".github/workflows/**"}, ExpiresAt: time.Now().Add(time.Hour)}}, nil
				}
			})
			r.write(t, ".github/workflows/ci.yml", "on: push\n")
			if code, body := r.pushStatus(t); code != http.StatusForbidden {
				t.Fatalf("status %d (%s), want 403", code, body)
			}
			if res := a.results(); len(res) != 1 || res[0] != "aborted" {
				t.Fatalf("reported %v, want one aborted: the write never started", res)
			}
			if got := r.remoteRef(t, r.pin.Ref); got != "" {
				t.Fatalf("refused push changed the remote ref to %s", got)
			}
		})
	}
}
