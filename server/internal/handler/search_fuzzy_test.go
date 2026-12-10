package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// countingTxStarter counts search transactions so a test can tell whether the
// typo fallback ran: the normal query is one transaction, the fallback a second.
type countingTxStarter struct {
	inner txStarter
	begun atomic.Int32
}

func (c *countingTxStarter) Begin(ctx context.Context) (pgx.Tx, error) {
	c.begun.Add(1)
	return c.inner.Begin(ctx)
}

// searchIssueIDs runs SearchIssues and returns the matched issue IDs plus how
// many search transactions the request opened.
func searchIssueIDs(t *testing.T, rawQuery string) ([]string, int) {
	t.Helper()
	results, begun := searchIssueResultsCounted(t, rawQuery)
	ids := make([]string, 0, len(results))
	for _, issue := range results {
		ids = append(ids, issue.ID)
	}
	return ids, begun
}

func searchIssueResults(t *testing.T, rawQuery string) []SearchIssueResponse {
	t.Helper()
	results, _ := searchIssueResultsCounted(t, rawQuery)
	return results
}

func searchIssueResultsCounted(t *testing.T, rawQuery string) ([]SearchIssueResponse, int) {
	t.Helper()

	counter := &countingTxStarter{inner: testHandler.TxStarter}
	h := *testHandler
	h.TxStarter = counter

	path := fmt.Sprintf("/api/issues/search?workspace_id=%s&limit=50&%s", testWorkspaceID, rawQuery)
	w := httptest.NewRecorder()
	h.SearchIssues(w, newRequest("GET", path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("SearchIssues(%q): expected 200, got %d: %s", rawQuery, w.Code, w.Body.String())
	}
	var response struct {
		Issues []SearchIssueResponse `json:"issues"`
	}
	if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
		t.Fatalf("decode search response: %v", err)
	}
	return response.Issues, int(counter.begun.Load())
}

func containsID(ids []string, id string) bool {
	for _, got := range ids {
		if got == id {
			return true
		}
	}
	return false
}

func TestSearchIssues_FuzzyFallbackFindsTypoInTitle(t *testing.T) {
	id := dbfx.Issue(t, "fuzzy search")

	ids, begun := searchIssueIDs(t, "q="+url.QueryEscape("fuzy serch"))
	if !containsID(ids, id) {
		t.Fatalf("fuzy serch did not find %q; got %v", "fuzzy search", ids)
	}
	// A query of two terms of 3+ characters also opens the driving-term probe (CHE-7519).
	if begun != 3 {
		t.Fatalf("search transactions = %d, want 3 (driving probe + normal query + fallback)", begun)
	}
}

func TestSearchIssues_FuzzyFallbackFindsTypoWithoutDiacritics(t *testing.T) {
	id := dbfx.Issue(t, "Lỗi đăng nhập")

	ids, _ := searchIssueIDs(t, "q="+url.QueryEscape("dang nhapp"))
	if !containsID(ids, id) {
		t.Fatalf("dang nhapp did not find %q; got %v", "Lỗi đăng nhập", ids)
	}
}

func TestSearchIssues_FuzzyFallbackFindsTypoInDescription(t *testing.T) {
	id := dbfx.Issue(t, "Unrelated heading", testutil.Cols{
		"description": "the importer crashes when the spreadsheet contains duplicate columns",
	})

	ids, _ := searchIssueIDs(t, "q="+url.QueryEscape("spreadsheat duplcate")) //nolint:misspell // intentional typo
	if !containsID(ids, id) {
		t.Fatalf("typo in description query did not find the issue; got %v", ids)
	}
}

func TestSearchIssues_FuzzyFallbackOrdersByScore(t *testing.T) {
	weak := dbfx.Issue(t, "fuzzy sketch of everything")
	strong := dbfx.Issue(t, "fuzzy search")

	ids, _ := searchIssueIDs(t, "q="+url.QueryEscape("fuzy serch"))
	strongAt, weakAt := indexOfID(ids, strong), indexOfID(ids, weak)
	if strongAt < 0 {
		t.Fatalf("best match missing; got %v", ids)
	}
	if weakAt >= 0 && weakAt < strongAt {
		t.Fatalf("weaker match ranked above stronger one: %v", ids)
	}
}

func TestSearchIssues_FuzzyFallbackKeepsClosedFilter(t *testing.T) {
	id := dbfx.Issue(t, "fuzzy search closed", testutil.Cols{"status": "done"})

	ids, _ := searchIssueIDs(t, "q="+url.QueryEscape("fuzy serch closd"))
	if containsID(ids, id) {
		t.Fatalf("closed issue returned without include_closed; got %v", ids)
	}
	ids, _ = searchIssueIDs(t, "include_closed=true&q="+url.QueryEscape("fuzy serch closd"))
	if !containsID(ids, id) {
		t.Fatalf("closed issue missing with include_closed=true; got %v", ids)
	}
}

func TestSearchIssues_FuzzyFallbackFindsTypoPastDescriptionWindow(t *testing.T) {
	id := dbfx.Issue(t, "Plain heading", testutil.Cols{
		"description": strings.Repeat("filler words here ", 20) + "the importer crashes on spreadsheet columns",
	})

	ids, _ := searchIssueIDs(t, "q="+url.QueryEscape("spreadsheat colums")) //nolint:misspell // intentional typo
	if !containsID(ids, id) {
		t.Fatalf("typo past char 200 of the description did not find the issue; got %v", ids)
	}
}

func TestSearchIssues_FuzzyFallbackFindsTypoInComment(t *testing.T) {
	id := dbfx.Issue(t, "Plain heading")
	dbfx.Comment(t, id, "the importer crashes on duplicate columns")

	results := searchIssueResults(t, "q="+url.QueryEscape("importr crashs duplcate"))
	for _, r := range results {
		if r.ID == id {
			if r.MatchSource != "comment" || r.MatchedCommentSnippet == nil {
				t.Fatalf("match_source = %q, snippet = %v; want comment with snippet", r.MatchSource, r.MatchedCommentSnippet)
			}
			return
		}
	}
	t.Fatalf("typo in comment did not find the issue; got %v", results)
}

// The fixtures below use the query "zebrafsh migraton plam". word_similarity of
// that query: "zebrafish migration plan" 0.586, "zebrafish migration schedule"
// 0.5. So the comment scores higher than the title, and a score-only ordering
// would put the comment first.
const fuzzyRankQuery = "zebrafsh migraton plam"

func TestSearchIssues_FuzzyFallbackTitleOutranksStrongerCommentMatch(t *testing.T) {
	comment := dbfx.Issue(t, "Plain heading")
	dbfx.Comment(t, comment, "zebrafish migration plan")
	title := dbfx.Issue(t, "zebrafish migration schedule")

	ids, _ := searchIssueIDs(t, "q="+url.QueryEscape(fuzzyRankQuery))
	titleAt, commentAt := indexOfID(ids, title), indexOfID(ids, comment)
	if titleAt < 0 || commentAt < 0 || titleAt > commentAt {
		t.Fatalf("weaker title match must rank above stronger comment match: title at %d, comment at %d, ids %v", titleAt, commentAt, ids)
	}
}

func TestSearchIssues_FuzzyFallbackStrongerCommentOutranksWeakerDescription(t *testing.T) {
	desc := dbfx.Issue(t, "Plain heading", testutil.Cols{"description": "zebrafish migration schedule"})
	comment := dbfx.Issue(t, "Other heading")
	dbfx.Comment(t, comment, "zebrafish migration plan")

	ids, _ := searchIssueIDs(t, "q="+url.QueryEscape(fuzzyRankQuery))
	descAt, commentAt := indexOfID(ids, desc), indexOfID(ids, comment)
	if descAt < 0 || commentAt < 0 || commentAt > descAt {
		t.Fatalf("stronger comment match must rank above weaker description match: comment at %d, description at %d, ids %v", commentAt, descAt, ids)
	}
}

func TestSearchIssues_FuzzyFallbackReportsStrongerNonTitleSource(t *testing.T) {
	id := dbfx.Issue(t, "Plain heading", testutil.Cols{"description": "zebrafish migration schedule"})
	dbfx.Comment(t, id, "zebrafish migration plan")

	for _, r := range searchIssueResults(t, "q="+url.QueryEscape(fuzzyRankQuery)) {
		if r.ID == id {
			if r.MatchSource != "comment" {
				t.Fatalf("match_source = %q, want comment (higher score than the description)", r.MatchSource)
			}
			return
		}
	}
	t.Fatal("issue not found")
}

func TestSearchIssues_FuzzyFallbackSkippedWhenNormalSearchHits(t *testing.T) {
	dbfx.Issue(t, "exactlyfoundtitle xk92")

	ids, begun := searchIssueIDs(t, "q="+url.QueryEscape("exactlyfoundtitle"))
	if len(ids) == 0 {
		t.Fatal("normal search found nothing")
	}
	// A single term of 3+ characters opens the strategy probe (CHE-11961).
	if begun != 2 {
		t.Fatalf("search transactions = %d, want 2 (strategy probe + normal query, no fallback)", begun)
	}
}

func TestSearchIssues_FuzzyFallbackSkippedForShortQueryAndNumbers(t *testing.T) {
	for _, q := range []string{"ab", "123", "ZZ-123", "đa"} {
		if _, begun := searchIssueIDs(t, "q="+url.QueryEscape(q)); begun != 1 {
			t.Errorf("q=%q opened %d search transactions, want 1", q, begun)
		}
	}
}

func TestSearchIssues_FuzzyFallbackSkippedOnLaterPages(t *testing.T) {
	dbfx.Issue(t, "fuzzy search")

	if _, begun := searchIssueIDs(t, "offset=20&q="+url.QueryEscape("fuzy serch")); begun != 2 {
		t.Fatalf("search transactions = %d, want 2 on a later page (driving probe + normal query, no fallback)", begun)
	}
}

func indexOfID(ids []string, id string) int {
	for i, got := range ids {
		if got == id {
			return i
		}
	}
	return -1
}

// fuzzyIDsAs runs SearchIssues as userID and reports the matched issue IDs and
// how many search transactions ran (2 means the typo fallback fired).
func fuzzyIDsAs(t *testing.T, userID, rawQuery string) ([]string, int) {
	t.Helper()
	counter := &countingTxStarter{inner: testHandler.TxStarter}
	h := *testHandler
	h.TxStarter = counter
	path := fmt.Sprintf("/api/issues/search?workspace_id=%s&limit=50&%s", testWorkspaceID, rawQuery)
	req := newRequest("GET", path, nil)
	req.Header.Set("X-User-ID", userID)
	w := httptest.NewRecorder()
	h.SearchIssues(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("SearchIssues(%q): expected 200, got %d: %s", rawQuery, w.Code, w.Body.String())
	}
	var response struct {
		Issues []SearchIssueResponse `json:"issues"`
	}
	if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
		t.Fatalf("decode search response: %v", err)
	}
	ids := make([]string, 0, len(response.Issues))
	for _, issue := range response.Issues {
		ids = append(ids, issue.ID)
	}
	return ids, int(counter.begun.Load())
}

// A typo query with project_id must stay inside that project: the normal query
// scopes to it, so the fallback must too (CHE-6930 P1).
func TestSearchIssues_FuzzyFallbackKeepsProjectFilter(t *testing.T) {
	target := dbfx.Project(t, "fuzzy scope target")
	other := dbfx.Project(t, "fuzzy scope other")
	inTarget := dbfx.Issue(t, "marmoset telemetry exporter", testutil.Cols{"project_id": target})
	inOther := dbfx.Issue(t, "marmoset telemetry exporter", testutil.Cols{"project_id": other})
	noProject := dbfx.Issue(t, "marmoset telemetry exporter")

	ids, begun := searchIssueIDs(t, "project_id="+target+"&q="+url.QueryEscape("marmoet telemetri exportr"))
	if begun != 3 {
		t.Fatalf("search transactions = %d, want 3 (driving probe + normal query + fallback)", begun)
	}
	if !containsID(ids, inTarget) {
		t.Fatalf("scoped typo search missed the issue in the target project; got %v", ids)
	}
	if containsID(ids, inOther) || containsID(ids, noProject) {
		t.Fatalf("scoped typo search leaked issues outside the project; got %v", ids)
	}
}

// A typo query must not reach an issue in a project the reader cannot see: the
// normal query excludes hidden projects, so the fallback must too (CHE-6930 P1).
func TestSearchIssues_FuzzyFallbackExcludesHiddenProjects(t *testing.T) {
	f := newPrivateProjectFixture(t)
	secret := dbfx.Issue(t, "quokka telemetry exporter", testutil.Cols{"project_id": f.projectID})
	open := dbfx.Issue(t, "quokka telemetry exporter")
	query := "q=" + url.QueryEscape("quoka telemetri exportr")

	outsider, begun := fuzzyIDsAs(t, f.outsider, query)
	if begun != 3 {
		t.Fatalf("search transactions = %d, want 3 (driving probe + normal query + fallback)", begun)
	}
	if containsID(outsider, secret) {
		t.Fatalf("typo search returned an issue from a private project to an outsider; got %v", outsider)
	}
	if !containsID(outsider, open) {
		t.Fatalf("typo search lost the visible issue for the outsider; got %v", outsider)
	}
	if insider, _ := fuzzyIDsAs(t, f.insider, query); !containsID(insider, secret) {
		t.Fatalf("typo search hid the private issue from a project member; got %v", insider)
	}
}
