package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/cibroker/mint"
	"github.com/multica-ai/multica/server/internal/integrations/ghsnapshot"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// shedReadsAdmitter refuses read tokens like a client below the floor does
// and records the kind of every request it sees.
type shedReadsAdmitter struct {
	kinds []ghsnapshot.BrokerTokenKind
	wait  time.Duration
	err   error
}

func (f *shedReadsAdmitter) AdmitBrokerToken(_ context.Context, _ int64, kind ghsnapshot.BrokerTokenKind) error {
	f.kinds = append(f.kinds, kind)
	if f.err != nil {
		return f.err
	}
	if kind == ghsnapshot.BrokerTokenRead {
		return &ghsnapshot.RateLimitError{RetryAfter: f.wait, Shed: true}
	}
	return nil
}

var (
	readPermissions     = map[string]string{"contents": "read", "pull_requests": "read", "issues": "read", "checks": "read", "actions": "read", "metadata": "read"}
	pushPermissions     = map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read"}
	identityPermissions = map[string]string{"metadata": "read"}
)

func TestDaemonGitHubTokenKind(t *testing.T) {
	for name, tc := range map[string]struct {
		perms map[string]string
		want  ghsnapshot.BrokerTokenKind
	}{
		"read set":       {readPermissions, ghsnapshot.BrokerTokenRead},
		"push set":       {pushPermissions, ghsnapshot.BrokerTokenWrite},
		"identity probe": {identityPermissions, ghsnapshot.BrokerTokenIdentity},
		"contents read":  {map[string]string{"contents": "read"}, ghsnapshot.BrokerTokenRead},
	} {
		if got := daemonGitHubTokenKind(tc.perms); got != tc.want {
			t.Errorf("%s: kind = %v, want %v", name, got, tc.want)
		}
	}
}

func mintFixture(admitter *shedReadsAdmitter) (*Handler, *recordingDaemonGitHubTokenMinter, []db.GithubInstallation) {
	minter := &recordingDaemonGitHubTokenMinter{token: daemonGitHubToken{Value: mint.Secret("ghs_x"), ExpiresAt: time.Now().Add(time.Hour), BotLogin: "app[bot]"}}
	h := &Handler{githubDaemonTokenMinter: minter, githubTokenAdmitter: admitter}
	return h, minter, []db.GithubInstallation{{InstallationID: 7, AccountLogin: "acme"}}
}

func TestMintDaemonGitHubTokenShedsReadsWithoutMinting(t *testing.T) {
	admitter := &shedReadsAdmitter{wait: 90 * time.Second}
	h, minter, installs := mintFixture(admitter)
	res := h.mintDaemonGitHubToken(context.Background(), installs, []string{"acme/repo"}, 1, readPermissions)
	if res.minted || res.shedWait != 90*time.Second || len(res.attempts) != 0 {
		t.Fatalf("result = %+v, want a 90s shed and no attempts", res)
	}
	if minter.calls != 0 {
		t.Fatalf("minter was called %d times for a shed read token, want 0", minter.calls)
	}
}

func TestMintDaemonGitHubTokenNeverShedsWriteOrIdentityTokens(t *testing.T) {
	for name, perms := range map[string]map[string]string{"push": pushPermissions, "identity": identityPermissions} {
		admitter := &shedReadsAdmitter{wait: time.Minute}
		h, minter, installs := mintFixture(admitter)
		res := h.mintDaemonGitHubToken(context.Background(), installs, []string{"acme/repo"}, 1, perms)
		if !res.minted || minter.calls != 1 || res.shedWait != 0 {
			t.Fatalf("%s token below the floor: %+v calls=%d, want it minted", name, res, minter.calls)
		}
	}
}

func TestMintDaemonGitHubTokenFallsThroughToAnInstallationWithQuota(t *testing.T) {
	// Only the first installation is shed; the second one mints.
	admitter := &perInstallationAdmitter{shed: map[int64]bool{7: true}}
	minter := &recordingDaemonGitHubTokenMinter{token: daemonGitHubToken{Value: mint.Secret("ghs_x"), BotLogin: "app[bot]"}}
	h := &Handler{githubDaemonTokenMinter: minter, githubTokenAdmitter: admitter}
	installs := []db.GithubInstallation{{InstallationID: 7, AccountLogin: "acme"}, {InstallationID: 8, AccountLogin: "acme"}}
	res := h.mintDaemonGitHubToken(context.Background(), installs, []string{"acme/repo"}, 1, readPermissions)
	if !res.minted || minter.installationID != 8 {
		t.Fatalf("result = %+v installation=%d, want a token from installation 8", res, minter.installationID)
	}
}

type perInstallationAdmitter struct{ shed map[int64]bool }

func (p *perInstallationAdmitter) AdmitBrokerToken(_ context.Context, id int64, _ ghsnapshot.BrokerTokenKind) error {
	if p.shed[id] {
		return &ghsnapshot.RateLimitError{RetryAfter: time.Minute, Shed: true}
	}
	return nil
}

func TestMintDaemonGitHubTokenAdmitsWhenTheGateFailsOrIsAbsent(t *testing.T) {
	h, minter, installs := mintFixture(&shedReadsAdmitter{err: errors.New("boom")})
	if res := h.mintDaemonGitHubToken(context.Background(), installs, []string{"acme/repo"}, 1, readPermissions); !res.minted || minter.calls != 1 {
		t.Fatalf("a non-shed gate error must admit: %+v", res)
	}
	h, minter, installs = mintFixture(nil)
	h.githubTokenAdmitter = nil
	if res := h.mintDaemonGitHubToken(context.Background(), installs, []string{"acme/repo"}, 1, readPermissions); !res.minted || minter.calls != 1 {
		t.Fatalf("no gate must admit: %+v", res)
	}
}

func TestWriteDaemonTokenShedAnswers429WithRetryAfter(t *testing.T) {
	w := httptest.NewRecorder()
	writeDaemonTokenShed(w, 90*time.Second)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "90" {
		t.Fatalf("status=%d Retry-After=%q, want 429 and 90", w.Code, w.Header().Get("Retry-After"))
	}
}
