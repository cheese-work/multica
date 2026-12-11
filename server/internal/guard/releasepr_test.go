package guard

import (
	"strings"
	"testing"
)

// CHE-12378: no agent merges or closes a tevo-studio release/* PR. The product
// team releases with `/build release`.

func releaseFake(repo, head string) *fakeEnv {
	f := newFake()
	f.prs = []*fakePR{{Number: 51, Repo: repo, HeadOwner: strings.Split(repo, "/")[0], HeadRef: head, Base: "main", Title: "Release 1.0.7 [merge]"}}
	return f
}

const tevoRelease = "tevo-studio/ev008-short-drama-1"

func TestReleasePRMergeAndCloseAreRefused(t *testing.T) {
	calls := [][]string{
		{"pr", "merge", "51"},
		{"pr", "merge", "51", "--squash", "--admin"},
		{"pr", "merge", "--auto", "--merge", "51"},
		{"pr", "merge", "-m", "51"},
		{"pr", "merge", "--subject", "x y", "51"},
		{"pr", "merge", "-t", "x y", "-b", "body", "51"},
		{"pr", "merge", "https://github.com/tevo-studio/ev008-short-drama-1/pull/51"},
		{"pr", "merge", "51", "-R", tevoRelease},
		{"pr", "merge", "51", "--repo=" + tevoRelease},
		{"pr", "merge"}, // current branch's PR
		{"pr", "close", "51"},
		{"pr", "close", "51", "--comment", "done", "--delete-branch"},
		{"pr", "close", "-c", "done", "51"},
		{"pr", "close", "-d", "51"},
	}
	for _, args := range calls {
		f := releaseFake(tevoRelease, "release/1.0.7")
		code, _, errs := run(t, f, DefaultPolicy(), args...)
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
		{"api", "-X", "PUT", "repos/tevo-studio/ev008-short-drama-1/pulls/51/merge"},
		{"api", "--method", "PUT", "/repos/tevo-studio/ev008-short-drama-1/pulls/51/merge", "-f", "merge_method=squash"},
		{"api", "-X", "PATCH", "repos/tevo-studio/ev008-short-drama-1/pulls/51", "-f", "state=closed"},
		{"api", "-X", "PATCH", "repos/tevo-studio/ev008-short-drama-1/pulls/51", "-F", "state=closed"},
		{"api", "-X", "PATCH", "repos/tevo-studio/ev008-short-drama-1/pulls/51", "--raw-field", "state=closed"},
		{"api", "-X", "PATCH", "repos/tevo-studio/ev008-short-drama-1/issues/51", "-f", "state=closed"},
		{"api", "-X", "PATCH", "repos/tevo-studio/ev008-short-drama-1/pulls/51", "--input", "body.json"},
		{"api", "-X", "PUT", "repos/{owner}/{repo}/pulls/51/merge"},
	}
	for _, args := range calls {
		f := releaseFake(tevoRelease, "release/1.0.7")
		f.defaultRepo = tevoRelease
		code, _, errs := run(t, f, DefaultPolicy(), args...)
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
		{"api", "-X", "PUT", "repos/tevo-studio/ev008-short-drama-1/pulls/51/merge"},
	} {
		f := releaseFake(tevoRelease, "release/1.0.7")
		code, _, _ := run(t, f, &Policy{Version: 1}, args...)
		if code != 2 || len(f.streamed) != 0 {
			t.Errorf("%v: exit %d streamed %v", args, code, f.streamed)
		}
	}
}

func TestReleasePRAliasIsRefused(t *testing.T) {
	f := releaseFake(tevoRelease, "release/1.0.7")
	f.aliases["land"] = "pr merge"
	code, _, _ := run(t, f, DefaultPolicy(), "land", "51")
	if code != 2 || len(f.streamed) != 0 {
		t.Errorf("exit %d streamed %v", code, f.streamed)
	}
}

func TestNonReleaseTevoPRMergeAndCloseAreAllowed(t *testing.T) {
	for _, head := range []string{"agent/e5-engineer/che-1-abc", "feature/release", "releases/1.0", "hotfix/release/1"} {
		for _, args := range [][]string{
			{"pr", "merge", "51", "--squash"},
			{"pr", "close", "51", "--comment", "superseded"},
			{"api", "-X", "PUT", "repos/tevo-studio/ev008-short-drama-1/pulls/51/merge"},
		} {
			f := releaseFake(tevoRelease, head)
			code, _, errs := run(t, f, DefaultPolicy(), args...)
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
	for _, repo := range []string{"cheese-work/multica", "tevo-studio-fork/x", "other/tevo-studio"} {
		for _, args := range [][]string{
			{"pr", "merge", "51", "--squash"},
			{"pr", "close", "51"},
		} {
			f := releaseFake(repo, "release/1.0.7")
			code, _, errs := run(t, f, DefaultPolicy(), args...)
			if code != 0 || len(f.streamed) != 1 {
				t.Errorf("%s %v: want pass, got exit %d streamed %v errs %q", repo, args, code, f.streamed, errs)
			}
		}
	}
}

func TestExplicitOtherOrgSkipsTheLookup(t *testing.T) {
	f := releaseFake("cheese-work/multica", "release/1.0.7")
	f.viewFails = true
	code, _, errs := run(t, f, DefaultPolicy(), "pr", "merge", "51", "-R", "cheese-work/multica")
	if code != 0 || len(f.streamed) != 1 || f.callsWith("pr view") != 0 {
		t.Errorf("exit %d streamed %v calls %v errs %q", code, f.streamed, f.calls, errs)
	}
}

func TestReleasePRLookupFailureRefusesTevoMergeAndClose(t *testing.T) {
	for _, args := range [][]string{{"pr", "merge", "51"}, {"pr", "close", "51"}} {
		f := releaseFake(tevoRelease, "feature/x")
		f.viewFails = true
		code, _, errs := run(t, f, DefaultPolicy(), args...)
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
		{"api", "repos/tevo-studio/ev008-short-drama-1/pulls/51"},
	} {
		f := releaseFake(tevoRelease, "release/1.0.7")
		code, _, errs := run(t, f, DefaultPolicy(), args...)
		if strings.Contains(errs, "CHE-12378") {
			t.Errorf("%v: refused as a release merge or close: %q (exit %d)", args, errs, code)
		}
	}
}
