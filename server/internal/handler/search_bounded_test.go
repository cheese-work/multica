package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func runBoundedSearchForParity(t *testing.T, phrase string, includeClosed bool, terminalKeys []string, projectID pgtype.UUID, boundedIssues bool, limit, offset int, hidden ...pgtype.UUID) []searchParityRow {
	t.Helper()
	terms := splitSearchTerms(phrase)
	queryNum, hasNum := parseQueryNumber(phrase)
	query, args := buildBoundedSearchQuery(phrase, terms, queryNum, hasNum, includeClosed, terminalKeys, projectID, -1, boundedIssues, limit, offset, hidden...)
	args[3] = testWorkspaceID
	args[len(args)-2] = limit
	args[len(args)-1] = offset
	return runCandidateSearchForParity(t, query, args)
}

func TestSearchBounded_ParityWithBuildSearchQuery(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("requires DB")
	}
	token := fmt.Sprintf("bndparity%d", time.Now().UnixNano())
	baseTime := time.Now().Add(-time.Hour).UTC()

	exactTitle := token + " exact title"
	exactID := dbfx.Issue(t, exactTitle, testutil.Cols{"description": nil, "updated_at": baseTime.Add(time.Minute)})
	dbfx.Issue(t, token+" phrase starts here", testutil.Cols{"description": "", "updated_at": baseTime.Add(2 * time.Minute)})
	descID := dbfx.Issue(t, "description source", testutil.Cols{"description": "has " + token + " description phrase", "updated_at": baseTime.Add(3 * time.Minute)})

	// Cross-field & spread comments
	crossID := dbfx.Issue(t, token+" alpha", testutil.Cols{"description": "beta", "updated_at": baseTime.Add(4 * time.Minute)})
	dbfx.Comment(t, crossID, "gamma", testutil.Cols{"created_at": baseTime.Add(4 * time.Minute)})

	commentOnlyID := dbfx.Issue(t, "no match title", testutil.Cols{"updated_at": baseTime.Add(5 * time.Minute)})
	dbfx.Comment(t, commentOnlyID, token+" old comment", testutil.Cols{"created_at": baseTime.Add(5 * time.Minute)})
	dbfx.Comment(t, commentOnlyID, token+" new comment", testutil.Cols{"created_at": baseTime.Add(6 * time.Minute)})

	// Tied created_at comment tie-breaker
	tiedID := dbfx.Issue(t, "tied comment issue", testutil.Cols{"updated_at": baseTime.Add(7 * time.Minute)})
	c1, c2 := uuid.NewString(), uuid.NewString()
	if c1 > c2 {
		c1, c2 = c2, c1
	}
	tiedAt := baseTime.Add(8 * time.Minute)
	dbfx.Comment(t, tiedID, token+" tied low", testutil.Cols{"id": c1, "created_at": tiedAt})
	dbfx.Comment(t, tiedID, token+" tied high", testutil.Cols{"id": c2, "created_at": tiedAt})

	// Short term spread into comment
	shortIssue := dbfx.Issue(t, token+" prefix", testutil.Cols{"updated_at": baseTime.Add(9 * time.Minute)})
	dbfx.Comment(t, shortIssue, "contains zz marker", testutil.Cols{"created_at": baseTime.Add(9 * time.Minute)})

	// Diacritics
	accentTitle := dbfx.Issue(t, token+" Đăng nhập", testutil.Cols{"updated_at": baseTime.Add(10 * time.Minute)})
	_ = accentTitle
	accentComment := dbfx.Issue(t, "plain title", testutil.Cols{"updated_at": baseTime.Add(11 * time.Minute)})
	dbfx.Comment(t, accentComment, "đăng nhập "+token, testutil.Cols{"created_at": baseTime.Add(11 * time.Minute)})

	// Cancelled direct vs non-direct
	dbfx.Issue(t, token+" cancelled other", testutil.Cols{"status": "cancelled", "updated_at": baseTime.Add(12 * time.Minute)})
	dbfx.Issue(t, token, testutil.Cols{"status": "cancelled", "updated_at": baseTime.Add(13 * time.Minute)})
	dbfx.Issue(t, token+" done issue", testutil.Cols{"status": "done", "updated_at": baseTime.Add(14 * time.Minute)})

	var exactNum int
	if err := testPool.QueryRow(context.Background(), `SELECT number FROM issue WHERE id = $1`, exactID).Scan(&exactNum); err != nil {
		t.Fatal(err)
	}
	_ = descID

	terminal := []string{"done", "cancelled"}
	phrases := []struct {
		name          string
		phrase        string
		includeClosed bool
		limit         int
		offset        int
	}{
		{"single term open", token, false, 20, 0},
		{"single term include closed", token, true, 20, 0},
		{"single term small page", token, true, 2, 1},
		{"multi term cross field", token + " beta gamma", true, 20, 0},
		{"short term in comment", token + " zz", false, 20, 0},
		{"tied snippet", token + " tied", true, 20, 0},
		{"diacritics exact", token + " Đăng nhập", true, 20, 0},
		{"identifier query", fmt.Sprintf("HAN-%d", exactNum), true, 20, 0},
		{"digits only", fmt.Sprint(exactNum), true, 20, 0},
	}

	for _, tc := range phrases {
		for _, boundedIssues := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/boundedIssues=%t", tc.name, boundedIssues), func(t *testing.T) {
				terms := splitSearchTerms(tc.phrase)
				queryNum, hasNum := parseQueryNumber(tc.phrase)
				refQuery, refArgs := buildSearchQuery(tc.phrase, append([]string(nil), terms...), queryNum, hasNum, tc.includeClosed, terminal, pgtype.UUID{})
				refArgs[3] = testWorkspaceID
				refArgs[len(refArgs)-2] = tc.limit
				refArgs[len(refArgs)-1] = tc.offset

				want := runCandidateSearchForParity(t, refQuery, refArgs)
				got := runBoundedSearchForParity(t, tc.phrase, tc.includeClosed, terminal, pgtype.UUID{}, boundedIssues, tc.limit, tc.offset)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("parity mismatch:\ngot:  %#v\nwant: %#v", got, want)
				}
			})
		}
	}
}

func TestSearchBounded_CommonTermSkipsCommentScanAndUsesIndex(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("requires DB")
	}
	ctx := context.Background()
	wsID := seedSearchBenchShaped(t, ctx, "che11961-bounded-test", 2200, 12000)
	t.Cleanup(func() {
		for _, stmt := range []string{
			`DELETE FROM comment WHERE workspace_id = $1`,
			`DELETE FROM issue WHERE workspace_id = $1`,
			`DELETE FROM workspace WHERE id = $1`,
		} {
			if _, err := testPool.Exec(ctx, stmt, wsID); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
	})

	// Put common term "scope" across >250 comments + descriptions, plus 25 open title/description hits for "scope cut".
	if _, err := testPool.Exec(ctx, `UPDATE comment_search_text SET content_folded = content_folded || ' scope execute shortcut' WHERE workspace_id = $1 AND hashtext(comment_id::text) % 2 = 0`, wsID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(ctx, `UPDATE issue SET title = 'Scope cut candidate ' || number WHERE workspace_id = $1 AND status <> ALL(ARRAY['done','cancelled']) AND number <= 30`, wsID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(ctx, `ANALYZE issue; ANALYZE issue_search_text; ANALYZE comment_search_text`); err != nil {
		t.Fatal(err)
	}

	wsUUID := parseUUID(wsID)
	strategy := testHandler.probeSearchStrategy(ctx, wsUUID, splitSearchTerms("Scope cut"), false, []string{"done", "cancelled"}, pgtype.UUID{})
	if !strategy.common || !strategy.boundedIssues {
		t.Fatalf("strategy = %+v, want common=true boundedIssues=true", strategy)
	}

	// Verify EXPLAIN ANALYZE skips scanning comment_search_text for comment_matches when >=20 live title/description hits exist.
	query, args := buildBoundedSearchQuery("Scope cut", splitSearchTerms("Scope cut"), 0, false, false, []string{"done", "cancelled"}, pgtype.UUID{}, strategy.drivingTerm, strategy.boundedIssues, 20, 0)
	args[3] = wsUUID
	args[len(args)-2], args[len(args)-1] = 20, 0
	rows, err := testPool.Query(ctx, "EXPLAIN (ANALYZE) "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	rows.Close()
	plan := strings.Join(lines, "\n")
	if strings.Contains(plan, "idx_comment_search_text_content_trgm") {
		t.Errorf("bounded common search unexpectedly hit trigram GIN scan:\n%s", plan)
	}

	// Verify when fewer than limit title/description hits exist, common comment scans use idx_comment_search_text_workspace_issue rather than scanning closed issues' comments.
	needCommentsQuery, needCommentsArgs := buildBoundedSearchQuery("scope execute", splitSearchTerms("scope execute"), 0, false, false, []string{"done", "cancelled"}, pgtype.UUID{}, strategy.drivingTerm, strategy.boundedIssues, 20, 0)
	needCommentsArgs[3] = wsUUID
	needCommentsArgs[len(needCommentsArgs)-2], needCommentsArgs[len(needCommentsArgs)-1] = 20, 0
	ncRows, err := testPool.Query(ctx, "EXPLAIN (ANALYZE) "+needCommentsQuery, needCommentsArgs...)
	if err != nil {
		t.Fatal(err)
	}
	var ncLines []string
	for ncRows.Next() {
		var line string
		if err := ncRows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		ncLines = append(ncLines, line)
	}
	ncRows.Close()
	ncPlan := strings.Join(ncLines, "\n")
	if !strings.Contains(ncPlan, "idx_comment_search_text_workspace_issue") {
		t.Errorf("bounded fallback comment scan did not use idx_comment_search_text_workspace_issue:\n%s", ncPlan)
	}

	// Verify SearchIssues HTTP handler answers fast and uses the new path.
	start := time.Now()
	w := httptest.NewRecorder()
	req := newRequest(http.MethodGet, "/api/issues/search?limit=20&q="+url.QueryEscape("Scope cut"), nil)
	req.Header.Set("X-Workspace-ID", wsID)
	testHandler.SearchIssues(w, req)
	took := time.Since(start)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Issues []SearchIssueResponse `json:"issues"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Issues) != 20 {
		t.Fatalf("got %d issues, want 20", len(resp.Issues))
	}
	if took > 2*time.Second {
		t.Fatalf("search took %v, want <2s", took)
	}
}
