package broker

import (
	"context"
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
	refs []ExceptionRef
	err  error
}

func (s *workflowsSource) MintForException(ctx context.Context, repoID int64, perms map[string]string, ex ExceptionRef) (string, time.Time, GitIdentity, error) {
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
	if want := []ExceptionRef{{ID: "g1", Branch: strings.TrimPrefix(r.pin.Ref, "refs/heads/")}}; !reflect.DeepEqual(src.refs, want) {
		t.Fatalf("exception refs %+v, want %+v", src.refs, want)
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
	if code != http.StatusForbidden || !strings.Contains(body, "workflows token") {
		t.Fatalf("status %d (%s), want 403 naming the workflows token", code, body)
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
	refusal := &UpstreamError{Status: http.StatusUnprocessableEntity, Message: "The permissions requested are not granted to this installation."}
	r, _ := workflowsRig(t, func(i *Tokens) TokenSource {
		return &workflowsSource{fakeServerTokenSource: fakeServerTokenSource{issuer: i}, err: refusal}
	}, ".github/workflows/**")
	r.write(t, ".github/workflows/ci.yml", "on: push\n")
	code, body := r.pushStatus(t)
	if code != http.StatusForbidden || !strings.Contains(body, codeWorkflowsPermission) || !strings.Contains(body, "Workflows: Read and write") {
		t.Fatalf("status %d (%s), want 403 %s naming the App permission", code, body, codeWorkflowsPermission)
	}
	if got := r.remoteRef(t, r.pin.Ref); got != "" {
		t.Fatalf("refused push changed the remote ref to %s", got)
	}
}
