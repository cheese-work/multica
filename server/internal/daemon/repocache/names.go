package repocache

import "strings"

// RepoDirName is the directory a checkout of rawURL gets inside a task workdir.
func RepoDirName(rawURL string) string { return repoNameFromURL(rawURL) }

// TaskBranchName is the branch a task's checkout carries: agent/{name}/{issue-}{task-key}.
func TaskBranchName(agentName, issueIdentifier, taskID string) string {
	return newTaskBranchName(agentName, issueIdentifier, taskID)
}

// IsSameIssueTaskBranch reports whether branch is a task branch of the same
// agent and issue as TaskBranchName(agentName, issueIdentifier, ...): an
// earlier run's branch, whose checkout a follow-up run may reuse. A task with
// no issue has no sibling branches.
func IsSameIssueTaskBranch(branch, agentName, issueIdentifier string) bool {
	if strings.TrimSpace(issueIdentifier) == "" {
		return false
	}
	own := newTaskBranchName(agentName, issueIdentifier, "x")
	prefix := strings.TrimSuffix(own, "x")
	key, ok := strings.CutPrefix(branch, prefix)
	return ok && key != "" && !strings.Contains(key, "/")
}
