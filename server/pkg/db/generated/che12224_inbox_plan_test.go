package db

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const legacyCountUnreadInboxByWorkspaceSQL = `
SELECT newest.workspace_id, count(*) AS count
FROM (
    SELECT DISTINCT ON (i.workspace_id, COALESCE(i.issue_id, i.id))
        i.workspace_id, i.read
    FROM inbox_item i
    JOIN member m ON m.workspace_id = i.workspace_id AND m.user_id = i.recipient_id
        AND m.role IN ('owner', 'admin', 'member', 'guest')
    WHERE i.recipient_type = 'member'
      AND i.recipient_id = $1
      AND i.archived = false
      AND inbox_item_visible(i.type, i.chat_session_id, i.workspace_id, i.recipient_id)
      AND (i.snoozed_until IS NULL OR i.snoozed_until <= now())
      AND NOT EXISTS (
          SELECT 1 FROM issue private_issue
          JOIN project private_project ON private_project.id = private_issue.project_id
          WHERE private_issue.id = i.issue_id
            AND private_project.visibility = 'private'
            AND NOT EXISTS (
                SELECT 1 FROM project_member pm
                WHERE pm.project_id = private_project.id AND pm.user_id = i.recipient_id
            )
      )
      AND (m.role <> 'guest' OR EXISTS (
          SELECT 1 FROM issue guest_issue
          JOIN project_member gpm ON gpm.project_id = guest_issue.project_id AND gpm.user_id = i.recipient_id
          WHERE guest_issue.id = i.issue_id
      ))
    ORDER BY i.workspace_id, COALESCE(i.issue_id, i.id), i.created_at DESC
) newest
WHERE newest.read = false
GROUP BY newest.workspace_id
`

const legacyCountUnreadInboxSQL = `
SELECT count(*) FROM inbox_item i
WHERE i.workspace_id = $1
  AND i.recipient_type = $2
  AND i.recipient_id = $3
  AND i.read = false
  AND i.archived = false
  AND inbox_item_visible(i.type, i.chat_session_id, i.workspace_id, i.recipient_id)
  AND (i.snoozed_until IS NULL OR i.snoozed_until <= now())
  AND ($4::uuid[] IS NULL OR NOT (COALESCE(
      (SELECT hidden_issue.project_id FROM issue hidden_issue WHERE hidden_issue.id = i.issue_id),
      '00000000-0000-0000-0000-000000000000'::uuid) = ANY($4::uuid[])))
`

const legacyListInboxItemsSQL = `
SELECT i.id, i.workspace_id, i.recipient_type, i.recipient_id, i.type, i.severity, i.issue_id, i.title, i.body, i.read, i.archived, i.created_at, i.actor_type, i.actor_id, i.details, i.chat_session_id, i.chat_message_id, i.dedupe_key, i.updated_at, i.section, i.snoozed_until, i.snoozed_at, i.returned_at,
       iss.number AS issue_number,
       iss.status AS issue_status,
       iss.priority AS issue_priority,
       iss.project_id AS issue_project_id,
       iss.assignee_type AS issue_assignee_type,
       iss.assignee_id AS issue_assignee_id,
       iss.due_date AS issue_due_date,
       ARRAY(SELECT il.label_id::text FROM issue_to_label il
             WHERE iss.id IS NOT NULL AND il.issue_id = iss.id
             ORDER BY il.label_id)::text[] AS issue_label_ids,
       iss.title AS issue_title
FROM inbox_item i
LEFT JOIN issue iss ON iss.id = i.issue_id
WHERE i.workspace_id = $1 AND i.recipient_type = $2 AND i.recipient_id = $3 AND i.archived = false
  AND inbox_item_visible(i.type, i.chat_session_id, i.workspace_id, i.recipient_id)
  AND (i.snoozed_until IS NULL OR i.snoozed_until <= now())
  AND ($4::uuid[] IS NULL OR NOT (COALESCE(iss.project_id, '00000000-0000-0000-0000-000000000000'::uuid) = ANY($4::uuid[])))
ORDER BY GREATEST(COALESCE(i.updated_at, i.created_at), i.returned_at) DESC, i.id DESC
LIMIT $5
`

const legacyListSnoozedInboxSQL = `
SELECT g.issue_id::uuid AS issue_id,
       newest.id AS item_id,
       g.snoozed_until::timestamptz AS snoozed_until,
       g.snoozed_at::timestamptz AS snoozed_at,
       g.updates::bigint AS updates,
       iss.number AS issue_number,
       iss.title AS issue_title,
       iss.status AS issue_status
FROM (
    SELECT i.issue_id,
           max(i.snoozed_until) AS snoozed_until,
           min(i.snoozed_at) AS snoozed_at,
           count(*) FILTER (WHERE i.snoozed_at IS NOT NULL AND i.created_at > i.snoozed_at) AS updates
    FROM inbox_item i
    WHERE i.workspace_id = $1
      AND i.recipient_type = 'member'
      AND i.recipient_id = $2
      AND i.archived = false
      AND i.issue_id IS NOT NULL
      AND i.snoozed_until > now()
      AND ($3::uuid[] IS NULL OR NOT EXISTS (
          SELECT 1 FROM issue hidden_issue
          WHERE hidden_issue.id = i.issue_id
            AND COALESCE(hidden_issue.project_id, '00000000-0000-0000-0000-000000000000'::uuid) = ANY($3::uuid[])
      ))
    GROUP BY i.issue_id
) g
JOIN LATERAL (
    SELECT n.id
    FROM inbox_item n
    WHERE n.workspace_id = $1
      AND n.recipient_type = 'member'
      AND n.recipient_id = $2
      AND n.issue_id = g.issue_id
      AND n.archived = false
    ORDER BY n.created_at DESC, n.id DESC
    LIMIT 1
) newest ON true
LEFT JOIN issue iss ON iss.id = g.issue_id
ORDER BY g.snoozed_until ASC, g.issue_id
`

func inboxSQLLiteral(arg any) string {
	switch v := arg.(type) {
	case pgtype.UUID:
		if !v.Valid {
			return "NULL::uuid"
		}
		return fmt.Sprintf("'%s'::uuid", formatUUIDBytes(v))
	case []pgtype.UUID:
		if v == nil {
			return "NULL::uuid[]"
		}
		elems := make([]string, len(v))
		for i, u := range v {
			elems[i] = inboxSQLLiteral(u)
		}
		return "ARRAY[" + strings.Join(elems, ",") + "]::uuid[]"
	case string:
		return "'" + strings.ReplaceAll(v, "'", "''") + "'::text"
	case int32:
		return fmt.Sprintf("%d::int", v)
	default:
		panic(fmt.Sprintf("unsupported inbox EXPLAIN arg type %T", arg))
	}
}

func runInboxExplainPreparedWithMode(ctx context.Context, tx pgx.Tx, mode, stmtName, query string, args ...any) (che12146ExplainStats, []byte, error) {
	if _, err := tx.Exec(ctx, "SAVEPOINT sp_inbox_explain"); err != nil {
		return che12146ExplainStats{}, nil, err
	}
	defer func() {
		_, _ = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_inbox_explain")
	}()
	if _, err := tx.Exec(ctx, "SET LOCAL plan_cache_mode = "+mode); err != nil {
		return che12146ExplainStats{}, nil, err
	}
	if _, err := tx.Exec(ctx, "PREPARE "+stmtName+" AS "+query); err != nil {
		return che12146ExplainStats{}, nil, err
	}
	defer func() {
		_, _ = tx.Exec(ctx, "DEALLOCATE "+stmtName)
	}()

	lits := make([]string, len(args))
	for i, arg := range args {
		lits[i] = inboxSQLLiteral(arg)
	}
	execSQL := "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE " + stmtName
	if len(lits) > 0 {
		execSQL += "(" + strings.Join(lits, ", ") + ")"
	}
	var raw []byte
	if err := tx.QueryRow(ctx, execSQL).Scan(&raw); err != nil {
		return che12146ExplainStats{}, nil, err
	}

	return parseDetailedExplainJSON(raw)
}

func parseDetailedExplainJSON(raw []byte) (che12146ExplainStats, []byte, error) {
	var plans []struct {
		Plan          map[string]any `json:"Plan"`
		ExecutionTime float64        `json:"Execution Time"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		return che12146ExplainStats{}, raw, fmt.Errorf("parse explain json: %w: %s", err, raw)
	}
	st := che12146ExplainStats{
		relationRows: make(map[string]float64),
	}
	st.executionMs = plans[0].ExecutionTime
	num := func(m map[string]any, key string) float64 {
		v, _ := m[key].(float64)
		return v
	}
	st.totalCost = num(plans[0].Plan, "Total Cost")
	st.buffers = int64(num(plans[0].Plan, "Shared Hit Blocks") + num(plans[0].Plan, "Shared Read Blocks"))
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		loops := num(node, "Actual Loops")
		examined := (num(node, "Actual Rows") +
			num(node, "Rows Removed by Filter") +
			num(node, "Rows Removed by Index Recheck") +
			num(node, "Rows Removed by Join Filter")) * loops
		st.rowsExamined += examined
		if rel, _ := node["Relation Name"].(string); rel != "" {
			st.relationRows[rel] += examined
		}
		if node["Node Type"] == "Seq Scan" {
			if rel, _ := node["Relation Name"].(string); rel != "" {
				st.seqScans = append(st.seqScans, rel)
			}
		}
		if idx, _ := node["Index Name"].(string); idx != "" {
			st.indexes = append(st.indexes, idx)
		}
		subs, _ := node["Plans"].([]any)
		for _, sub := range subs {
			if m, ok := sub.(map[string]any); ok {
				walk(m)
			}
		}
	}
	walk(plans[0].Plan)
	return st, raw, nil
}

type inboxSeedFixture struct {
	usr              string
	otherUsr         string
	wsOwner          string
	wsMember         string
	wsGuest          string
	wsFormer         string
	projPubOwner     string
	projPrivAllowed  string
	projPrivHidden   string
	projGuestAllowed string
	projGuestHidden  string
	agOwner          string
	csVisible        string
	csCmdOnly        string
	csOtherUser      string
	hiddenProjIDs    []pgtype.UUID
	snoozedPrivIssue string
	snoozedPubIssue1 string
	snoozedPubIssue2 string
}

func seedCHE12224InboxFixture(ctx context.Context, t *testing.T, tx pgx.Tx) inboxSeedFixture {
	t.Helper()
	var f inboxSeedFixture

	if err := tx.QueryRow(ctx, `INSERT INTO "user" (name, email) VALUES ('che12224-u1', 'che12224-u1@example.com') RETURNING id::text`).Scan(&f.usr); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO "user" (name, email) VALUES ('che12224-u2', 'che12224-u2@example.com') RETURNING id::text`).Scan(&f.otherUsr); err != nil {
		t.Fatal(err)
	}
	for dst, slug := range map[*string]string{
		&f.wsOwner:  "che12224-owner",
		&f.wsMember: "che12224-member",
		&f.wsGuest:  "che12224-guest",
		&f.wsFormer: "che12224-former",
	} {
		if err := tx.QueryRow(ctx, `INSERT INTO workspace (name, slug, issue_prefix) VALUES ($1, $1, $2) RETURNING id::text`, slug, strings.ToUpper(slug[len(slug)-3:])).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []struct {
		ws, role string
	}{
		{f.wsOwner, "owner"},
		{f.wsMember, "member"},
		{f.wsGuest, "guest"},
		// wsFormer intentionally has no member row for f.usr.
	} {
		if _, err := tx.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1::uuid, $2::uuid, $3)`, m.ws, f.usr, m.role); err != nil {
			t.Fatal(err)
		}
	}
	// Enable in_app DM channel in wsOwner and disable it in wsMember so dm_reply visibility is tested both ways.
	if _, err := tx.Exec(ctx, `INSERT INTO notification_channel_preference (workspace_id, user_id, source, channel, enabled) VALUES ($1::uuid, $2::uuid, 'dm', 'in_app', true), ($3::uuid, $2::uuid, 'dm', 'in_app', false)`, f.wsOwner, f.usr, f.wsMember); err != nil {
		t.Fatal(err)
	}

	if err := tx.QueryRow(ctx, `INSERT INTO agent (workspace_id, name, runtime_mode, owner_id) VALUES ($1::uuid, 'c24-ag', 'local', $2::uuid) RETURNING id::text`, f.wsOwner, f.usr).Scan(&f.agOwner); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO chat_session (workspace_id, agent_id, creator_id, explicitly_created_at) VALUES ($1::uuid, $2::uuid, $3::uuid, now()) RETURNING id::text`, f.wsOwner, f.agOwner, f.usr).Scan(&f.csVisible); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO chat_session (workspace_id, agent_id, creator_id, explicitly_created_at) VALUES ($1::uuid, $2::uuid, $3::uuid, NULL) RETURNING id::text`, f.wsOwner, f.agOwner, f.usr).Scan(&f.csCmdOnly); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO chat_session (workspace_id, agent_id, creator_id, explicitly_created_at) VALUES ($1::uuid, $2::uuid, $3::uuid, now()) RETURNING id::text`, f.wsOwner, f.agOwner, f.otherUsr).Scan(&f.csOtherUser); err != nil {
		t.Fatal(err)
	}

	for dst, p := range map[*string]struct{ ws, title, vis string }{
		&f.projPubOwner:     {f.wsOwner, "pub-owner", "public"},
		&f.projPrivAllowed:  {f.wsOwner, "priv-allowed", "private"},
		&f.projPrivHidden:   {f.wsOwner, "priv-hidden", "private"},
		&f.projGuestAllowed: {f.wsGuest, "guest-allowed", "public"},
		&f.projGuestHidden:  {f.wsGuest, "guest-hidden", "public"},
	} {
		if err := tx.QueryRow(ctx, `INSERT INTO project (workspace_id, title, visibility) VALUES ($1::uuid, $2, $3) RETURNING id::text`, p.ws, p.title, p.vis).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO project_member (workspace_id, project_id, user_id) VALUES ($1::uuid, $2::uuid, $3::uuid), ($4::uuid, $5::uuid, $3::uuid)`,
		f.wsOwner, f.projPrivAllowed, f.usr, f.wsGuest, f.projGuestAllowed); err != nil {
		t.Fatal(err)
	}
	f.hiddenProjIDs = []pgtype.UUID{
		mustParseUUIDForTest(t, f.projPrivHidden),
		mustParseUUIDForTest(t, "00000000-0000-0000-0000-000000000000"),
	}

	// Scale payload in wsOwner:
	// - 1,200 archived unread rows across 200 issues (so idx_inbox_recipient is polluted by archived rows while idx_inbox_item_active_unread stays small)
	// - 1,000 active read rows across 200 issues, 25% carrying csVisible (testing that inbox_item_visible is not run for read groups)
	// - 200 expired-snooze read rows (so ListSnoozedInbox must skip expired snoozes)
	scaleStmts := []string{
		fmt.Sprintf(`CREATE TEMP TABLE c24_scale_issues ON COMMIT DROP AS
			SELECT gen_random_uuid() AS id, g FROM generate_series(1, 200) g`),
		fmt.Sprintf(`INSERT INTO issue (id, workspace_id, project_id, title, creator_type, creator_id, number)
			SELECT id, '%s'::uuid, '%s'::uuid, 'scale-' || g, 'member', '%s'::uuid, g FROM c24_scale_issues`,
			f.wsOwner, f.projPubOwner, f.usr),
		fmt.Sprintf(`INSERT INTO inbox_item (workspace_id, recipient_type, recipient_id, type, severity, issue_id, title, read, archived, created_at)
			SELECT '%s'::uuid, 'member', '%s'::uuid, 'new_comment', 'info', s.id, 'arch', false, true, now() - ((s.g * 10 + k) || ' minutes')::interval
			FROM c24_scale_issues s, generate_series(1, 6) k`, f.wsOwner, f.usr),
		fmt.Sprintf(`INSERT INTO inbox_item (workspace_id, recipient_type, recipient_id, type, severity, issue_id, title, read, archived, created_at, chat_session_id, snoozed_until)
			SELECT '%s'::uuid, 'member', '%s'::uuid,
			       CASE WHEN k = 1 THEN 'mentioned' ELSE 'new_comment' END,
			       'info', s.id, 'read-active', true, false,
			       now() - ((s.g * 10 + k) || ' seconds')::interval,
			       CASE WHEN k = 1 AND s.g %% 4 = 0 THEN '%s'::uuid ELSE NULL END,
			       CASE WHEN k = 5 THEN now() - interval '2 hours' ELSE NULL END
			FROM c24_scale_issues s, generate_series(1, 5) k`, f.wsOwner, f.usr, f.csVisible),
		// Background traffic for otherUsr so f.usr is selective (< 50%% of table) under auto custom plans.
		fmt.Sprintf(`INSERT INTO inbox_item (workspace_id, recipient_type, recipient_id, type, severity, issue_id, title, read, archived, created_at)
			SELECT '%s'::uuid, 'member', '%s'::uuid, 'new_comment', 'info', s.id, 'other-usr',
			       NOT (k = 1 AND s.g <= 20), (k > 5),
			       now() - ((s.g * 10 + k) || ' minutes')::interval
			FROM c24_scale_issues s, generate_series(1, 10) k`, f.wsOwner, f.otherUsr),
	}
	for _, stmt := range scaleStmts {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed scale: %v\n%s", err, stmt)
		}
	}

	// Behavioral edge-case issues.
	insertIssue := func(ws, proj string, num int) string {
		var id string
		var projArg any = proj
		if proj == "" {
			projArg = nil
		}
		if err := tx.QueryRow(ctx, `INSERT INTO issue (workspace_id, project_id, title, creator_type, creator_id, number) VALUES ($1::uuid, $2::uuid, $3, 'member', $4::uuid, $5) RETURNING id::text`,
			ws, projArg, fmt.Sprintf("edge-%d", num), f.usr, num).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	insertInbox := func(ws, issueID, typ, csID string, read, archived bool, createdAt, snoozedUntil, snoozedAt time.Time) string {
		var id string
		var issArg, csArg, snzUntilArg, snzAtArg any
		if issueID != "" {
			issArg = issueID
		}
		if csID != "" {
			csArg = csID
		}
		if !snoozedUntil.IsZero() {
			snzUntilArg = snoozedUntil
		}
		if !snoozedAt.IsZero() {
			snzAtArg = snoozedAt
		}
		if err := tx.QueryRow(ctx, `INSERT INTO inbox_item (workspace_id, recipient_type, recipient_id, type, severity, issue_id, title, read, archived, created_at, chat_session_id, snoozed_until, snoozed_at)
			VALUES ($1::uuid, 'member', $2::uuid, $3, 'info', $4::uuid, 'edge', $5, $6, $7, $8::uuid, $9, $10) RETURNING id::text`,
			ws, f.usr, typ, issArg, read, archived, createdAt, csArg, snzUntilArg, snzAtArg).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	now := time.Now().UTC()
	// 1. wsOwner: older unread + newer visible read -> 0.
	issReadNewest := insertIssue(f.wsOwner, f.projPubOwner, 1001)
	insertInbox(f.wsOwner, issReadNewest, "assigned", "", false, false, now.Add(-20*time.Minute), time.Time{}, time.Time{})
	insertInbox(f.wsOwner, issReadNewest, "new_comment", "", true, false, now.Add(-10*time.Minute), time.Time{}, time.Time{})

	// 2. wsOwner: older unread (NULL cs) + newer read with INVISIBLE csCmdOnly -> invisible ignored, unread wins -> 1!
	issInvisReadHead := insertIssue(f.wsOwner, f.projPubOwner, 1002)
	insertInbox(f.wsOwner, issInvisReadHead, "assigned", "", false, false, now.Add(-20*time.Minute), time.Time{}, time.Time{})
	insertInbox(f.wsOwner, issInvisReadHead, "mentioned", f.csCmdOnly, true, false, now.Add(-5*time.Minute), time.Time{}, time.Time{})

	// 3. wsOwner: older read (NULL cs) + newer unread with INVISIBLE csOtherUser -> invisible ignored, read wins -> 0!
	issInvisUnreadHead := insertIssue(f.wsOwner, f.projPubOwner, 1003)
	insertInbox(f.wsOwner, issInvisUnreadHead, "new_comment", "", true, false, now.Add(-20*time.Minute), time.Time{}, time.Time{})
	insertInbox(f.wsOwner, issInvisUnreadHead, "mentioned", f.csOtherUser, false, false, now.Add(-5*time.Minute), time.Time{}, time.Time{})

	// 4. wsOwner: private project allowed -> 1; private project hidden -> 0.
	issPrivAllowed := insertIssue(f.wsOwner, f.projPrivAllowed, 1004)
	insertInbox(f.wsOwner, issPrivAllowed, "assigned", "", false, false, now.Add(-4*time.Minute), time.Time{}, time.Time{})
	issPrivHidden := insertIssue(f.wsOwner, f.projPrivHidden, 1005)
	insertInbox(f.wsOwner, issPrivHidden, "assigned", "", false, false, now.Add(-4*time.Minute), time.Time{}, time.Time{})

	// 5. wsOwner: standalone no-issue item (counts in owner ws) + standalone visible dm_reply -> 2.
	insertInbox(f.wsOwner, "", "task_failed", "", false, false, now.Add(-3*time.Minute), time.Time{}, time.Time{})
	insertInbox(f.wsOwner, "", "dm_reply", f.csVisible, false, false, now.Add(-2*time.Minute), time.Time{}, time.Time{})

	// 6. wsOwner: expired snooze unread -> counts in unread (1), excluded from ListSnoozedInbox.
	issExpiredSnz := insertIssue(f.wsOwner, f.projPubOwner, 1006)
	insertInbox(f.wsOwner, issExpiredSnz, "assigned", "", false, false, now.Add(-3*time.Hour), now.Add(-1*time.Hour), now.Add(-4*time.Hour))

	// 7. wsOwner: active snoozes (excluded from unread, included in ListSnoozedInbox; privHidden excluded when hidden_project_ids set).
	f.snoozedPubIssue1 = insertIssue(f.wsOwner, f.projPubOwner, 1007)
	insertInbox(f.wsOwner, f.snoozedPubIssue1, "assigned", "", false, false, now.Add(-50*time.Minute), now.Add(2*time.Hour), now.Add(-40*time.Minute))
	insertInbox(f.wsOwner, f.snoozedPubIssue1, "new_comment", "", true, false, now.Add(-30*time.Minute), now.Add(2*time.Hour), now.Add(-40*time.Minute))
	f.snoozedPubIssue2 = insertIssue(f.wsOwner, f.projPubOwner, 1008)
	insertInbox(f.wsOwner, f.snoozedPubIssue2, "assigned", "", false, false, now.Add(-25*time.Minute), now.Add(1*time.Hour), now.Add(-35*time.Minute))
	f.snoozedPrivIssue = insertIssue(f.wsOwner, f.projPrivHidden, 1009)
	insertInbox(f.wsOwner, f.snoozedPrivIssue, "assigned", "", false, false, now.Add(-20*time.Minute), now.Add(30*time.Minute), now.Add(-30*time.Minute))

	// 8. wsMember: multi-unread on 1 issue -> 1; dm_reply hidden by in_app=false -> 0.
	issMem := insertIssue(f.wsMember, "", 2001)
	insertInbox(f.wsMember, issMem, "assigned", "", false, false, now.Add(-15*time.Minute), time.Time{}, time.Time{})
	insertInbox(f.wsMember, issMem, "new_comment", "", false, false, now.Add(-5*time.Minute), time.Time{}, time.Time{})
	var agMem, csMem string
	if err := tx.QueryRow(ctx, `INSERT INTO agent (workspace_id, name, runtime_mode, owner_id) VALUES ($1::uuid, 'c24-ag-m', 'local', $2::uuid) RETURNING id::text`, f.wsMember, f.usr).Scan(&agMem); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO chat_session (workspace_id, agent_id, creator_id, explicitly_created_at) VALUES ($1::uuid, $2::uuid, $3::uuid, now()) RETURNING id::text`, f.wsMember, agMem, f.usr).Scan(&csMem); err != nil {
		t.Fatal(err)
	}
	insertInbox(f.wsMember, "", "dm_reply", csMem, false, false, now.Add(-2*time.Minute), time.Time{}, time.Time{})

	// 9. wsGuest: no-project issue -> 0; non-member public project -> 0; member project -> 1; standalone -> 0.
	issGuestNoProj := insertIssue(f.wsGuest, "", 3001)
	insertInbox(f.wsGuest, issGuestNoProj, "assigned", "", false, false, now.Add(-10*time.Minute), time.Time{}, time.Time{})
	issGuestHidden := insertIssue(f.wsGuest, f.projGuestHidden, 3002)
	insertInbox(f.wsGuest, issGuestHidden, "assigned", "", false, false, now.Add(-10*time.Minute), time.Time{}, time.Time{})
	issGuestAllowed := insertIssue(f.wsGuest, f.projGuestAllowed, 3003)
	insertInbox(f.wsGuest, issGuestAllowed, "assigned", "", false, false, now.Add(-10*time.Minute), time.Time{}, time.Time{})
	insertInbox(f.wsGuest, "", "task_failed", "", false, false, now.Add(-5*time.Minute), time.Time{}, time.Time{})

	// 10. wsFormer: unread row in workspace user no longer belongs to -> 0.
	issFormer := insertIssue(f.wsFormer, "", 4001)
	insertInbox(f.wsFormer, issFormer, "assigned", "", false, false, now.Add(-5*time.Minute), time.Time{}, time.Time{})

	for _, tbl := range []string{"inbox_item", "issue", "project", "project_member", "member", "chat_session", "agent"} {
		if _, err := tx.Exec(ctx, "ANALYZE "+tbl); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func TestCHE12224CountUnreadInboxByWorkspaceOracleAndPlan(t *testing.T) {
	ctx, tx := oracleTx(t)
	jitLimit := currentJITAboveCost(ctx, t, tx)
	f := seedCHE12224InboxFixture(ctx, t, tx)
	usrUUID := mustParseUUIDForTest(t, f.usr)

	spy := &sqlSpy{DBTX: tx}
	got, err := New(spy).CountUnreadInboxByWorkspace(ctx, usrUUID)
	if err != nil {
		t.Fatal(err)
	}

	legacyRows, err := tx.Query(ctx, legacyCountUnreadInboxByWorkspaceSQL, usrUUID)
	if err != nil {
		t.Fatal(err)
	}
	var want []CountUnreadInboxByWorkspaceRow
	for legacyRows.Next() {
		var r CountUnreadInboxByWorkspaceRow
		if err := legacyRows.Scan(&r.WorkspaceID, &r.Count); err != nil {
			legacyRows.Close()
			t.Fatal(err)
		}
		want = append(want, r)
	}
	legacyRows.Close()

	gotMap := make(map[string]int64, len(got))
	for _, r := range got {
		gotMap[formatUUIDBytes(r.WorkspaceID)] = r.Count
	}
	wantMap := make(map[string]int64, len(want))
	for _, r := range want {
		wantMap[formatUUIDBytes(r.WorkspaceID)] = r.Count
	}
	if !reflect.DeepEqual(gotMap, wantMap) {
		t.Fatalf("CountUnreadInboxByWorkspace parity mismatch:\ngot:  %v\nwant: %v", gotMap, wantMap)
	}
	expected := map[string]int64{
		f.wsOwner:  5, // issInvisReadHead + issPrivAllowed + 2 standalone + issExpiredSnz
		f.wsMember: 1, // issMem only (dm_reply suppressed by in_app=false)
		f.wsGuest:  1, // issGuestAllowed only
	}
	if !reflect.DeepEqual(gotMap, expected) {
		t.Fatalf("CountUnreadInboxByWorkspace counts = %v, want %v", gotMap, expected)
	}

	for _, mode := range []string{"auto", "force_generic_plan"} {
		stats, raw, err := runInboxExplainPreparedWithMode(ctx, tx, mode, "che12224_byws_"+mode, spy.sql, usrUUID)
		if err != nil {
			t.Fatalf("explain mode %s: %v", mode, err)
		}
		t.Logf("CountUnreadInboxByWorkspace (%s): inboxRows=%.0f issueRows=%.0f chatSessionRows=%.0f totalRows=%.0f buffers=%d totalCost=%.1f execMs=%.2f seqScans=%v indexes=%v",
			mode, stats.relationRows["inbox_item"], stats.relationRows["issue"], stats.relationRows["chat_session"], stats.rowsExamined, stats.buffers, stats.totalCost, stats.executionMs, stats.seqScans, stats.indexes)
		if mode == "force_generic_plan" && !strings.Contains(string(raw), "$1") {
			t.Fatalf("force_generic_plan did not produce generic parameterized plan:\n%s", raw)
		}
		if containsString(stats.seqScans, "inbox_item") || containsString(stats.seqScans, "issue") || containsString(stats.seqScans, "project") {
			t.Fatalf("%s: unexpected Seq Scan in %v:\n%s", mode, stats.seqScans, raw)
		}
		if !containsString(stats.indexes, "idx_inbox_item_active_unread") {
			t.Fatalf("%s: expected idx_inbox_item_active_unread in %v\n%s", mode, stats.indexes, raw)
		}
		if stats.relationRows["inbox_item"] > 80 {
			t.Fatalf("%s: inbox_item examined %.0f rows (want <= 80)\n%s", mode, stats.relationRows["inbox_item"], raw)
		}
		if stats.relationRows["issue"] > 30 {
			t.Fatalf("%s: issue examined %.0f rows (want <= 30)\n%s", mode, stats.relationRows["issue"], raw)
		}
		if stats.totalCost >= jitLimit {
			t.Fatalf("%s: totalCost %.1f >= jit_above_cost %.1f", mode, stats.totalCost, jitLimit)
		}
		if stats.executionMs >= 100 {
			t.Fatalf("%s: execution %.2f ms >= 100 ms", mode, stats.executionMs)
		}
	}

	// Negative control: legacy SQL scans all 1,000+ active inbox_item rows (PG may
	// resolve the correlated private_project check via Nested Loop on issue or Hash/Memoize).
	legacyStats, _, err := runInboxExplainPreparedWithMode(ctx, tx, "auto", "che12224_byws_legacy", legacyCountUnreadInboxByWorkspaceSQL, usrUUID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("legacy CountUnreadInboxByWorkspace control: inboxRows=%.0f issueRows=%.0f totalRows=%.0f buffers=%d execMs=%.2f",
		legacyStats.relationRows["inbox_item"], legacyStats.relationRows["issue"], legacyStats.rowsExamined, legacyStats.buffers, legacyStats.executionMs)
	if legacyStats.relationRows["inbox_item"] < 900 || legacyStats.rowsExamined < 5000 {
		t.Fatalf("legacy control did not scan all active rows: inbox=%.0f total=%.0f",
			legacyStats.relationRows["inbox_item"], legacyStats.rowsExamined)
	}
}

func TestCHE12224CountUnreadAndListInboxOracleAndPlan(t *testing.T) {
	ctx, tx := oracleTx(t)
	jitLimit := currentJITAboveCost(ctx, t, tx)
	f := seedCHE12224InboxFixture(ctx, t, tx)
	wsUUID := mustParseUUIDForTest(t, f.wsOwner)
	usrUUID := mustParseUUIDForTest(t, f.usr)

	spy := &sqlSpy{DBTX: tx}
	q := New(spy)

	for _, tc := range []struct {
		name   string
		hidden []pgtype.UUID
	}{
		{name: "no_hidden", hidden: nil},
		{name: "with_hidden", hidden: f.hiddenProjIDs},
	} {
		// 1. CountUnreadInbox parity + plan
		gotCount, err := q.CountUnreadInbox(ctx, CountUnreadInboxParams{
			WorkspaceID:      wsUUID,
			RecipientType:    "member",
			RecipientID:      usrUUID,
			HiddenProjectIds: tc.hidden,
		})
		if err != nil {
			t.Fatal(err)
		}
		var wantCount int64
		if err := tx.QueryRow(ctx, legacyCountUnreadInboxSQL, wsUUID, "member", usrUUID, tc.hidden).Scan(&wantCount); err != nil {
			t.Fatal(err)
		}
		if gotCount != wantCount {
			t.Fatalf("CountUnreadInbox(%s) = %d, want %d", tc.name, gotCount, wantCount)
		}
		for _, mode := range []string{"auto", "force_generic_plan"} {
			stats, raw, err := runInboxExplainPreparedWithMode(ctx, tx, mode, "che12224_cnt_"+tc.name+"_"+mode, spy.sql, wsUUID, "member", usrUUID, tc.hidden)
			if err != nil {
				t.Fatalf("CountUnreadInbox(%s/%s): %v", tc.name, mode, err)
			}
			t.Logf("CountUnreadInbox (%s/%s): inboxRows=%.0f buffers=%d execMs=%.2f indexes=%v",
				tc.name, mode, stats.relationRows["inbox_item"], stats.buffers, stats.executionMs, stats.indexes)
			if !containsString(stats.indexes, "idx_inbox_item_active_unread") {
				t.Fatalf("%s/%s: expected idx_inbox_item_active_unread in %v\n%s", tc.name, mode, stats.indexes, raw)
			}
			if containsString(stats.seqScans, "inbox_item") {
				t.Fatalf("%s/%s: unexpected Seq Scan on inbox_item:\n%s", tc.name, mode, raw)
			}
			if stats.relationRows["inbox_item"] > 30 {
				t.Fatalf("%s/%s: inbox_item examined %.0f rows (want <= 30)\n%s", tc.name, mode, stats.relationRows["inbox_item"], raw)
			}
			if stats.totalCost >= jitLimit {
				t.Fatalf("%s/%s: totalCost %.1f >= jit_above_cost %.1f", tc.name, mode, stats.totalCost, jitLimit)
			}
		}

		// 2. ListInboxItems parity + plan
		gotItems, err := q.ListInboxItems(ctx, ListInboxItemsParams{
			WorkspaceID:      wsUUID,
			RecipientType:    "member",
			RecipientID:      usrUUID,
			HiddenProjectIds: tc.hidden,
			RowLimit:         200,
		})
		if err != nil {
			t.Fatal(err)
		}
		wantRows, err := tx.Query(ctx, legacyListInboxItemsSQL, wsUUID, "member", usrUUID, tc.hidden, int32(200))
		if err != nil {
			t.Fatal(err)
		}
		var wantItems []ListInboxItemsRow
		for wantRows.Next() {
			var r ListInboxItemsRow
			if err := wantRows.Scan(
				&r.ID, &r.WorkspaceID, &r.RecipientType, &r.RecipientID, &r.Type, &r.Severity, &r.IssueID, &r.Title, &r.Body,
				&r.Read, &r.Archived, &r.CreatedAt, &r.ActorType, &r.ActorID, &r.Details, &r.ChatSessionID, &r.ChatMessageID,
				&r.DedupeKey, &r.UpdatedAt, &r.Section, &r.SnoozedUntil, &r.SnoozedAt, &r.ReturnedAt,
				&r.IssueNumber, &r.IssueStatus, &r.IssuePriority, &r.IssueProjectID, &r.IssueAssigneeType,
				&r.IssueAssigneeID, &r.IssueDueDate, &r.IssueLabelIds, &r.IssueTitle,
			); err != nil {
				wantRows.Close()
				t.Fatal(err)
			}
			wantItems = append(wantItems, r)
		}
		wantRows.Close()
		if len(gotItems) != len(wantItems) {
			t.Fatalf("ListInboxItems(%s) len = %d, want %d", tc.name, len(gotItems), len(wantItems))
		}
		for i := range gotItems {
			if gotItems[i].ID != wantItems[i].ID {
				t.Fatalf("ListInboxItems(%s)[%d].ID = %s, want %s", tc.name, i, formatUUIDBytes(gotItems[i].ID), formatUUIDBytes(wantItems[i].ID))
			}
		}
		for _, mode := range []string{"auto", "force_generic_plan"} {
			stats, raw, err := runInboxExplainPreparedWithMode(ctx, tx, mode, "che12224_list_"+tc.name+"_"+mode, spy.sql, wsUUID, "member", usrUUID, tc.hidden, int32(200))
			if err != nil {
				t.Fatalf("ListInboxItems(%s/%s): %v", tc.name, mode, err)
			}
			t.Logf("ListInboxItems (%s/%s): inboxRows=%.0f issueRows=%.0f buffers=%d execMs=%.2f indexes=%v",
				tc.name, mode, stats.relationRows["inbox_item"], stats.relationRows["issue"], stats.buffers, stats.executionMs, stats.indexes)
			if !containsString(stats.indexes, "idx_inbox_item_active_list") {
				t.Fatalf("%s/%s: expected idx_inbox_item_active_list in %v\n%s", tc.name, mode, stats.indexes, raw)
			}
			if containsString(stats.seqScans, "inbox_item") || containsString(stats.seqScans, "issue") {
				t.Fatalf("%s/%s: unexpected Seq Scan in %v:\n%s", tc.name, mode, stats.seqScans, raw)
			}
			if stats.relationRows["inbox_item"] > 230 {
				t.Fatalf("%s/%s: inbox_item examined %.0f rows (want <= 230 for LIMIT 200)\n%s", tc.name, mode, stats.relationRows["inbox_item"], raw)
			}
		}
	}

	// Negative control for ListInboxItems: dropping idx_inbox_item_active_list forces scanning all 1,000+ active rows.
	if _, err := tx.Exec(ctx, `DROP INDEX idx_inbox_item_active_list`); err != nil {
		t.Fatal(err)
	}
	ctrlStats, _, err := runInboxExplainPreparedWithMode(ctx, tx, "force_generic_plan", "che12224_list_ctrl", spy.sql, wsUUID, "member", usrUUID, []pgtype.UUID(nil), int32(200))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ListInboxItems negative control (no active_list idx): inboxRows=%.0f buffers=%d execMs=%.2f",
		ctrlStats.relationRows["inbox_item"], ctrlStats.buffers, ctrlStats.executionMs)
	if ctrlStats.relationRows["inbox_item"] < 900 {
		t.Fatalf("ListInboxItems negative control examined %.0f rows, expected >= 900", ctrlStats.relationRows["inbox_item"])
	}
}

func TestCHE12224ListSnoozedInboxOracleAndPlan(t *testing.T) {
	ctx, tx := oracleTx(t)
	jitLimit := currentJITAboveCost(ctx, t, tx)
	f := seedCHE12224InboxFixture(ctx, t, tx)
	wsUUID := mustParseUUIDForTest(t, f.wsOwner)
	usrUUID := mustParseUUIDForTest(t, f.usr)

	spy := &sqlSpy{DBTX: tx}
	q := New(spy)

	for _, tc := range []struct {
		name      string
		hidden    []pgtype.UUID
		wantCount int
	}{
		{name: "no_hidden", hidden: nil, wantCount: 3},
		{name: "with_hidden", hidden: f.hiddenProjIDs, wantCount: 2},
	} {
		got, err := q.ListSnoozedInbox(ctx, ListSnoozedInboxParams{
			WorkspaceID:      wsUUID,
			RecipientID:      usrUUID,
			HiddenProjectIds: tc.hidden,
		})
		if err != nil {
			t.Fatal(err)
		}
		legacyRows, err := tx.Query(ctx, legacyListSnoozedInboxSQL, wsUUID, usrUUID, tc.hidden)
		if err != nil {
			t.Fatal(err)
		}
		var want []ListSnoozedInboxRow
		for legacyRows.Next() {
			var r ListSnoozedInboxRow
			if err := legacyRows.Scan(&r.IssueID, &r.ItemID, &r.SnoozedUntil, &r.SnoozedAt, &r.Updates, &r.IssueNumber, &r.IssueTitle, &r.IssueStatus); err != nil {
				legacyRows.Close()
				t.Fatal(err)
			}
			want = append(want, r)
		}
		legacyRows.Close()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ListSnoozedInbox(%s) parity mismatch:\ngot:  %+v\nwant: %+v", tc.name, got, want)
		}
		if len(got) != tc.wantCount {
			t.Fatalf("ListSnoozedInbox(%s) len = %d, want %d", tc.name, len(got), tc.wantCount)
		}

		for _, mode := range []string{"auto", "force_generic_plan"} {
			stats, raw, err := runInboxExplainPreparedWithMode(ctx, tx, mode, "che12224_snz_"+tc.name+"_"+mode, spy.sql, wsUUID, usrUUID, tc.hidden)
			if err != nil {
				t.Fatalf("ListSnoozedInbox(%s/%s): %v", tc.name, mode, err)
			}
			t.Logf("ListSnoozedInbox (%s/%s): inboxRows=%.0f buffers=%d execMs=%.2f indexes=%v",
				tc.name, mode, stats.relationRows["inbox_item"], stats.buffers, stats.executionMs, stats.indexes)
			if containsString(stats.seqScans, "inbox_item") {
				t.Fatalf("%s/%s: unexpected Seq Scan on inbox_item:\n%s", tc.name, mode, raw)
			}
			if !containsString(stats.indexes, "idx_inbox_item_active_snoozed") {
				t.Fatalf("%s/%s: expected idx_inbox_item_active_snoozed in %v\n%s", tc.name, mode, stats.indexes, raw)
			}
			if !containsString(stats.indexes, "idx_inbox_active_by_issue") {
				t.Fatalf("%s/%s: expected idx_inbox_active_by_issue in %v\n%s", tc.name, mode, stats.indexes, raw)
			}
			if stats.relationRows["inbox_item"] > 20 {
				t.Fatalf("%s/%s: inbox_item examined %.0f rows (want <= 20)\n%s", tc.name, mode, stats.relationRows["inbox_item"], raw)
			}
			if stats.buffers > 60 {
				t.Fatalf("%s/%s: touched %d buffers (want <= 60)\n%s", tc.name, mode, stats.buffers, raw)
			}
			if stats.totalCost >= jitLimit {
				t.Fatalf("%s/%s: totalCost %.1f >= jit_above_cost %.1f", tc.name, mode, stats.totalCost, jitLimit)
			}
			if stats.executionMs >= 50 {
				t.Fatalf("%s/%s: execution %.2f ms >= 50 ms", tc.name, mode, stats.executionMs)
			}
		}
	}

	// Negative control: dropping idx_inbox_item_active_snoozed forces scanning all 1,000+ active rows.
	if _, err := tx.Exec(ctx, `DROP INDEX idx_inbox_item_active_snoozed`); err != nil {
		t.Fatal(err)
	}
	ctrlStats, _, err := runInboxExplainPreparedWithMode(ctx, tx, "force_generic_plan", "che12224_snz_ctrl", spy.sql, wsUUID, usrUUID, []pgtype.UUID(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ListSnoozedInbox negative control (no active_snoozed idx): inboxRows=%.0f buffers=%d execMs=%.2f",
		ctrlStats.relationRows["inbox_item"], ctrlStats.buffers, ctrlStats.executionMs)
	if ctrlStats.relationRows["inbox_item"] < 900 {
		t.Fatalf("ListSnoozedInbox negative control examined %.0f rows, expected >= 900", ctrlStats.relationRows["inbox_item"])
	}
}
