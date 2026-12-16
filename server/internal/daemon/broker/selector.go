package broker

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// LaunchAuthority is the immutable, task-derived read authority fixed when the
// broker listener starts at task launch. It is independent of the later
// mutation Pin and of pin.Elevation.
type LaunchAuthority struct {
	TaskID       string
	Elevated     bool
	IntakeRun    bool
	PinnedRepo   string           // normalized lower-case "owner/repo" when valid
	IntakeValid  bool             // true iff IntakeRun has valid PinnedBranch and GitHub PinnedRepo
	DefaultRepo  string           // optional normalized lower-case "owner/repo" fallback for non-intake tasks
	AllowedRepos map[string]int64 // normalized lower-case "owner/repo" -> positive repo ID
	// AgentSegment is the agent part of this run's task branches
	// (agent/<segment>/...); a merge uses it to refuse the agent's own PRs.
	AgentSegment string
}

// Clone returns a deep copy of LaunchAuthority so caller map mutations cannot
// alter broker authority after construction.
func (a LaunchAuthority) Clone() LaunchAuthority {
	out := a
	if len(a.AllowedRepos) > 0 {
		out.AllowedRepos = make(map[string]int64, len(a.AllowedRepos))
		for k, v := range a.AllowedRepos {
			if v > 0 {
				out.AllowedRepos[strings.ToLower(k)] = v
			}
		}
	} else {
		out.AllowedRepos = nil
	}
	return out
}

func (a LaunchAuthority) repoIDForSlug(slug string) (int64, bool) {
	id, ok := a.AllowedRepos[strings.ToLower(slug)]
	return id, ok && id > 0
}

func (a LaunchAuthority) slugForRepoID(repoID int64) (string, bool) {
	if repoID <= 0 {
		return "", false
	}
	for slug, id := range a.AllowedRepos {
		if id == repoID {
			return slug, true
		}
	}
	return "", false
}

// ReadTokenRequest carries literal gh-target evidence and optional direct repo
// selectors to /readtoken, /readtoken/current, and /readtoken/refresh.
type ReadTokenRequest struct {
	GHArgs    []string `json:"gh_args,omitempty"`
	HasGHArgs bool     `json:"has_gh_args,omitempty"`
	GHRepo    string   `json:"gh_repo,omitempty"`
	CWDRepo   string   `json:"cwd_repo,omitempty"`
	CWDError  string   `json:"cwd_error,omitempty"`
	Repo      string   `json:"repo,omitempty"`
	RepoID    int64    `json:"repo_id,omitempty"`
}

var reservedGitHubURLPrefixes = map[string]bool{
	"orgs":          true,
	"users":         true,
	"enterprises":   true,
	"settings":      true,
	"apps":          true,
	"notifications": true,
	"explore":       true,
	"topics":        true,
	"search":        true,
	"login":         true,
	"marketplace":   true,
}

var ghValuedFlags = map[string]bool{
	"repo": true, "head": true, "header": true, "hostname": true,
	"base": true, "body": true, "body-file": true, "title": true,
	"template": true, "jq": true, "limit": true, "search": true,
	"state": true, "label": true, "assignee": true, "author": true,
	"reviewer": true, "milestone": true, "project": true, "json": true,
	"output": true, "app": true, "branch": true, "commit": true,
	"event": true, "status": true, "workflow": true, "comments": true,
	"ref": true, "visibility": true, "language": true, "topic": true,
	"owner": true, "match": true, "sort": true, "order": true,
	"add-reviewer": true, "remove-reviewer": true,
	"add-assignee": true, "remove-assignee": true,
	"add-label": true, "remove-label": true,
	"add-project": true, "remove-project": true,
	"R": true, "H": true, "B": true, "b": true, "F": true,
	"t": true, "q": true, "L": true, "S": true, "s": true,
	"l": true, "a": true, "A": true, "r": true, "m": true, "p": true,
}

var ghShortToLong = map[byte]string{
	'R': "repo",
	'H': "head",
	'B': "base",
	'b': "body",
	'F': "body-file",
	't': "title",
	'q': "jq",
	'L': "limit",
	'S': "search",
	's': "state",
	'l': "label",
	'a': "assignee",
	'A': "author",
	'r': "reviewer",
	'm': "milestone",
	'p': "project",
}

var apiValuedFlags = map[string]bool{
	"repo": true, "method": true, "header": true, "field": true,
	"raw-field": true, "input": true, "jq": true, "template": true,
	"hostname": true, "cache": true, "preview": true,
	"R": true, "X": true, "H": true, "F": true, "f": true,
	"q": true, "t": true, "p": true,
}

var apiShortToLong = map[byte]string{
	'R': "repo",
	'X': "method",
	'H': "header",
	'F': "field",
	'f': "raw-field",
	'q': "jq",
	't': "template",
	'p': "preview",
}

func validSlugParts(owner, repo string) (string, bool) {
	if owner == "" || repo == "" || owner == "." || owner == ".." || repo == "." || repo == ".." {
		return "", false
	}
	slug := owner + "/" + repo
	if !slugRE.MatchString(slug) {
		return "", false
	}
	return strings.ToLower(slug), true
}

// ParseRepoTarget normalizes a GitHub repository selector or URL into
// lower-case "owner/repo", rejecting foreign hosts, reserved non-repo pages,
// and malformed values.
func ParseRepoTarget(raw string) (string, error) {
	return parseRepoTarget(raw, false)
}

func parseRepoTarget(raw string, allowPathSuffix bool) (string, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n") {
		return "", errors.New("repository target is empty or contains whitespace")
	}
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "git@") {
		rest := raw[len("git@"):]
		host, path, ok := strings.Cut(rest, ":")
		if !ok || !strings.EqualFold(host, "github.com") {
			return "", fmt.Errorf("foreign repository host in %q", raw)
		}
		path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
		parts := strings.Split(path, "/")
		if len(parts) != 2 {
			return "", fmt.Errorf("invalid GitHub repository target %q", raw)
		}
		slug, ok := validSlugParts(parts[0], parts[1])
		if !ok {
			return "", fmt.Errorf("invalid GitHub repository target %q", raw)
		}
		return slug, nil
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return "", fmt.Errorf("invalid repository URL %q", raw)
		}
		if u.Scheme != "https" && u.Scheme != "ssh" {
			return "", fmt.Errorf("unsupported repository URL scheme in %q", raw)
		}
		if !strings.EqualFold(u.Hostname(), "github.com") {
			return "", fmt.Errorf("foreign repository host %q", u.Hostname())
		}
		if !allowPathSuffix && (u.RawQuery != "" || u.Fragment != "") {
			return "", fmt.Errorf("repository selector %q must not carry query or fragment", raw)
		}
		trimmed := strings.Trim(u.Path, "/")
		parts := strings.Split(trimmed, "/")
		if len(parts) < 2 || (!allowPathSuffix && len(parts) != 2) {
			return "", fmt.Errorf("URL %q does not identify a GitHub repository", raw)
		}
		if reservedGitHubURLPrefixes[strings.ToLower(parts[0])] {
			return "", fmt.Errorf("URL %q does not identify a GitHub repository", raw)
		}
		repo := parts[1]
		if len(parts) == 2 || allowPathSuffix {
			repo = strings.TrimSuffix(repo, ".git")
		}
		slug, ok := validSlugParts(parts[0], repo)
		if !ok {
			return "", fmt.Errorf("invalid GitHub repository target %q", raw)
		}
		return slug, nil
	}
	// Bare host/owner/repo or owner/repo.
	cleaned := strings.TrimSuffix(strings.Trim(raw, "/"), ".git")
	parts := strings.Split(cleaned, "/")
	switch len(parts) {
	case 2:
		if strings.Contains(parts[0], ":") {
			return "", fmt.Errorf("unsupported repository target %q", raw)
		}
		slug, ok := validSlugParts(parts[0], parts[1])
		if !ok {
			return "", fmt.Errorf("invalid GitHub repository target %q", raw)
		}
		return slug, nil
	case 3:
		if !strings.EqualFold(parts[0], "github.com") {
			return "", fmt.Errorf("foreign repository host %q", parts[0])
		}
		slug, ok := validSlugParts(parts[1], parts[2])
		if !ok {
			return "", fmt.Errorf("invalid GitHub repository target %q", raw)
		}
		return slug, nil
	default:
		return "", fmt.Errorf("invalid GitHub repository target %q", raw)
	}
}

func parseAPIEndpointTarget(arg string) (slug string, hasTarget bool, err error) {
	if strings.Contains(arg, "://") {
		u, uerr := url.Parse(arg)
		if uerr != nil || u.Host == "" {
			return "", true, fmt.Errorf("invalid API URL %q", arg)
		}
		if u.Scheme != "https" {
			return "", true, fmt.Errorf("unsupported API URL scheme in %q", arg)
		}
		if !strings.EqualFold(u.Hostname(), "api.github.com") {
			return "", true, fmt.Errorf("foreign API host %q", u.Hostname())
		}
		arg = u.Path
	}
	pathOnly, _, _ := strings.Cut(arg, "?")
	pathOnly, _, _ = strings.Cut(pathOnly, "#")
	trimmed := strings.TrimPrefix(pathOnly, "/")
	if !strings.HasPrefix(strings.ToLower(trimmed), "repos/") {
		return "", false, nil
	}
	rest := trimmed[len("repos/"):]
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		return "", true, fmt.Errorf("malformed API repos path %q", arg)
	}
	s, ok := validSlugParts(parts[0], parts[1])
	if !ok {
		return "", true, fmt.Errorf("invalid repository in API path %q", arg)
	}
	return s, true, nil
}

// ParseGHTarget literally scans gh CLI arguments and optional GH_REPO for the
// target GitHub repository without invoking any shell. Returns "" when no
// explicit repository target is present.
func ParseGHTarget(args []string, ghRepo string) (string, error) {
	// Determine top-level subcommand (first non-flag token before "--").
	subcmd := ""
	for _, a := range args {
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			subcmd = a
			break
		}
	}
	valued := ghValuedFlags
	shorts := ghShortToLong
	if subcmd == "api" {
		valued = apiValuedFlags
		shorts = apiShortToLong
	}

	var explicit []string
	var pos []string
	addTarget := func(slug string) {
		explicit = append(explicit, slug)
	}

	endFlags := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !endFlags && a == "--" {
			endFlags = true
			continue
		}
		if !endFlags && strings.HasPrefix(a, "--") {
			name, val, hasEq := strings.Cut(a[2:], "=")
			if !hasEq && valued[name] {
				if i+1 >= len(args) {
					return "", fmt.Errorf("flag --%s requires a value", name)
				}
				val = args[i+1]
				hasEq = true
				i++
			}
			switch name {
			case "repo":
				if !hasEq || val == "" {
					return "", errors.New("flag --repo requires a non-empty value")
				}
				slug, err := parseRepoTarget(val, false)
				if err != nil {
					return "", err
				}
				addTarget(slug)
			case "hostname":
				if hasEq && val != "" && !strings.EqualFold(val, "github.com") {
					return "", fmt.Errorf("foreign GitHub host %q", val)
				}
			}
			continue
		}
		if !endFlags && len(a) > 1 && a[0] == '-' {
			// Scan short flags, handling clustered boolean shorts ending in a valued flag (e.g. -wR o/b).
			for j := 1; j < len(a); j++ {
				ch := a[j]
				long, known := shorts[ch]
				if !known || !valued[long] {
					continue
				}
				var val string
				hasVal := false
				if j+1 < len(a) {
					if a[j+1] == '=' {
						val = a[j+2:]
						hasVal = true
					} else {
						val = a[j+1:]
						hasVal = true
					}
				} else if i+1 < len(args) {
					val = args[i+1]
					hasVal = true
					i++
				}
				if ch == 'R' {
					if !hasVal || val == "" {
						return "", errors.New("flag -R requires a non-empty value")
					}
					slug, err := parseRepoTarget(val, false)
					if err != nil {
						return "", err
					}
					addTarget(slug)
				} else if !hasVal {
					return "", fmt.Errorf("flag -%c requires a value", ch)
				}
				break
			}
			continue
		}
		pos = append(pos, a)
	}

	// Inspect positional arguments literally.
	for idx, p := range pos {
		if subcmd == "api" && idx > 0 {
			slug, hasTarget, err := parseAPIEndpointTarget(p)
			if err != nil {
				return "", err
			}
			if hasTarget {
				addTarget(slug)
				continue
			}
		}
		if strings.Contains(p, "://") || strings.HasPrefix(strings.ToLower(p), "git@") {
			slug, err := parseRepoTarget(p, true)
			if err != nil {
				return "", err
			}
			addTarget(slug)
			continue
		}
		if subcmd == "repo" && idx == 2 && strings.Contains(p, "/") {
			slug, err := parseRepoTarget(p, false)
			if err != nil {
				return "", err
			}
			addTarget(slug)
		}
	}

	if ghRepo != "" {
		slug, err := parseRepoTarget(ghRepo, false)
		if err != nil {
			return "", err
		}
		addTarget(slug)
	}

	if len(explicit) == 0 {
		return "", nil
	}
	first := explicit[0]
	for _, other := range explicit[1:] {
		if other != first {
			return "", fmt.Errorf("conflicting repository targets: %q vs %q", first, other)
		}
	}
	return first, nil
}

func resolveReadTarget(req ReadTokenRequest, launch LaunchAuthority, pinned bool, pinnedSlug string, pinnedID int64) (slug string, repoID int64, status int, err error) {
	if launch.Elevated {
		return "", 0, http.StatusForbidden, errors.New("an elevated run reads through the read proxy")
	}
	if launch.IntakeRun && !launch.IntakeValid {
		return "", 0, http.StatusForbidden, errors.New("intake run has no valid repository pin")
	}

	var explicitSlug string
	var explicitID int64

	if req.HasGHArgs || len(req.GHArgs) > 0 || req.GHRepo != "" {
		s, err := ParseGHTarget(req.GHArgs, req.GHRepo)
		if err != nil {
			if strings.Contains(err.Error(), "foreign") {
				return "", 0, http.StatusForbidden, err
			}
			return "", 0, http.StatusBadRequest, err
		}
		explicitSlug = s
	}

	if req.Repo != "" {
		if id, perr := strconv.ParseInt(req.Repo, 10, 64); perr == nil && id > 0 {
			if explicitID != 0 && explicitID != id {
				return "", 0, http.StatusBadRequest, errors.New("conflicting repository IDs")
			}
			explicitID = id
		} else {
			s, perr := parseRepoTarget(req.Repo, false)
			if perr != nil {
				if strings.Contains(perr.Error(), "foreign") {
					return "", 0, http.StatusForbidden, perr
				}
				return "", 0, http.StatusBadRequest, perr
			}
			if explicitSlug != "" && explicitSlug != s {
				return "", 0, http.StatusBadRequest, fmt.Errorf("conflicting repository targets: %q vs %q", explicitSlug, s)
			}
			explicitSlug = s
		}
	}

	if req.RepoID > 0 {
		if explicitID != 0 && explicitID != req.RepoID {
			return "", 0, http.StatusBadRequest, errors.New("conflicting repository IDs")
		}
		explicitID = req.RepoID
	} else if req.RepoID < 0 {
		return "", 0, http.StatusBadRequest, errors.New("invalid repository ID")
	}

	if explicitID > 0 {
		s, ok := launch.slugForRepoID(explicitID)
		if !ok {
			return "", 0, http.StatusForbidden, fmt.Errorf("repository ID %d is not authorized for this run", explicitID)
		}
		if explicitSlug != "" && explicitSlug != s {
			return "", 0, http.StatusBadRequest, fmt.Errorf("conflicting repository targets: %q vs %d", explicitSlug, explicitID)
		}
		return s, explicitID, 0, nil
	}

	if explicitSlug != "" {
		id, ok := launch.repoIDForSlug(explicitSlug)
		if !ok {
			return "", 0, http.StatusForbidden, fmt.Errorf("repository %q is not authorized for this run", explicitSlug)
		}
		return explicitSlug, id, 0, nil
	}

	// No explicit target: try cwd remote, then intake pin / post-pin / unambiguous fallback.
	if req.CWDError != "" {
		return "", 0, http.StatusBadRequest, errors.New(req.CWDError)
	}
	if req.CWDRepo != "" {
		s, err := parseRepoTarget(req.CWDRepo, false)
		if err != nil {
			return "", 0, http.StatusForbidden, err
		}
		id, ok := launch.repoIDForSlug(s)
		if !ok {
			return "", 0, http.StatusForbidden, fmt.Errorf("current directory repository %q is not authorized for this run", s)
		}
		return s, id, 0, nil
	}

	if launch.IntakeRun {
		id, ok := launch.repoIDForSlug(launch.PinnedRepo)
		if !ok {
			return "", 0, http.StatusForbidden, fmt.Errorf("pinned intake repository %q is not configured for this run", launch.PinnedRepo)
		}
		return launch.PinnedRepo, id, 0, nil
	}

	// Ordinary restricted task with no explicit target and no cwd remote:
	if pinned && pinnedID > 0 && pinnedSlug != "" {
		if id, ok := launch.repoIDForSlug(pinnedSlug); ok && id == pinnedID {
			return pinnedSlug, pinnedID, 0, nil
		}
	}
	if launch.DefaultRepo != "" {
		if id, ok := launch.repoIDForSlug(launch.DefaultRepo); ok {
			return launch.DefaultRepo, id, 0, nil
		}
	}
	if len(launch.AllowedRepos) == 1 {
		for s, id := range launch.AllowedRepos {
			return s, id, 0, nil
		}
	}
	return "", 0, http.StatusBadRequest, errors.New("ambiguous target repository: pass --repo/-R or run inside a configured checkout")
}
