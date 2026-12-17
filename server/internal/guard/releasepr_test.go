package guard

import (
	"strings"
	"testing"
)

// CHE-12378: no agent merges or closes a release/* PR of a protected org (a
// policy setting). The product team releases with `/build release`.

func releasePolicy() *Policy {
	p := DefaultPolicy()
	p.ReleaseGuard = &ReleaseGuard{Orgs: []string{"acme-studio"}}
	return p
}

func releaseFake(repo, head string) *fakeEnv {
	f := newFake()
	f.prs = []*fakePR{{Number: 51, Repo: repo, HeadOwner: strings.Split(repo, "/")[0], HeadRef: head, Base: "main", Title: "Release 1.0.7 [merge]"}}
	return f
}

const protectedRepo = "acme-studio/app-one"

func TestReleasePRMergeAndCloseAreRefused(t *testing.T) {
	calls := [][]string{
		{"pr", "merge", "51"},
		{"pr", "merge", "51", "--squash", "--admin"},
		{"pr", "merge", "--auto", "--merge", "51"},
		{"pr", "merge", "-m", "51"},
		{"pr", "merge", "--subject", "x y", "51"},
		{"pr", "merge", "-t", "x y", "-b", "body", "51"},
		{"pr", "merge", "https://github.com/acme-studio/app-one/pull/51"},
		{"pr", "merge", "51", "-R", protectedRepo},
		{"pr", "merge", "51", "--repo=" + protectedRepo},
		{"pr", "merge"}, // current branch's PR
		{"pr", "close", "51"},
		{"pr", "close", "51", "--comment", "done", "--delete-branch"},
		{"pr", "close", "-c", "done", "51"},
		{"pr", "close", "-d", "51"},
	}
	for _, args := range calls {
		f := releaseFake(protectedRepo, "release/1.0.7")
		code, _, errs := run(t, f, releasePolicy(), args...)
		if code != 2 || len(f.streamed) != 0 {
			t.Errorf("%v: want refusal, got exit %d streamed %v", args, code, f.streamed)
		}
		for _, want := range []string{"CHE-12378", "/build release", "release/1.0.7"} {
			if !strings.Contains(errs, want) {
				t.Errorf("%v: refusal %q should contain %q", args, errs, want)
			}
		}
	}
}

func TestReleasePRAPIMergeAndCloseAreRefusedWithReleaseMessage(t *testing.T) {
	calls := [][]string{
		{"api", "-X", "PUT", "repos/acme-studio/app-one/pulls/51/merge"},
		{"api", "--method", "PUT", "/repos/acme-studio/app-one/pulls/51/merge", "-f", "merge_method=squash"},
		{"api", "-X", "PATCH", "repos/acme-studio/app-one/pulls/51", "-f", "state=closed"},
		{"api", "-X", "PATCH", "repos/acme-studio/app-one/pulls/51", "-F", "state=closed"},
		{"api", "-X", "PATCH", "repos/acme-studio/app-one/pulls/51", "--raw-field", "state=closed"},
		{"api", "-X", "PATCH", "repos/acme-studio/app-one/issues/51", "-f", "state=closed"},
		{"api", "-X", "PATCH", "repos/acme-studio/app-one/pulls/51", "--input", "body.json"},
		{"api", "-X", "PUT", "repos/{owner}/{repo}/pulls/51/merge"},
	}
	for _, args := range calls {
		f := releaseFake(protectedRepo, "release/1.0.7")
		f.defaultRepo = protectedRepo
		code, _, errs := run(t, f, releasePolicy(), args...)
		if code != 2 || len(f.streamed) != 0 {
			t.Errorf("%v: want refusal, got exit %d streamed %v", args, code, f.streamed)
		}
		for _, want := range []string{"CHE-12378", "/build release"} {
			if !strings.Contains(errs, want) {
				t.Errorf("%v: refusal %q should contain %q", args, errs, want)
			}
		}
	}
}

func TestReleasePRRefusalHoldsWithoutTheGhPRPlugin(t *testing.T) {
	// The rule is compiled in: a stored policy that drops or changes plugins
	// cannot open it.
	for _, args := range [][]string{
		{"pr", "merge", "51"},
		{"pr", "close", "51"},
		{"api", "-X", "PUT", "repos/acme-studio/app-one/pulls/51/merge"},
	} {
		f := releaseFake(protectedRepo, "release/1.0.7")
		code, _, _ := run(t, f, &Policy{Version: 1, ReleaseGuard: &ReleaseGuard{Orgs: []string{"acme-studio"}}}, args...)
		if code != 2 || len(f.streamed) != 0 {
			t.Errorf("%v: exit %d streamed %v", args, code, f.streamed)
		}
	}
}

func TestReleasePRAliasIsRefused(t *testing.T) {
	f := releaseFake(protectedRepo, "release/1.0.7")
	f.aliases["land"] = "pr merge"
	code, _, _ := run(t, f, releasePolicy(), "land", "51")
	if code != 2 || len(f.streamed) != 0 {
		t.Errorf("exit %d streamed %v", code, f.streamed)
	}
}

func TestNonReleasePRInProtectedOrgMergeAndCloseAreAllowed(t *testing.T) {
	for _, head := range []string{"agent/e5-engineer/che-1-abc", "feature/release", "releases/1.0", "hotfix/release/1"} {
		for _, args := range [][]string{
			{"pr", "merge", "51", "--squash"},
			{"pr", "close", "51", "--comment", "superseded"},
			{"api", "-X", "PUT", "repos/acme-studio/app-one/pulls/51/merge"},
		} {
			f := releaseFake(protectedRepo, head)
			code, _, errs := run(t, f, releasePolicy(), args...)
			if args[0] == "api" {
				// gh api writes to PRs stay refused by the gh-api plugin, but not as a release PR.
				if strings.Contains(errs, "CHE-12378") {
					t.Errorf("%s %v: refused as a release PR: %q", head, args, errs)
				}
				continue
			}
			if code != 0 || len(f.streamed) != 1 {
				t.Errorf("%s %v: want pass, got exit %d streamed %v errs %q", head, args, code, f.streamed, errs)
			}
		}
	}
}

func TestReleaseHeadInAnotherOrgIsAllowed(t *testing.T) {
	for _, repo := range []string{"cheese-work/multica", "acme-studio-fork/x", "other/acme-studio"} {
		for _, args := range [][]string{
			{"pr", "merge", "51", "--squash"},
			{"pr", "close", "51"},
		} {
			f := releaseFake(repo, "release/1.0.7")
			code, _, errs := run(t, f, releasePolicy(), args...)
			if code != 0 || len(f.streamed) != 1 {
				t.Errorf("%s %v: want pass, got exit %d streamed %v errs %q", repo, args, code, f.streamed, errs)
			}
		}
	}
}

func TestExplicitOtherOrgSkipsTheLookup(t *testing.T) {
	f := releaseFake("cheese-work/multica", "release/1.0.7")
	f.viewFails = true
	code, _, errs := run(t, f, releasePolicy(), "pr", "merge", "51", "-R", "cheese-work/multica")
	if code != 0 || len(f.streamed) != 1 || f.callsWith("pr view") != 0 {
		t.Errorf("exit %d streamed %v calls %v errs %q", code, f.streamed, f.calls, errs)
	}
}

func TestReleasePRLookupFailureRefusesProtectedMergeAndClose(t *testing.T) {
	for _, args := range [][]string{{"pr", "merge", "51"}, {"pr", "close", "51"}} {
		f := releaseFake(protectedRepo, "feature/x")
		f.viewFails = true
		code, _, errs := run(t, f, releasePolicy(), args...)
		if code != 2 || len(f.streamed) != 0 || !strings.Contains(errs, "retry") {
			t.Errorf("%v: exit %d streamed %v errs %q", args, code, f.streamed, errs)
		}
	}
}

func TestReleasePRAllowsEverythingElseOnAReleasePR(t *testing.T) {
	// The product team starts a release with a comment on the PR; reading and
	// commenting must keep working for agents.
	for _, args := range [][]string{
		{"pr", "view", "51"},
		{"pr", "comment", "51", "--body", "/build release"},
		{"pr", "checks", "51"},
		{"pr", "diff", "51"},
		{"pr", "reopen", "51"},
		{"api", "repos/acme-studio/app-one/pulls/51"},
	} {
		f := releaseFake(protectedRepo, "release/1.0.7")
		code, _, errs := run(t, f, releasePolicy(), args...)
		if strings.Contains(errs, "CHE-12378") {
			t.Errorf("%v: refused as a release merge or close: %q (exit %d)", args, errs, code)
		}
	}
}

func TestReleaseGuardIsOffWithoutPolicySetting(t *testing.T) {
	for _, args := range [][]string{{"pr", "merge", "51"}, {"pr", "close", "51"}} {
		f := releaseFake(protectedRepo, "release/1.0.7")
		code, _, errs := run(t, f, DefaultPolicy(), args...)
		if code != 0 || len(f.streamed) != 1 || f.callsWith("pr view") != 0 {
			t.Errorf("%v: want pass without lookup, got exit %d streamed %v calls %v errs %q", args, code, f.streamed, f.calls, errs)
		}
	}
}

func TestReleaseGuardCustomHeadPrefix(t *testing.T) {
	p := releasePolicy()
	p.ReleaseGuard.HeadPrefix = "rel/"
	f := releaseFake(protectedRepo, "rel/2.0")
	if code, _, _ := run(t, f, p, "pr", "merge", "51"); code != 2 || len(f.streamed) != 0 {
		t.Errorf("custom prefix: exit %d streamed %v", code, f.streamed)
	}
	f = releaseFake(protectedRepo, "release/2.0")
	if code, _, _ := run(t, f, p, "pr", "merge", "51"); code != 0 {
		t.Errorf("default prefix must not apply once replaced: exit %d", code)
	}
}

func TestParsePolicyReleaseGuard(t *testing.T) {
	ok := `{"version":1,"plugins":[],"release_pr_guard":{"orgs":["acme-studio"]}}`
	p, err := ParsePolicy([]byte(ok))
	if err != nil || p.ReleaseGuard == nil || !p.protectsRelease("ACME-studio/x") || p.protectsRelease("other/x") {
		t.Fatalf("parse: %v %+v", err, p)
	}
	for _, bad := range []string{
		`{"version":1,"plugins":[],"release_pr_guard":{"orgs":[]}}`,
		`{"version":1,"plugins":[],"release_pr_guard":{"orgs":["a/b"]}}`,
		`{"version":1,"plugins":[],"release_pr_guard":{"orgs":["a"],"head_prefix":"release"}}`,
		`{"version":1,"plugins":[],"release_pr_guard":{"orgs":["a"],"override":true}}`,
	} {
		if _, err := ParsePolicy([]byte(bad)); err == nil {
			t.Errorf("want error for %s", bad)
		}
	}
}
