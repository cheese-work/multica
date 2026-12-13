package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var jevAskedAt = time.Date(2026, 11, 2, 10, 0, 0, 0, ictZone)

// n decided rows; the first `agreed` match Cheese's answer. Each was decided one minute after the ask.
func jevFixtureRows(n, agreed int) ([]jevShadowRow, []jevAsk) {
	var rows []jevShadowRow
	var asks []jevAsk
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("ask-%d", i)
		pick, answer := "Proceed", "Proceed"
		if i >= agreed {
			answer = "Hold"
		}
		rows = append(rows, jevShadowRow{At: jevAskedAt.Add(time.Minute).Format(time.RFC3339), ID: id, Class: "reversible", Route: "jev", Reason: "decided", Pick: pick})
		asks = append(asks, jevAsk{ID: id, CreatedAt: jevAskedAt.UTC().Format(time.RFC3339), Answer: answer})
	}
	return rows, asks
}

func TestJevShadowStatsZeroData(t *testing.T) {
	s := jevShadowStats(nil, nil, nil)
	if s.Asks != 0 || s.Agreed != 0 || s.Rate != 0 || s.InScope != 0 || s.Within10 != 0 || s.Within10Rate != 0 || s.GateHolds {
		t.Fatalf("zero data: %+v, want all zero and the gate not holding", s)
	}
}

func TestJevShadowStatsLiveGate(t *testing.T) {
	cases := []struct {
		name          string
		n, agreed     int
		wantHold      bool
		wantRate      float64
		wantAskCounts int
	}{
		{"90% on 20 holds", 20, 18, true, 0.9, 20},
		{"all agree on 20 holds", 20, 20, true, 1, 20},
		{"85% on 20 does not hold", 20, 17, false, 0.85, 20},
		{"100% on 19 does not hold", 19, 19, false, 1, 19},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, asks := jevFixtureRows(tc.n, tc.agreed)
			s := jevShadowStats(rows, asks, nil)
			if s.GateHolds != tc.wantHold || s.Rate != tc.wantRate || s.Asks != tc.wantAskCounts || s.Agreed != tc.agreed {
				t.Fatalf("%+v, want hold=%v rate=%v asks=%d agreed=%d", s, tc.wantHold, tc.wantRate, tc.wantAskCounts, tc.agreed)
			}
		})
	}
}

// Only asks Cheese has answered are graded; Cheese-routed rows never are.
func TestJevShadowStatsGradesAnsweredJevRowsOnly(t *testing.T) {
	rows, asks := jevFixtureRows(3, 3)
	asks[2].Answer = ""
	rows = append(rows, jevShadowRow{At: jevAskedAt.Format(time.RFC3339), ID: "cheese-1", Class: "irreversible", Route: "cheese", Reason: "excluded"})
	asks = append(asks, jevAsk{ID: "cheese-1", CreatedAt: jevAskedAt.UTC().Format(time.RFC3339), Answer: "Proceed"})
	s := jevShadowStats(rows, asks, nil)
	if s.Asks != 2 || s.Agreed != 2 {
		t.Fatalf("graded %d agreed %d, want 2 and 2: %+v", s.Asks, s.Agreed, s)
	}
}

// In scope = every logged ask that is not an excluded class. Decided in time = Jev picked within 10 minutes of the ask.
func TestJevShadowStatsTenMinuteShare(t *testing.T) {
	at := func(d time.Duration) string { return jevAskedAt.Add(d).Format(time.RFC3339) }
	created := jevAskedAt.UTC().Format(time.RFC3339)
	rows := []jevShadowRow{
		{At: at(9 * time.Minute), ID: "a", Class: "reversible", Route: "jev", Reason: "decided", Pick: "Proceed"},
		{At: at(10 * time.Minute), ID: "b", Class: "reversible", Route: "jev", Reason: "decided", Pick: "Proceed"},
		{At: at(11 * time.Minute), ID: "c", Class: "spend", Route: "jev", Reason: "decided", Pick: "Proceed"},
		{At: at(time.Minute), ID: "d", Class: "deploy", Route: "cheese", Reason: "unsure"},
		{At: at(time.Minute), ID: "e", Class: "irreversible", Route: "cheese", Reason: "excluded"},
		{At: at(time.Minute), ID: "missing", Class: "reversible", Route: "jev", Reason: "decided", Pick: "Proceed"},
	}
	asks := []jevAsk{{ID: "a", CreatedAt: created}, {ID: "b", CreatedAt: created}, {ID: "c", CreatedAt: created}, {ID: "d", CreatedAt: created}, {ID: "e", CreatedAt: created}}
	s := jevShadowStats(rows, asks, nil)
	if s.InScope != 5 || s.Within10 != 2 || s.Within10Rate != 0.4 {
		t.Fatalf("in scope %d, within 10 min %d, rate %v; want 5, 2, 0.4", s.InScope, s.Within10, s.Within10Rate)
	}
}

func TestReadJevShadowLog(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "shadow.jsonl")
	line := `{"at":"2026-11-02T10:01:00+07:00","id":"x","class":"reversible","route":"jev","reason":"decided","pick":"Hold","confidence":0.9}`
	if err := os.WriteFile(good, []byte(line+"\n\n"+line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rows, err := readJevShadowLog(good)
	if err != nil || len(rows) != 2 || rows[0].Pick != "Hold" || rows[0].Route != "jev" {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	bad := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(bad, []byte("{not json}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readJevShadowLog(bad); err == nil || !strings.Contains(err.Error(), "line 1") {
		t.Fatalf("bad log: err=%v, want a line-numbered error", err)
	}
	if _, err := readJevShadowLog(filepath.Join(dir, "missing.jsonl")); err == nil {
		t.Fatal("missing log must be an error")
	}
}

func jevFeed() map[string]any {
	return map[string]any{
		"enabled": true, "decisions": []any{},
		"waivers": []any{
			map[string]any{"agent_id": "a1", "agent": "x99-claude-sonnet-200k", "count": 3},
			map[string]any{"agent_id": "a2", "agent": "x99-codex-luna-2", "count": 1},
		},
		"jev": map[string]any{"decisions": 4, "vetoed": 1, "veto_rate": 0.25, "excluded_class_decisions": 0},
	}
}

func TestAgentDecisionMarkdownShowsWaiversAndJevMetrics(t *testing.T) {
	rows, asks := jevFixtureRows(20, 18)
	feed := jevFeed()
	feed["jev_asks"] = asks
	var b strings.Builder
	if err := writeAgentDecisionMarkdown(&b, feed, &jevShadowLog{Rows: rows}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Waivers (WAIVED, not PASS)", "x99-claude-sonnet-200k: 3", "x99-codex-luna-2: 1",
		"Jev: 4 decisions", "veto rate 25%", "excluded-class decisions: 0",
		"Shadow agreement with Cheese: 90% (18 of 20 asks)", "decided within 10 minutes: 100% (20 of 20 in-scope asks)",
		"Live-mode gate: HOLDS",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("markdown lacks %q:\n%s", want, b.String())
		}
	}
}

func TestAgentDecisionMarkdownGateDoesNotHold(t *testing.T) {
	rows, asks := jevFixtureRows(12, 12)
	feed := jevFeed()
	feed["jev_asks"] = asks
	var b strings.Builder
	if err := writeAgentDecisionMarkdown(&b, feed, &jevShadowLog{Rows: rows}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "Live-mode gate: NOT MET (needs 90% on at least 20 asks; now 100% on 12)") {
		t.Errorf("gate line missing:\n%s", b.String())
	}
}

func TestAgentDecisionMarkdownWithNoJevData(t *testing.T) {
	feed := map[string]any{"enabled": true, "decisions": []any{}, "waivers": []any{}, "jev": map[string]any{"decisions": 0, "vetoed": 0, "veto_rate": 0, "excluded_class_decisions": 0}}
	var b strings.Builder
	if err := writeAgentDecisionMarkdown(&b, feed, &jevShadowLog{}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Waivers (WAIVED, not PASS): none", "Jev: 0 decisions", "veto rate 0%", "excluded-class decisions: 0",
		"Shadow agreement with Cheese: no graded asks", "Live-mode gate: NOT MET (needs 90% on at least 20 asks; now 0% on 0)"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("markdown lacks %q:\n%s", want, b.String())
		}
	}
}

func TestAgentDecisionMarkdownFlagsExcludedClassDecisions(t *testing.T) {
	feed := jevFeed()
	feed["jev"] = map[string]any{"decisions": 4, "vetoed": 0, "veto_rate": 0, "excluded_class_decisions": 2}
	var b strings.Builder
	if err := writeAgentDecisionMarkdown(&b, feed, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "excluded-class decisions: 2 (must be 0)") {
		t.Errorf("non-zero excluded count not flagged:\n%s", b.String())
	}
	if !strings.Contains(b.String(), "Shadow log not given") {
		t.Errorf("missing log not stated:\n%s", b.String())
	}
}

// The command reads the shadow log, asks the server about the Jev-decided ids and prints the verdict.
func TestAgentDecisionBriefCommandUsesShadowLog(t *testing.T) {
	rows, asks := jevFixtureRows(20, 19)
	dir := t.TempDir()
	logPath := filepath.Join(dir, "shadow.jsonl")
	var lines []string
	for _, r := range rows {
		raw, _ := json.Marshal(r)
		lines = append(lines, string(raw))
	}
	lines = append(lines, `{"at":"2026-11-02T10:00:00+07:00","id":"cheese-1","class":"irreversible","route":"cheese","reason":"excluded"}`)
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var gotMethod string
	var gotIDs []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		if r.Method == http.MethodPost {
			var body struct {
				JevAsk []string `json:"jev_ask"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode brief post body: %v", err)
			}
			gotIDs = body.JevAsk
		} else {
			gotIDs = r.URL.Query()["jev_ask"]
		}
		feed := jevFeed()
		feed["jev_asks"] = asks
		json.NewEncoder(w).Encode(feed)
	}))
	defer server.Close()
	t.Setenv("MULTICA_SERVER_URL", server.URL)
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	brief, _, _ := rootCmd.Find([]string{"decision", "brief"})
	for k, v := range map[string]string{"format": "markdown", "jev-shadow-log": logPath} {
		if err := brief.Flags().Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	defer brief.Flags().Set("format", "json")
	defer brief.Flags().Set("jev-shadow-log", "")
	out, err := captureStdout(t, func() error { return brief.RunE(brief, nil) })
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("method = %s, want POST when shadow log has Jev ids", gotMethod)
	}
	if len(gotIDs) != 20 {
		t.Fatalf("server asked about %d ids, want the 20 Jev-decided ones (not the Cheese-routed one): %v", len(gotIDs), gotIDs)
	}
	if !strings.Contains(out, "Shadow agreement with Cheese: 95% (19 of 20 asks)") || !strings.Contains(out, "Live-mode gate: HOLDS") {
		t.Errorf("output:\n%s", out)
	}
}

func TestAgentDecisionMarkdownListsJevCardDecisions(t *testing.T) {
	feed := map[string]any{
		"enabled":   true,
		"decisions": []any{},
		"jev_decisions": []any{
			map[string]any{
				"answer_id":        "a1",
				"request_id":       "r1",
				"identifier":       "CHE-101",
				"option":           "Option B",
				"confidence":       0.85,
				"state":            "effective",
				"review_target_at": "2026-10-31T10:00:00Z",
				"link":             "/acme/issues/CHE-101#comment-c1",
				"decider":          "Jev for owner",
				"decider_display":  "Jev for owner",
			},
			map[string]any{
				"answer_id":        "a2",
				"request_id":       "r2",
				"identifier":       "CHE-102",
				"option":           "Option A",
				"confidence":       0.9,
				"state":            "disclaimed",
				"disclaim_reason":  "human",
				"review_target_at": "2026-10-31T10:00:00Z",
				"link":             "/acme/issues/CHE-102#comment-c2",
				"decider":          "Jev for owner",
			},
		},
		"waivers": []any{},
		"jev":     map[string]any{"decisions": 2, "vetoed": 1, "veto_rate": 0.5, "excluded_class_decisions": 0},
	}
	var b strings.Builder
	if err := writeAgentDecisionMarkdown(&b, feed, nil); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		"Jev decisions:",
		"CHE-101 · Option B · effective",
		"Decided by Jev for owner (agent decision, confidence 0.85).",
		"CHE-102 · Option A · disclaimed",
		"Disclaimed: human",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("markdown lacks %q:\n%s", want, out)
		}
	}
}


func at(d time.Duration) string { return jevAskedAt.Add(d).Format(time.RFC3339) }

// Budget and API-error attempts are never logged, so the server counts the asks of the window.
func TestJevShadowStatsDenominatorCountsUnloggedAsks(t *testing.T) {
	created := jevAskedAt.UTC().Format(time.RFC3339)
	rows := []jevShadowRow{{At: at(time.Minute), ID: "a", Class: "reversible", Route: "jev", Reason: "decided", Pick: "Proceed"}}
	asks := []jevAsk{{ID: "a", CreatedAt: created}}
	s := jevShadowStats(rows, asks, &jevWindow{Since: jevAskedAt, InScope: 4})
	if s.InScope != 4 || s.Within10 != 1 || s.Within10Rate != 0.25 {
		t.Fatalf("in scope %d, within 10 min %d, rate %v; want 4, 1, 0.25", s.InScope, s.Within10, s.Within10Rate)
	}
}

func TestJevWindowOf(t *testing.T) {
	if jevWindowOf(map[string]any{}) != nil {
		t.Fatal("a feed without the count must give no window")
	}
	w := jevWindowOf(map[string]any{"jev_in_scope": float64(7), "jev_since": jevAskedAt.UTC().Format(time.RFC3339)})
	if w == nil || w.InScope != 7 || !w.Since.Equal(jevAskedAt) {
		t.Fatalf("window = %+v", w)
	}
}

func runBriefCommand(t *testing.T, server *httptest.Server, flags map[string]string) (string, error) {
	t.Helper()
	t.Setenv("MULTICA_SERVER_URL", server.URL)
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	brief, _, _ := rootCmd.Find([]string{"decision", "brief"})
	flags["format"] = "markdown"
	for k, v := range flags {
		if err := brief.Flags().Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	defer brief.Flags().Set("format", "json")
	defer brief.Flags().Set("jev-shadow-log", "")
	return captureStdout(t, func() error { return brief.RunE(brief, nil) })
}

// The documented brief command has no flag: it reads the Jev decider's own log.
func TestAgentDecisionBriefReadsDefaultShadowLog(t *testing.T) {
	rows, asks := jevFixtureRows(20, 20)
	dir := t.TempDir()
	var lines []string
	for _, r := range rows {
		raw, _ := json.Marshal(r)
		lines = append(lines, string(raw))
	}
	if err := os.WriteFile(filepath.Join(dir, "shadow.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JEV_STATE_DIR", dir)
	var gotMethod, gotSince string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		if r.Method == http.MethodPost {
			var body struct {
				Since string `json:"since"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotSince = body.Since
		} else {
			gotSince = r.URL.Query().Get("since")
		}
		feed := jevFeed()
		feed["jev_asks"] = asks
		feed["jev_in_scope"] = 25
		feed["jev_since"] = gotSince
		json.NewEncoder(w).Encode(feed)
	}))
	defer server.Close()
	out, err := runBriefCommand(t, server, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || gotSince == "" {
		t.Errorf("gotMethod=%s gotSince=%q, want POST with since", gotMethod, gotSince)
	}
	for _, want := range []string{"Live-mode gate: HOLDS", "(20 of 25 in-scope asks)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestAgentDecisionBriefSaysWhenDefaultShadowLogIsMissing(t *testing.T) {
	t.Setenv("JEV_STATE_DIR", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(jevFeed()) }))
	defer server.Close()
	out, err := runBriefCommand(t, server, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Shadow log not found") || !strings.Contains(out, "Live-mode gate: NOT MET") {
		t.Errorf("missing log not stated as an unmet gate:\n%s", out)
	}
}

func TestAgentDecisionBriefPosts1000UUIDsWithoutHTTP414(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "shadow.jsonl")
	var lines []string
	var asks []jevAsk
	created := jevAskedAt.UTC().Format(time.RFC3339)
	for i := 0; i < 1000; i++ {
		id := fmt.Sprintf("11111111-1111-4111-8111-%012d", i)
		row := jevShadowRow{At: jevAskedAt.Add(time.Minute).Format(time.RFC3339), ID: id, Class: "reversible", Route: "jev", Reason: "decided", Pick: "Proceed"}
		raw, _ := json.Marshal(row)
		lines = append(lines, string(raw))
		asks = append(asks, jevAsk{ID: id, CreatedAt: created, Answer: "Proceed"})
	}
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var postCount int
	var gotIDs int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && len(r.URL.RawQuery) > 8192 {
			http.Error(w, "414 Request-URI Too Large", http.StatusRequestURITooLong)
			return
		}
		if r.Method != http.MethodPost {
			t.Fatalf("unexpected method %s (query bytes=%d)", r.Method, len(r.URL.RawQuery))
		}
		postCount++
		var body struct {
			JevAsk []string `json:"jev_ask"`
			Since  string   `json:"since"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		gotIDs = len(body.JevAsk)
		feed := jevFeed()
		feed["jev_asks"] = asks
		feed["jev_in_scope"] = 1000
		feed["jev_since"] = body.Since
		json.NewEncoder(w).Encode(feed)
	}))
	defer server.Close()

	out, err := runBriefCommand(t, server, map[string]string{"jev-shadow-log": logPath})
	if err != nil {
		t.Fatal(err)
	}
	if postCount != 1 || gotIDs != 1000 {
		t.Fatalf("postCount=%d gotIDs=%d, want 1 and 1000", postCount, gotIDs)
	}
	if !strings.Contains(out, "100% (1000 of 1000 asks)") || !strings.Contains(out, "Live-mode gate: HOLDS") {
		t.Errorf("unexpected output:\n%s", out)
	}
}

func TestAgentDecisionBriefFallsBackToChunkedGetOnRollingUpgrade(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			dir := t.TempDir()
			logPath := filepath.Join(dir, "shadow.jsonl")
			var lines []string
			asksByID := map[string]jevAsk{}
			created := jevAskedAt.UTC().Format(time.RFC3339)
			for i := 0; i < 250; i++ {
				id := fmt.Sprintf("22222222-2222-4222-8222-%012d", i)
				row := jevShadowRow{At: jevAskedAt.Add(time.Minute).Format(time.RFC3339), ID: id, Class: "reversible", Route: "jev", Reason: "decided", Pick: "Proceed"}
				raw, _ := json.Marshal(row)
				lines = append(lines, string(raw))
				asksByID[id] = jevAsk{ID: id, CreatedAt: created, Answer: "Proceed"}
			}
			if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			var getChunks int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					http.Error(w, "not available", status)
					return
				}
				getChunks++
				ids := r.URL.Query()["jev_ask"]
				if len(ids) > 100 {
					t.Fatalf("chunk size %d > 100", len(ids))
				}
				var chunkAsks []jevAsk
				for _, id := range ids {
					if a, ok := asksByID[id]; ok {
						chunkAsks = append(chunkAsks, a)
					}
				}
				feed := jevFeed()
				feed["jev_asks"] = chunkAsks
				feed["jev_in_scope"] = 250
				feed["jev_since"] = r.URL.Query().Get("since")
				json.NewEncoder(w).Encode(feed)
			}))
			defer server.Close()

			out, err := runBriefCommand(t, server, map[string]string{"jev-shadow-log": logPath})
			if err != nil {
				t.Fatal(err)
			}
			if getChunks != 3 {
				t.Fatalf("getChunks = %d, want 3 chunks for 250 asks", getChunks)
			}
			if !strings.Contains(out, "100% (250 of 250 asks)") || !strings.Contains(out, "Live-mode gate: HOLDS") {
				t.Errorf("unexpected output:\n%s", out)
			}
		})
	}
}
