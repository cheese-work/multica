package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// The wording differs per language and the outcome must not: no check reads
// the text, only the structural mention link does.
var askGuardCommentTexts = map[string]string{
	"english":    "Please decide whether to waive or rewrite it: %s",
	"vietnamese": "Vui lòng quyết định bỏ qua hay viết lại: %s",
	"chinese":    "请决定是豁免还是重写：%s",
}

// The notification parser scans raw content, so a link in code still notifies.
var askGuardMentionShapes = map[string]string{
	"plain text":  "%s",
	"inline code": "`%s`",
	"fenced code": "```\n%s\n```",
}

type askGuardCommentFixture struct{ intentFixture }

func newAskGuardCommentFixture(t *testing.T) askGuardCommentFixture {
	t.Helper()
	f := askGuardCommentFixture{newIntentFixture(t)}
	dbfx.Cleanup(t, `DELETE FROM comment WHERE issue_id = $1`, f.issueID)
	dbfx.Cleanup(t, `DELETE FROM ask_guard_event WHERE issue_id = $1`, f.issueID)
	return f
}

func (f askGuardCommentFixture) postAs(t *testing.T, taskID string, body map[string]any) *testutil.Response {
	t.Helper()
	req := withURLParam(newRequest(http.MethodPost, "/api/issues/"+f.issueID+"/comments", body), "id", f.issueID)
	req.Header.Set("X-Actor-Source", "task_token")
	req.Header.Set("X-Agent-ID", f.agentID)
	req.Header.Set("X-Task-ID", taskID)
	return testutil.Call(t, testHandler.CreateComment, req)
}

func (f askGuardCommentFixture) post(t *testing.T, body map[string]any) *testutil.Response {
	t.Helper()
	return f.postAs(t, f.taskID, body)
}

func (f askGuardCommentFixture) comments(t *testing.T) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, f.issueID)
}

func (f askGuardCommentFixture) events(t *testing.T, mode string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM ask_guard_event WHERE issue_id = $1 AND mode = $2`, f.issueID, mode)
}

func (f askGuardCommentFixture) content(text, shape string) string {
	link := strings.Replace(shape, "%s", f.mention(), 1)
	return strings.Replace(text, "%s", link, 1)
}

func TestAskGuardCommentRefusesPlainMemberMention(t *testing.T) {
	setAskGuardMode(t, "block")
	for lang, text := range askGuardCommentTexts {
		for shape, wrap := range askGuardMentionShapes {
			t.Run(lang+"/"+shape, func(t *testing.T) {
				f := newAskGuardCommentFixture(t)
				res := f.post(t, map[string]any{"content": f.content(text, wrap)}).Want(http.StatusUnprocessableEntity)
				for _, fix := range []string{"multica decision request", "--notify-only"} {
					if !strings.Contains(res.Text(), fix) {
						t.Errorf("422 body lacks %q: %s", fix, res.Text())
					}
				}
				if n := f.comments(t); n != 0 {
					t.Errorf("refused comment saved %d rows", n)
				}
				if n := f.events(t, "block"); n != 1 {
					t.Errorf("block events = %d, want 1", n)
				}
			})
		}
	}
}

func TestAskGuardCommentAllowedKinds(t *testing.T) {
	setAskGuardMode(t, "block")
	for lang, text := range askGuardCommentTexts {
		t.Run(lang, func(t *testing.T) {
			f := newAskGuardCommentFixture(t)
			content := f.content(text, "%s")
			cases := []struct {
				name string
				body map[string]any
			}{
				{"notify only", map[string]any{"content": content, "notify_only": true}},
				{"decision intent", map[string]any{"content": content, "decision_intent": true}},
				{"no member mention", map[string]any{"content": strings.Replace(text, "%s", "nobody", 1)}},
				{"agent mention only", map[string]any{"content": strings.Replace(text, "%s", "[@A](mention://agent/"+f.agentID+")", 1)}},
			}
			for _, tc := range cases {
				f.post(t, tc.body).Want(http.StatusCreated)
			}
			if n := f.events(t, "block"); n != 0 {
				t.Errorf("allowed kinds wrote %d block events", n)
			}
			if n := f.comments(t); n != len(cases) {
				t.Errorf("comments = %d, want %d", n, len(cases))
			}
		})
	}
}

func TestAskGuardCommentNotifyOnlyConflicts(t *testing.T) {
	setAskGuardMode(t, "block")
	f := newAskGuardCommentFixture(t)
	for _, kind := range []string{"decision_intent", "decision_record", "decision_veto"} {
		f.post(t, map[string]any{"content": f.mention(), "notify_only": true, kind: true}).Want(http.StatusBadRequest)
	}
}

func TestAskGuardCommentModes(t *testing.T) {
	t.Run("off writes nothing", func(t *testing.T) {
		f := newAskGuardCommentFixture(t)
		f.post(t, map[string]any{"content": f.mention()}).Want(http.StatusCreated)
		if n := f.events(t, "warn") + f.events(t, "block"); n != 0 {
			t.Errorf("off mode wrote %d events", n)
		}
	})
	t.Run("warn stores an event and posts", func(t *testing.T) {
		setAskGuardMode(t, "warn")
		f := newAskGuardCommentFixture(t)
		f.post(t, map[string]any{"content": f.mention()}).Want(http.StatusCreated)
		if n := f.events(t, "warn"); n != 1 {
			t.Errorf("warn events = %d, want 1", n)
		}
	})
}

func TestAskGuardCommentRetryFindsSameEvent(t *testing.T) {
	setAskGuardMode(t, "block")
	f := newAskGuardCommentFixture(t)
	for range 2 {
		f.post(t, map[string]any{"content": f.mention()}).Want(http.StatusUnprocessableEntity)
	}
	if n := f.events(t, "block"); n != 1 {
		t.Errorf("a retry made %d events, want 1", n)
	}
}

// A chat-lane task has a live DM with the person, so block mode only warns.
func TestAskGuardCommentChatLaneWarnsOnly(t *testing.T) {
	setAskGuardMode(t, "block")
	f := newAskGuardCommentFixture(t)
	session := dbfx.ChatSession(t, f.agentID)
	dbfx.Exec(t, `UPDATE agent_task_queue SET chat_session_id = $1 WHERE id = $2`, session, f.taskID)
	f.post(t, map[string]any{"content": f.mention()}).Want(http.StatusCreated)
	if n, b := f.events(t, "warn"), f.events(t, "block"); n != 1 || b != 0 {
		t.Errorf("chat lane events warn=%d block=%d, want 1 and 0", n, b)
	}
}

func TestAskGuardCommentMemberAuthorIsNotGuarded(t *testing.T) {
	setAskGuardMode(t, "block")
	f := newAskGuardCommentFixture(t)
	req := withURLParam(newRequest(http.MethodPost, "/api/issues/"+f.issueID+"/comments", map[string]any{"content": f.mention()}), "id", f.issueID)
	testutil.Call(t, testHandler.CreateComment, req).Want(http.StatusCreated)
	if n := f.events(t, "block") + f.events(t, "warn"); n != 0 {
		t.Errorf("member comment wrote %d events", n)
	}
}

// The veto and the decision request's own ask comment are typed kinds: block
// mode must not touch them, even when they mention a member.
func TestAskGuardCommentTypedDecisionKindsPassInBlockMode(t *testing.T) {
	setAskGuardMode(t, "block")
	t.Run("veto with a member mention", func(t *testing.T) {
		fixture := newAskedRecordFixture(t)
		record, err := testHandler.createAskedDecisionRecord(fixture.recordRequest(), fixture.issue, fixture.recordInput())
		if err != nil {
			t.Fatal(err)
		}
		reason := "Wrong source, ask [@Human](mention://member/" + testUserID + ") again"
		res := vetoDecisionHTTP(testHandler, fixture, uuidToString(record.Comment.ID), reason, true)
		if res.Code != http.StatusCreated {
			t.Fatalf("veto status = %d: %s", res.Code, res.Body.String())
		}
	})
	t.Run("decision request ask comment", TestDecisionRequestCoreRoundTrip)
}

func (f askGuardCommentFixture) edit(t *testing.T, commentID, content string) *testutil.Response {
	t.Helper()
	req := withURLParam(newRequest(http.MethodPut, "/api/comments/"+commentID, map[string]any{"content": content}), "commentId", commentID)
	req.Header.Set("X-Actor-Source", "task_token")
	req.Header.Set("X-Agent-ID", f.agentID)
	req.Header.Set("X-Task-ID", f.taskID)
	return testutil.Call(t, testHandler.UpdateComment, req)
}

// An edit must not be a way around the guard: adding a member link to an
// existing agent comment is refused, while keeping an old link is not.
func TestAskGuardCommentEditAddingMemberMention(t *testing.T) {
	setAskGuardMode(t, "block")
	t.Run("added link is refused", func(t *testing.T) {
		f := newAskGuardCommentFixture(t)
		id, _ := f.post(t, map[string]any{"content": "Receipt posted"}).Want(http.StatusCreated).Map()["id"].(string)
		res := f.edit(t, id, "Receipt posted "+f.mention()).Want(http.StatusUnprocessableEntity)
		if !strings.Contains(res.Text(), "--notify-only") {
			t.Errorf("422 body lacks the fix: %s", res.Text())
		}
		if n := f.events(t, "block"); n != 1 {
			t.Errorf("block events = %d, want 1", n)
		}
		// CHE-10594: the event names the comment the edit targets, so recovery can
		// tell an ask that already reached the member from a distinct one.
		if n := dbfx.Count(t, `SELECT count(*) FROM ask_guard_event WHERE issue_id = $1 AND operation_kind = 'comment_edit' AND comment_id = $2`, f.issueID, id); n != 1 {
			t.Errorf("comment_edit events naming the edited comment = %d, want 1", n)
		}
	})
	t.Run("kept link is allowed", func(t *testing.T) {
		f := newAskGuardCommentFixture(t)
		id, _ := f.post(t, map[string]any{"content": "FYI " + f.mention(), "notify_only": true}).Want(http.StatusCreated).Map()["id"].(string)
		f.edit(t, id, "FYI again "+f.mention()).Want(http.StatusOK)
		if n := f.events(t, "block"); n != 0 {
			t.Errorf("block events = %d, want 0", n)
		}
	})
	t.Run("warn mode posts the edit", func(t *testing.T) {
		setAskGuardMode(t, "warn")
		f := newAskGuardCommentFixture(t)
		id, _ := f.post(t, map[string]any{"content": "Receipt posted"}).Want(http.StatusCreated).Map()["id"].(string)
		f.edit(t, id, "Receipt posted "+f.mention()).Want(http.StatusOK)
		if n := f.events(t, "warn"); n != 1 {
			t.Errorf("warn events = %d, want 1", n)
		}
	})
}

// CHE-5753: a comment with no member link that asks a person to act on an
// unproven UI path, file, command or placeholder is refused like a member ask.
func TestAskGuardCommentRefusesUnprovenAskWithoutMemberLink(t *testing.T) {
	setAskGuardMode(t, "block")
	f := newAskGuardCommentFixture(t)
	res := f.post(t, map[string]any{"content": "Cheese, open Workspace settings → Delegated governed writes and run bash scripts/setup.sh <token>."}).Want(http.StatusUnprocessableEntity)
	for _, fix := range []string{"multica decision request", "--notify-only", "comment"} {
		if !strings.Contains(res.Text(), fix) {
			t.Errorf("422 body lacks %q: %s", fix, res.Text())
		}
	}
	if n := f.comments(t); n != 0 {
		t.Errorf("refused comment saved %d rows", n)
	}
	f.post(t, map[string]any{"content": "Cheese, open Workspace settings → Delegated governed writes.", "notify_only": true}).Want(http.StatusCreated)
	f.post(t, map[string]any{"content": "Fixed docs/setup/runner.md and ran `go test ./...`."}).Want(http.StatusCreated)
}

// CHE-5753 round 3: an edit must not be a way around the comment-ask check.
// A refused edit leaves the stored content unchanged; a normal edit still works.
func TestAskGuardCommentEditAddingUnprovenAsk(t *testing.T) {
	const ask = "Cheese, open Workspace settings → Delegated governed writes and run bash scripts/setup.sh <token>."
	stored := func(t *testing.T, id string) string {
		t.Helper()
		var content string
		dbfx.QueryRow(t, `SELECT content FROM comment WHERE id = $1`, id).Scan(&content)
		return content
	}
	post := func(t *testing.T, f askGuardCommentFixture, body map[string]any) string {
		t.Helper()
		id, _ := f.post(t, body).Want(http.StatusCreated).Map()["id"].(string)
		return id
	}
	t.Run("refused and unchanged", func(t *testing.T) {
		setAskGuardMode(t, "block")
		f := newAskGuardCommentFixture(t)
		id := post(t, f, map[string]any{"content": "Receipt posted"})
		res := f.edit(t, id, ask).Want(http.StatusUnprocessableEntity)
		if !strings.Contains(res.Text(), "multica decision request") {
			t.Errorf("422 body lacks the fix: %s", res.Text())
		}
		if got := stored(t, id); got != "Receipt posted" {
			t.Errorf("refused edit changed content to %q", got)
		}
		if n := f.events(t, "block"); n != 1 {
			t.Errorf("block events = %d, want 1", n)
		}
	})
	t.Run("normal edit is allowed", func(t *testing.T) {
		setAskGuardMode(t, "block")
		f := newAskGuardCommentFixture(t)
		id := post(t, f, map[string]any{"content": "Receipt posted"})
		f.edit(t, id, "Fixed docs/setup/runner.md and ran `go test ./...`.").Want(http.StatusOK)
		if n := f.events(t, "block"); n != 0 {
			t.Errorf("block events = %d, want 0", n)
		}
	})
	t.Run("edit of a notify-only ask is not re-refused", func(t *testing.T) {
		setAskGuardMode(t, "block")
		f := newAskGuardCommentFixture(t)
		id := post(t, f, map[string]any{"content": ask, "notify_only": true})
		f.edit(t, id, ask+" Thanks.").Want(http.StatusOK)
		if n := f.events(t, "block"); n != 0 {
			t.Errorf("block events = %d, want 0", n)
		}
	})
	t.Run("warn mode posts the edit", func(t *testing.T) {
		setAskGuardMode(t, "warn")
		f := newAskGuardCommentFixture(t)
		id := post(t, f, map[string]any{"content": "Receipt posted"})
		f.edit(t, id, ask).Want(http.StatusOK)
		if n := f.events(t, "warn"); n != 1 {
			t.Errorf("warn events = %d, want 1", n)
		}
	})
}

// CHE-5753 round 1 (CHE-6354): a direct instruction to a person needs no cue
// word. "Open X → Y." is an ask in any comment, so it is refused on create.
func TestAskGuardCommentRefusesImperativeAskWithoutCue(t *testing.T) {
	setAskGuardMode(t, "block")
	for _, text := range []string{
		"Open Workspace settings → Delegated governed writes.",
		"Done. Next:\n1. Click Settings → Governed writes\n2. Toggle it on.",
		"Run `bash scripts/setup.sh <token>` on the host.",
	} {
		t.Run(text, func(t *testing.T) {
			f := newAskGuardCommentFixture(t)
			res := f.post(t, map[string]any{"content": text}).Want(http.StatusUnprocessableEntity)
			if !strings.Contains(res.Text(), "multica decision request") {
				t.Errorf("422 body lacks the fix: %s", res.Text())
			}
			if n := f.comments(t); n != 0 {
				t.Errorf("refused comment saved %d rows", n)
			}
			f.post(t, map[string]any{"content": text, "notify_only": true}).Want(http.StatusCreated)
		})
	}
	// Reports in the past tense and plain prose stay free.
	f := newAskGuardCommentFixture(t)
	for _, text := range []string{
		"Opened Workspace settings → Delegated governed writes and saw it enabled.",
		"I ran `go test ./...`; all green.",
		"Receipt posted",
	} {
		f.post(t, map[string]any{"content": text}).Want(http.StatusCreated)
	}
}

// CHE-5753 round 1 (CHE-6354): a comment that already holds an unverified ask
// must not take a different or extra unverified ask through an edit.
func TestAskGuardCommentEditChangingUnprovenAsk(t *testing.T) {
	const oldAsk = "Cheese, open Workspace settings → Delegated governed writes."
	stored := func(t *testing.T, id string) string {
		t.Helper()
		var content string
		dbfx.QueryRow(t, `SELECT content FROM comment WHERE id = $1`, id).Scan(&content)
		return content
	}
	for name, newAsk := range map[string]string{
		"different command":  "Cheese, run bash scripts/other.sh --now",
		"extra command":      oldAsk + " Then run bash scripts/setup.sh <token>.",
		"different UI path":  "Cheese, open Billing → Invoices.",
		"different file":     oldAsk + " Edit docs/setup/runner.md.",
		"imperative, no cue": "Click Billing → Invoices.",
	} {
		t.Run(name, func(t *testing.T) {
			setAskGuardMode(t, "block")
			f := newAskGuardCommentFixture(t)
			id, _ := f.post(t, map[string]any{"content": oldAsk, "notify_only": true}).Want(http.StatusCreated).Map()["id"].(string)
			f.edit(t, id, newAsk).Want(http.StatusUnprocessableEntity)
			if got := stored(t, id); got != oldAsk {
				t.Errorf("refused edit changed content to %q", got)
			}
			if n := f.events(t, "block"); n != 1 {
				t.Errorf("block events = %d, want 1", n)
			}
		})
	}
	t.Run("unrelated edit of the same ask is allowed", func(t *testing.T) {
		setAskGuardMode(t, "block")
		f := newAskGuardCommentFixture(t)
		id, _ := f.post(t, map[string]any{"content": oldAsk, "notify_only": true}).Want(http.StatusCreated).Map()["id"].(string)
		f.edit(t, id, oldAsk+" Thanks.").Want(http.StatusOK)
		f.edit(t, id, "Done, no action needed.").Want(http.StatusOK)
		if n := f.events(t, "block"); n != 0 {
			t.Errorf("block events = %d, want 0", n)
		}
	})
}

func TestAskGuardCommentAskFixMatchesActionRequestsGate(t *testing.T) {
	setAskGuardMode(t, "block")
	const ask = "Please open Workspace settings → Delegated governed writes and run bash scripts/setup.sh <token>."

	t.Run("disabled omits --kind action and names decision fallback", func(t *testing.T) {
		enableActionRequests(t, false)
		f := newAskGuardCommentFixture(t)
		res := f.post(t, map[string]any{"content": ask}).Want(http.StatusUnprocessableEntity)
		msg, _ := res.Map()["error"].(string)
		if strings.Contains(msg, "--kind action") {
			t.Errorf("422 body recommended disabled --kind action: %s", msg)
		}
		for _, want := range []string{"multica decision request --for <member-id>", "human_steps", "--notify-only"} {
			if !strings.Contains(msg, want) {
				t.Errorf("422 body lacks %q: %s", want, msg)
			}
		}
	})

	t.Run("enabled keeps --kind action", func(t *testing.T) {
		enableActionRequests(t, true)
		f := newAskGuardCommentFixture(t)
		res := f.post(t, map[string]any{"content": ask}).Want(http.StatusUnprocessableEntity)
		msg, _ := res.Map()["error"].(string)
		if !strings.Contains(msg, "multica decision request --kind action") {
			t.Errorf("422 body lacks --kind action when enabled: %s", msg)
		}
	})
}

// CHE-9902: agent verdicts, agent handoffs and status comments cite files and
// commands for an agent. They post without --notify-only.
func TestAskGuardCommentAllowsAgentVerdictHandoffAndStatus(t *testing.T) {
	setAskGuardMode(t, "block")
	f := newAskGuardCommentFixture(t)
	agent := "[@A](mention://agent/" + f.agentID + ")"
	cases := map[string]map[string]any{
		"verdict":               {"content": "Verdict FAIL\nReviewer: reviewer-a\n\nserver/internal/handler/ask_guard_comment_test.go lacks the edit case. Please run `go test ./internal/handler/...`."},
		"handoff":               {"content": agent + " Run `go test ./internal/handler/...` on the build host. Human action: none."},
		"handoff no-ask":        {"content": "Next: run `bash scripts/sweep.sh` and download the report.", "no_ask": true},
		"status with a file":    {"content": "Status: edited server/internal/handler/comment.go and ran `go test ./internal/handler/...`."},
		"status with a command": {"content": "## Status sweep\n- ISSUE-1: ran `bash scripts/sweep.sh`\n- Human action: none"},
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) { f.post(t, body).Want(http.StatusCreated) })
	}
	if n := f.events(t, "block"); n != 0 {
		t.Errorf("allowed comments wrote %d block events", n)
	}
}

// CHE-9902: a comment that asks a person to act is still refused even with an
// agent mention, --no-ask, a verdict or a status heading, and the refused text
// stays on the block event so it can be re-posted with --notify-only.
func TestAskGuardCommentPersonAskStillRefusedAndKept(t *testing.T) {
	setAskGuardMode(t, "block")
	f := newAskGuardCommentFixture(t)
	agent := "[@A](mention://agent/" + f.agentID + ")"
	text := "Human action: run `bash scripts/setup.sh <token>` on the host. " + agent
	f.post(t, map[string]any{"content": text, "no_ask": true}).Want(http.StatusUnprocessableEntity)
	if n := f.comments(t); n != 0 {
		t.Errorf("refused comment saved %d rows", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM ask_guard_event WHERE issue_id = $1 AND mode = 'block' AND source_text = $2`, f.issueID, text); n != 1 {
		t.Errorf("block events holding the refused text = %d, want 1", n)
	}
	f.post(t, map[string]any{"content": text, "notify_only": true}).Want(http.StatusCreated)
	f.post(t, map[string]any{"content": "Verdict PASS\n\nHuman action: run `bash scripts/setup.sh <token>`."}).Want(http.StatusUnprocessableEntity)
	f.post(t, map[string]any{"content": "Status: blocked.\nOwner action: run `bash scripts/setup.sh <token>`."}).Want(http.StatusUnprocessableEntity)
	// A person addressed by name is refused in a status, a verdict and a handoff.
	const addressed = "Operator, please run `bash scripts/setup.sh <token>`."
	f.post(t, map[string]any{"content": "Status: blocked.\n" + addressed}).Want(http.StatusUnprocessableEntity)
	f.post(t, map[string]any{"content": "Verdict PASS\n\n" + addressed}).Want(http.StatusUnprocessableEntity)
	f.post(t, map[string]any{"content": addressed + " " + agent}).Want(http.StatusUnprocessableEntity)
}

// CHE-9902 round 1: an explicit --ask member is a human audience. It overrides
// the agent-mention, verdict, status and reply exemptions.
func TestAskGuardCommentExplicitMemberAudienceOverridesExemptions(t *testing.T) {
	setAskGuardMode(t, "block")
	f := newAskGuardCommentFixture(t)
	agent := "[@A](mention://agent/" + f.agentID + ")"
	const command = "Run `bash scripts/setup.sh <token>` on the host."
	cases := map[string]string{
		"agent mention": agent + " " + command,
		"verdict":       "Verdict PASS\n\n" + command,
		"status":        "Status: done.\n\n" + command,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			// Without --ask the same text is an agent comment and posts.
			f.post(t, map[string]any{"content": content}).Want(http.StatusCreated)
			before := f.comments(t)
			f.post(t, map[string]any{"content": content, "ask": f.humanID}).Want(http.StatusUnprocessableEntity)
			if n := f.comments(t); n != before {
				t.Errorf("refused --ask comment saved %d rows", n-before)
			}
		})
	}
	if n := f.events(t, "block"); n != len(cases) {
		t.Errorf("block events = %d, want %d", n, len(cases))
	}
}

// CHE-9902 round 1: the exemptions apply to an edit too, and an edit that
// names a person as the reader is still refused and leaves the content as is.
func TestAskGuardCommentEditExemptions(t *testing.T) {
	setAskGuardMode(t, "block")
	stored := func(t *testing.T, id string) string {
		t.Helper()
		var content string
		dbfx.QueryRow(t, `SELECT content FROM comment WHERE id = $1`, id).Scan(&content)
		return content
	}
	postBase := func(t *testing.T, f askGuardCommentFixture) string {
		t.Helper()
		id, _ := f.post(t, map[string]any{"content": "Receipt posted"}).Want(http.StatusCreated).Map()["id"].(string)
		return id
	}
	t.Run("edit into an agent handoff with a command is allowed", func(t *testing.T) {
		f := newAskGuardCommentFixture(t)
		id := postBase(t, f)
		agent := "[@A](mention://agent/" + f.agentID + ")"
		f.edit(t, id, agent+" Run `bash scripts/sweep.sh` and report.").Want(http.StatusOK)
		if n := f.events(t, "block"); n != 0 {
			t.Errorf("block events = %d, want 0", n)
		}
	})
	t.Run("edit into a verdict with a file is allowed", func(t *testing.T) {
		f := newAskGuardCommentFixture(t)
		id := postBase(t, f)
		f.edit(t, id, "Verdict FAIL\nserver/internal/handler/comment.go misses the case. Please run `go test ./internal/handler/...`.").Want(http.StatusOK)
	})
	t.Run("edit into a status with a command is allowed", func(t *testing.T) {
		f := newAskGuardCommentFixture(t)
		id := postBase(t, f)
		f.edit(t, id, "Status: ran `bash scripts/sweep.sh`, edited docs/setup/runner.md.").Want(http.StatusOK)
	})
	t.Run("edit adding a human action to an agent handoff is refused", func(t *testing.T) {
		f := newAskGuardCommentFixture(t)
		id := postBase(t, f)
		agent := "[@A](mention://agent/" + f.agentID + ")"
		edited := agent + " Human action: run `bash scripts/setup.sh <token>` on the host."
		f.edit(t, id, edited).Want(http.StatusUnprocessableEntity)
		if got := stored(t, id); got != "Receipt posted" {
			t.Errorf("refused edit changed content to %q", got)
		}
		if n := f.events(t, "block"); n != 1 {
			t.Errorf("block events = %d, want 1", n)
		}
	})
	t.Run("edit adding a bare command without an agent audience is refused", func(t *testing.T) {
		f := newAskGuardCommentFixture(t)
		id := postBase(t, f)
		f.edit(t, id, "Run `bash scripts/setup.sh <token>` on the host.").Want(http.StatusUnprocessableEntity)
	})
}
