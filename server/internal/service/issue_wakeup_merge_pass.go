package service

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/reviewindependence"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// verdictLineRE is the contract of a signed verdict: the first line of the
// comment reads: **Verdict: WORD** ... head, then the head SHA in backticks.
// Only that line is read,
// so a quoted verdict further down never counts.
var verdictLineRE = regexp.MustCompile("^\\*\\*Verdict:\\s*([A-Za-z][A-Za-z ]*?)\\*\\*.*?\\bhead\\s+`([^`\\s]+)`")
var multilineVerdictRE = regexp.MustCompile(`^Verdict:\s*([A-Za-z][A-Za-z ]*?)(?:\s+\([^\n]*\))?\s*$`)
var verdictFieldRE = regexp.MustCompile(`^(Reviewer|Signed|Head SHA|Reviewed head):\s*(.*?)\s*$`)

// parseVerdict returns the verdict word and head of a first-hand verdict
// comment. A line carrying ", signed by" is a relay of someone else's verdict;
// the relaying agent did not sign it, so it is not one.
func parseVerdict(content string) (word, head string, ok bool) {
	word, head, _, ok = ParseVerdictAttestation(content)
	return word, head, ok
}

// ParseVerdictAttestation also returns a Reviewer when the explicit multiline
// format is used. Its Signed line is an attestation field; signer identity is
// still established by the authenticated comment and source task below.
func ParseVerdictAttestation(content string) (word, head, reviewer string, ok bool) {
	first, _, _ := strings.Cut(strings.TrimSpace(content), "\n")
	if strings.Contains(strings.ToLower(first), "signed by") {
		return "", "", "", false
	}
	m := verdictLineRE.FindStringSubmatch(first)
	if m != nil {
		return strings.ToUpper(strings.TrimSpace(m[1])), m[2], "", true
	}
	line := multilineVerdictRE.FindStringSubmatch(first)
	if line == nil {
		return "", "", "", false
	}
	word = strings.ToUpper(strings.TrimSpace(line[1]))
	fields := map[string]string{}
	fenced := false
	for _, row := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(row)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced || strings.HasPrefix(trimmed, ">") {
			continue
		}
		field := verdictFieldRE.FindStringSubmatch(trimmed)
		if field != nil {
			if _, exists := fields[field[1]]; exists {
				if word != "PASS" {
					continue
				}
				return word, fields["Head SHA"], "", false
			}
			fields[field[1]] = strings.TrimSpace(field[2])
		}
	}
	sha := fields["Head SHA"]
	if sha != "" && fields["Reviewed head"] != "" {
		return "", "", "", false
	}
	if sha == "" {
		sha = fields["Reviewed head"]
	}
	reviewer = strings.TrimSuffix(strings.SplitN(fields["Reviewer"], " (", 2)[0], ".")
	if word != "PASS" {
		return word, sha, reviewer, false
	}
	if fields["Reviewer"] == "" || fields["Signed"] == "" || sha == "" {
		return word, sha, reviewer, false
	}
	if strings.TrimSpace(reviewer) == "" {
		return word, sha, reviewer, false
	}
	return word, sha, reviewer, true
}

// LabOf names the lab behind an agent from its model, else its runtime
// provider. An agent it cannot place has no lab (""), and then it is neither a
// signer nor an author the evaluator accepts. It is the fallback of ReviewValues
// while the review_independence setting is absent. ponytail: closed set, add a lab here when a new provider
// joins.
func LabOf(model, provider string) string {
	if resolved, ok := ResolveModelProvider(model); ok && resolved != "cursor" {
		return resolved
	}
	if price, ok := obsmetrics.PriceForModelAlias(model); ok && price.Provider != "cursor" {
		return price.Provider
	}
	switch strings.ToLower(provider) {
	case "claude":
		return "anthropic"
	case "codex":
		return "openai"
	case "gemini", "agy":
		return "google"
	}
	return ""
}

// agentLab is the value of an agent through the shared resolver (the lab, while
// the review_independence setting is absent).
func agentLab(ctx context.Context, tx pgx.Tx, rv ReviewValues, workspaceID, agentID pgtype.UUID) (string, error) {
	var model, provider string
	err := tx.QueryRow(ctx, `SELECT COALESCE(a.model,''), COALESCE(r.provider,'') FROM agent a LEFT JOIN agent_runtime r ON r.id=a.runtime_id
		WHERE a.id=$1 AND a.workspace_id=$2 AND a.archived_at IS NULL`, agentID, workspaceID).Scan(&model, &provider)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return rv.AgentValue(provider, model), nil
}

// storedCrossLabPass derives the two PASS facts from Multica: the newest
// trusted PASS from an agent of another review value than the PR's author set,
// on the exact head, in a comment on the wakeup's issue. VerifiedSigners
// decides which PASS is trusted (an agent run wrote it, nobody edited it, a
// newer verdict has not withdrawn it), so the dispatch and the signer read
// share one filter. An unknown author or no qualifying signer gives no PASS. It
// reads one transaction and calls no network.
func storedCrossLabPass(ctx context.Context, tx pgx.Tx, c MergeCandidate, authorID pgtype.UUID) (*bool, *time.Time, error) {
	if !authorID.Valid {
		return nil, nil, nil
	}
	rv, err := ReviewValuesForWorkspace(ctx, tx, c.WorkspaceID)
	if err != nil {
		return nil, nil, err
	}
	authorLab, err := agentLab(ctx, tx, rv, c.WorkspaceID, authorID)
	if err != nil || authorLab == "" {
		return nil, nil, err
	}
	authors, err := gateAuthorSet(ctx, tx, rv, c, authorID, authorLab)
	if err != nil {
		return nil, nil, err
	}
	read, err := verifiedSigners(ctx, tx, c.WorkspaceID, c.IssueID, c.HeadSHA, authorID)
	if err != nil {
		return nil, nil, err
	}
	var newest *time.Time
	for _, signer := range read.Signers {
		if authors.AgentIDs[signer.AgentID] {
			continue
		}
		id, err := util.ParseUUID(signer.AgentID)
		if err != nil {
			return nil, nil, err
		}
		lab, err := agentLab(ctx, tx, rv, c.WorkspaceID, id)
		if err != nil {
			return nil, nil, err
		}
		if lab == "" || slices.Contains(authors.Values, lab) || slices.Contains(authors.Values, LabUnknown) {
			continue
		}
		if newest == nil || signer.VerdictAt.After(*newest) {
			at := signer.VerdictAt
			newest = &at
		}
	}
	pass := newest != nil
	return &pass, newest, nil
}

// gateAuthorSet is the author set the merge gate judges a signer against. With
// the review_independence setting absent it is the PR's author alone, as before.
// With it present it is the same set routing uses (IssueAuthorSet): the values on
// the stored commits of every PR linked to the issue, else the values of every run at a work step, and in
// both cases the PR's author agent and its value (CHE-9319). Commits come from
// the stored PR snapshots, never from the network.
func gateAuthorSet(ctx context.Context, tx pgx.Tx, rv ReviewValues, c MergeCandidate, authorID pgtype.UUID, authorLab string) (AuthorSet, error) {
	set := AuthorSet{Values: []string{authorLab}, Evidence: map[string][]string{}, AgentIDs: map[string]bool{util.UUIDToString(authorID): true}}
	if !rv.Configured() {
		return set, nil
	}
	commits, err := linkedPRStoredCommits(ctx, tx, c)
	if err != nil {
		return AuthorSet{}, err
	}
	got, err := rv.IssueAuthorSet(ctx, db.New(tx), c.IssueID, commits)
	if err != nil {
		return AuthorSet{}, err
	}
	for _, v := range got.Values {
		if !slices.Contains(set.Values, v) {
			set.Values = append(set.Values, v)
		}
	}
	for id := range got.AgentIDs {
		set.AgentIDs[id] = true
	}
	return set, nil
}

// contributorAuthorSet resolves the full contributor author set for a PR
// candidate (CHE-11863): the bound/branch PR author plus either stored
// commit_identities (when review_independence is configured and head-matched
// commits exist) or work-step runs (IssueAuthors, using ReviewValues.AgentValue
// which falls back to LabOf when review_independence is absent).
func contributorAuthorSet(ctx context.Context, tx pgx.Tx, c MergeCandidate, authorID pgtype.UUID) (AuthorSet, string, error) {
	set := AuthorSet{Values: []string{}, Evidence: map[string][]string{}, AgentIDs: map[string]bool{}}
	add := func(value, ev string) {
		if value == "" {
			value = LabUnknown
		}
		if !slices.Contains(set.Values, value) {
			set.Values = append(set.Values, value)
		}
		if ev != "" && !slices.Contains(set.Evidence[value], ev) {
			set.Evidence[value] = append(set.Evidence[value], ev)
		}
	}
	rv, err := ReviewValuesForWorkspace(ctx, tx, c.WorkspaceID)
	if err != nil {
		return AuthorSet{}, "", err
	}
	if authorID.Valid {
		authorLab, err := agentLab(ctx, tx, rv, c.WorkspaceID, authorID)
		if err != nil {
			return AuthorSet{}, "", err
		}
		authorIDStr := util.UUIDToString(authorID)
		set.AgentIDs[authorIDStr] = true
		add(authorLab, "pr_author "+shortID(authorIDStr))
	}
	if rv.Configured() {
		commits, err := linkedPRStoredCommits(ctx, tx, c)
		if err != nil {
			return AuthorSet{}, "", err
		}
		if values, ok := rv.CommitAuthorValues(commits); ok {
			for value, evList := range values {
				for _, ev := range evList {
					add(value, ev)
				}
			}
			sortAuthorSet(&set)
			return set, "commit_identities", nil
		}
	}
	got, err := rv.IssueAuthorSet(ctx, db.New(tx), c.IssueID, nil)
	if err != nil {
		return AuthorSet{}, "", err
	}
	for _, v := range got.Values {
		for _, ev := range got.Evidence[v] {
			add(v, ev)
		}
	}
	for id := range got.AgentIDs {
		set.AgentIDs[id] = true
	}
	sortAuthorSet(&set)
	source := "none"
	switch {
	case len(got.AgentIDs) > 0 || len(got.Evidence) > 0:
		source = "work_step_runs"
	case authorID.Valid:
		source = "pr_author"
	}
	return set, source, nil
}

func sortAuthorSet(set *AuthorSet) {
	slices.Sort(set.Values)
	for value := range set.Evidence {
		slices.Sort(set.Evidence[value])
	}
}

// linkedPRStoredCommits is the stored commits of every PR linked to the issue,
// each read at its current head (the candidate's at the candidate head). It is nil
// when any linked PR has none stored for its head (missing, stale or unreadable),
// so the author set keeps the run-based rule, as routing does when it cannot read
// a commit list.
func linkedPRStoredCommits(ctx context.Context, tx pgx.Tx, c MergeCandidate) ([]reviewindependence.PRCommit, error) {
	rows, err := tx.Query(ctx, `SELECT p.repo_owner, p.repo_name, p.pr_number, p.head_sha, COALESCE(p.commit_identities, 'null'::jsonb)
		FROM github_pull_request p JOIN issue_pull_request ipr ON ipr.pull_request_id = p.id
		WHERE ipr.issue_id=$1 AND p.workspace_id=$2 ORDER BY p.id`, c.IssueID, c.WorkspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []reviewindependence.PRCommit
	seenCandidate := false
	for rows.Next() {
		var owner, repo, head string
		var number int32
		var raw []byte
		if err := rows.Scan(&owner, &repo, &number, &head, &raw); err != nil {
			return nil, err
		}
		if owner == c.Owner && repo == c.Repo && int64(number) == int64(c.Number) {
			head, seenCandidate = c.HeadSHA, true
		}
		commits, ok := reviewindependence.CommitsAt(raw, head)
		if !ok {
			return nil, nil
		}
		all = append(all, commits...)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !seenCandidate {
		return nil, nil
	}
	return all, nil
}

// ParseVerdict extracts the signed verdict word and head SHA from a comment.
func ParseVerdict(content string) (word, head string, ok bool) {
	return parseVerdict(content)
}

// CrossLabPassVerdict returns the newest verified, unedited, independent cross-lab
// PASS verdict comment ID and timestamp on c.HeadSHA for c.IssueID, reusing the
// merge gate's author-set and VerifiedSigners rules.
func CrossLabPassVerdict(ctx context.Context, tx pgx.Tx, q *db.Queries, c MergeCandidate) (commentID string, verdictAt time.Time, ok bool, err error) {
	if c.HeadSHA == "" {
		return "", time.Time{}, false, nil
	}
	pull, err := q.GetGitHubPullRequest(ctx, db.GetGitHubPullRequestParams{
		WorkspaceID: c.WorkspaceID, RepoOwner: c.Owner, RepoName: c.Repo, PrNumber: c.Number,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", time.Time{}, false, nil
		}
		return "", time.Time{}, false, err
	}
	var authorID pgtype.UUID
	author, aerr := GitHubPullRequestAuthor(ctx, q, pull)
	switch {
	case aerr == nil:
		authorID = author.ID
	case !errors.Is(aerr, pgx.ErrNoRows):
		return "", time.Time{}, false, aerr
	}
	rv, err := ReviewValuesForWorkspace(ctx, tx, c.WorkspaceID)
	if err != nil {
		return "", time.Time{}, false, err
	}
	var authors AuthorSet
	if authorID.Valid {
		authorLab, err := agentLab(ctx, tx, rv, c.WorkspaceID, authorID)
		if err != nil || authorLab == "" || authorLab == LabUnknown {
			return "", time.Time{}, false, err
		}
		authors, err = gateAuthorSet(ctx, tx, rv, c, authorID, authorLab)
		if err != nil {
			return "", time.Time{}, false, err
		}
	} else {
		var commits []reviewindependence.PRCommit
		if rv.Configured() {
			commits, err = linkedPRStoredCommits(ctx, tx, c)
			if err != nil {
				return "", time.Time{}, false, err
			}
		}
		authors, err = rv.IssueAuthorSet(ctx, db.New(tx), c.IssueID, commits)
		if err != nil || len(authors.Values) == 0 {
			return "", time.Time{}, false, err
		}
	}
	if slices.Contains(authors.Values, LabUnknown) {
		return "", time.Time{}, false, nil
	}
	read, err := verifiedSigners(ctx, tx, c.WorkspaceID, c.IssueID, c.HeadSHA, authorID)
	if err != nil {
		return "", time.Time{}, false, err
	}
	var chosen *VerifiedSigner
	for i := range read.Signers {
		signer := &read.Signers[i]
		if authors.AgentIDs[signer.AgentID] {
			continue
		}
		id, err := util.ParseUUID(signer.AgentID)
		if err != nil {
			return "", time.Time{}, false, err
		}
		lab, err := agentLab(ctx, tx, rv, c.WorkspaceID, id)
		if err != nil {
			return "", time.Time{}, false, err
		}
		if lab == "" || lab == LabUnknown || slices.Contains(authors.Values, lab) {
			continue
		}
		if chosen == nil || signer.VerdictAt.After(chosen.VerdictAt) {
			chosen = signer
		}
	}
	if chosen == nil {
		return "", time.Time{}, false, nil
	}
	return chosen.CommentID, chosen.VerdictAt, true, nil
}
