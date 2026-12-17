package incident

import (
	"fmt"
	"strings"
	"time"
)

// Texts carry no agent or member mention: a mention would start a run or ping a person.

func Title(class string) string { return "incident(provider): " + class }

// Body lists the error, counts and affected issues of the incident as it stands.
func Body(in Incident) string {
	var b strings.Builder
	last := in.Runs[0]
	for _, r := range in.Runs {
		if r.At.After(last.At) {
			last = r
		}
	}
	fmt.Fprintf(&b, "Error class: `%s`. Newest error (%s): `%s`\n\n", in.Class, last.At.UTC().Format(time.RFC3339), oneLine(last.Error, 300))
	fmt.Fprintf(&b, "%d failed runs on %d issues and %d agents in the last %d minutes.\n\nAffected issues:\n", len(in.Runs), len(in.Issues), len(in.Agents), int(Window.Minutes()))
	for _, id := range in.Issues {
		fmt.Fprintf(&b, "- [%s](mention://issue/%s)\n", id, id)
	}
	fmt.Fprintf(&b, "\nAffected agent IDs: %s\n", strings.Join(in.Agents, ", "))
	return b.String()
}

// DMText is the one direct message of an incident. issueLink is the incident issue as a mention link.
// moved and waiting are the planned reroute counts: author runs that move to a healthy agent, and
// work that stays where it is (reviews and author work with no healthy agent).
func DMText(in Incident, issueLink string, moved, waiting int) string {
	return fmt.Sprintf("Provider incident `%s`: %d failed runs on %d issues and %d agents in %d minutes. Record: %s. "+
		"Rerouted to healthy agents: %d issues. Waiting in place (reviews are never moved or self-reviewed): %d issues. "+
		"Failed runs are retried once when it closes. No more messages until it closes; it closes itself after %d minutes with no new failure of this class.",
		in.Class, len(in.Runs), len(in.Issues), len(in.Agents), int(Window.Minutes()), issueLink, moved, waiting, int(Window.Minutes()))
}

// RerouteBody is the comment on the incident issue after a reroute pass that changed something.
func RerouteBody(moved []Move, waits []Wait, failed []string) string {
	var b strings.Builder
	if len(moved) > 0 {
		b.WriteString("Rerouted author work to a healthy agent:\n")
		for _, m := range moved {
			fmt.Fprintf(&b, "- [%s](mention://issue/%s): agent %s to agent %s\n", m.IssueID, m.IssueID, m.AgentID, m.To)
		}
	}
	if len(waits) > 0 {
		b.WriteString("\nStays queued:\n")
		for _, w := range waits {
			fmt.Fprintf(&b, "- [%s](mention://issue/%s): %s\n", w.IssueID, w.IssueID, w.Reason)
		}
	}
	if len(failed) > 0 {
		b.WriteString("\nNot moved, the next sweep tries again:\n")
		for _, f := range failed {
			fmt.Fprintf(&b, "- %s\n", oneLine(f, 200))
		}
	}
	return b.String()
}

// WaitNote is the visible note on an issue whose work waits out an incident.
func WaitNote(class, reason string) string {
	return fmt.Sprintf("Provider incident `%s` is open. This issue's run stays queued: %s. It runs again when the incident closes.", class, reason)
}

// RetryOutcome is what the close did with the runs PlanRetry picked: committed results, not the plan.
type RetryOutcome struct {
	Started []FailedWork // a retry run was created
	Yielded []FailedWork // another path owned the work by the time of the write: nothing was created
	Failed  []string     // the retry write failed, with the reason
	Skipped []Skip
	// Done: every run has a final outcome. A paced run is not final: it stays out of the outcome and out of the
	// retried list, and the incident stays open until a later sweep admits it.
	Done bool
}

// Merge adds the outcomes of a later pass: Started, Yielded and Failed accumulate, Skipped is the latest pass's.
func (o RetryOutcome) Merge(next RetryOutcome) RetryOutcome {
	o.Started = append(o.Started, next.Started...)
	o.Yielded = append(o.Yielded, next.Yielded...)
	o.Failed = append(o.Failed, next.Failed...)
	o.Skipped, o.Done = next.Skipped, next.Done
	return o
}

// RetryReport lists what the close of an incident retried and skipped.
func RetryReport(out RetryOutcome) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Retried: %d.", len(out.Started))
	for _, r := range out.Started {
		fmt.Fprintf(&b, "\n- [%s](mention://issue/%s): run %s started again once", r.IssueID, r.IssueID, r.RunID)
	}
	for _, r := range out.Yielded {
		fmt.Fprintf(&b, "\n- [%s](mention://issue/%s): run %s not started, a native retry or run took the work first", r.IssueID, r.IssueID, r.RunID)
	}
	for _, f := range out.Failed {
		fmt.Fprintf(&b, "\n- not started: %s", oneLine(f, 200))
	}
	if len(out.Skipped) > 0 {
		fmt.Fprintf(&b, "\nNot retried: %d.", len(out.Skipped))
		for _, s := range out.Skipped {
			fmt.Fprintf(&b, "\n- [%s](mention://issue/%s): run %s, %s", s.IssueID, s.IssueID, s.RunID, s.Reason)
		}
	}
	return b.String()
}

// CloseBody says why the incident closed and what the close retried. report is RetryReport,
// or "" when the close retried nothing.
func CloseBody(class string, last time.Time, report string) string {
	if report == "" {
		report = "Retried: none."
	}
	return fmt.Sprintf("Closed: no `%s` failure since %s (%d minutes).\n\n%s",
		class, last.UTC().Format(time.RFC3339), int(Window.Minutes()), report)
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(strings.ReplaceAll(s, "`", "'")), " ")
	if len(s) > max {
		s = s[:max]
	}
	return s
}
