package repocache

import "strings"

// RepoDirName is the directory a checkout of rawURL gets inside a task workdir.
func RepoDirName(rawURL string) string { return repoNameFromURL(rawURL) }

// TaskBranchName is the branch a task's checkout carries: agent/{name}/{issue-}{task-key}.
func TaskBranchName(agentName, issueIdentifier, taskID string) string {
	return newTaskBranchName(agentName, issueIdentifier, taskID)
}

// IsSameIssueTaskBranch reports whether branch is a task branch of the same
// issue as TaskBranchName(<any agent>, issueIdentifier, ...): agent/<agent>/
// <issue>-<task key>, written by this run's agent or any earlier run's, whose
// checkout or open PR branch a follow-up run on the issue may continue. The
// task key holds no "-", so a longer name (another issue whose identifier
// extends this one) never matches. A task with no issue has no sibling branches.
func IsSameIssueTaskBranch(branch, issueIdentifier string) bool {
	if strings.TrimSpace(issueIdentifier) == "" {
		return false
	}
	rest, ok := strings.CutPrefix(branch, "agent/")
	if !ok {
		return false
	}
	agent, name, ok := strings.Cut(rest, "/")
	if !ok || agent == "" || strings.Contains(name, "/") {
		return false
	}
	key, ok := strings.CutPrefix(name, sanitizeName(issueIdentifier)+"-")
	return ok && key != "" && !strings.Contains(key, "-")
}

// AgentBranchSegment is the agent part of the branches TaskBranchName gives
// that agent's tasks: agent/<segment>/...
func AgentBranchSegment(agentName string) string { return sanitizeName(agentName) }
