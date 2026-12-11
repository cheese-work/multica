package guard

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// CHE-12378: no agent merges or closes a tevo-studio release tracking PR
// (head release/*). The product team releases with `/build release` on the PR;
// github-actions creates the final tag and merges it. The rule is compiled in,
// so no stored policy, flag or earlier decision card can open it.
const (
	releaseOwner  = "tevo-studio"
	releasePrefix = "release/"
)

// mergeCloseSpec reads the flags of `gh pr merge` and `gh pr close`, where -m,
// -s and -r are booleans and -t, -b, -A and -c take a value.
var mergeCloseSpec = flagSpec{
	valued: set("repo", "subject", "body", "body-file", "match-head-commit", "author-email", "comment"),
	short:  map[byte]string{'R': "repo", 't': "subject", 'b': "body", 'F': "body-file", 'A': "author-email", 'c': "comment", 'd': "delete-branch"},
}

var apiPRPathRe = regexp.MustCompile(`^repos/([^/]+)/([^/]+)/(pulls|issues)/(\d+)(/merge)?$`)

func releaseRefusal(what, repo, head string) string {
	return fmt.Sprintf("refused: %s on %s (head %s): agents never merge or close a %s release/* PR (CHE-12378). "+
		"The product team releases with /build release on the PR; leave it open. There is no override",
		what, repo, head, releaseOwner)
}

// releasePR returns the refusal line when the gh call merges or closes a
// tevo-studio release PR. args are the call after alias expansion.
func (e *Engine) releasePR(ctx context.Context, tool string, args []string) (string, bool) {
	if tool != "gh" || len(args) == 0 {
		return "", false
	}
	switch args[0] {
	case "pr":
		return e.releasePRCmd(ctx, args)
	case "api":
		return e.releasePRAPI(ctx, args)
	}
	return "", false
}

func isReleaseOwner(repo string) bool {
	owner, _, _ := strings.Cut(repo, "/")
	return strings.EqualFold(owner, releaseOwner)
}

func (e *Engine) releasePRCmd(ctx context.Context, args []string) (string, bool) {
	flags, pos := mergeCloseSpec.scan(args)
	if len(pos) < 2 || (pos[1] != "merge" && pos[1] != "close") {
		return "", false
	}
	what := "gh pr " + pos[1]
	var sel []string
	explicit := []string{} // repositories the call names itself
	if len(pos) > 2 {
		sel = append(sel, pos[2])
		if m := prRepoRe.FindStringSubmatch(pos[2]); m != nil {
			explicit = append(explicit, m[1])
		}
	}
	for _, f := range flags {
		if f.name == "repo" && f.hasVal {
			sel = append(sel, "--repo", f.value)
			explicit = append(explicit, f.value)
		}
	}
	if len(explicit) > 0 {
		hit := false
		for _, r := range explicit {
			hit = hit || isReleaseOwner(r)
		}
		if !hit {
			return "", false
		}
	}
	return e.releaseLookup(ctx, what, sel, true)
}

// releaseLookup reads the PR the selector names and refuses when it is a
// release PR of the release owner. A failed read refuses when closed is true,
// because the PR cannot be ruled out.
func (e *Engine) releaseLookup(ctx context.Context, what string, sel []string, failClosed bool) (string, bool) {
	var p struct {
		URL         string `json:"url"`
		HeadRefName string `json:"headRefName"`
	}
	args := append(append([]string{"pr", "view"}, sel...), "--json", "url,headRefName")
	if err := e.ghJSON(ctx, &p, args...); err != nil {
		if !failClosed {
			return "", false
		}
		return fmt.Sprintf("refused: %s could not be checked: the guard could not read the PR (%s), so it cannot tell whether it is a "+
			"%s release/* PR (CHE-12378); retry the command", what, firstLine(err.Error(), 120), releaseOwner), true
	}
	m := prRepoRe.FindStringSubmatch(p.URL)
	if m == nil || !isReleaseOwner(m[1]) || !strings.HasPrefix(strings.ToLower(p.HeadRefName), releasePrefix) {
		return "", false
	}
	return releaseRefusal(what, m[1], p.HeadRefName), true
}

func (e *Engine) releasePRAPI(ctx context.Context, args []string) (string, bool) {
	flags, pos := apiSpec.scan(args)
	method := "GET"
	for _, n := range []string{"field", "raw-field", "input"} {
		if _, ok := find(flags, n); ok {
			method = "POST"
		}
	}
	for _, f := range flags {
		if f.name == "method" && f.hasVal {
			method = strings.ToUpper(f.value)
		}
	}
	if method == "GET" || method == "HEAD" || len(pos) < 2 {
		return "", false
	}
	m := apiPRPathRe.FindStringSubmatch(strings.SplitN(strings.TrimPrefix(pos[1], "/"), "?", 2)[0])
	if m == nil {
		return "", false
	}
	owner, name, kind, number, merge := m[1], m[2], m[3], m[4], m[5] != ""
	placeholder := owner == "{owner}" || name == "{repo}"
	if !placeholder && !isReleaseOwner(owner+"/"+name) {
		return "", false
	}
	closes := false
	for _, f := range flags {
		if (f.name == "field" || f.name == "raw-field") && f.hasVal {
			k, v, _ := strings.Cut(f.value, "=")
			closes = closes || (k == "state" && strings.EqualFold(v, "closed"))
		}
		// A request body file cannot be read here, so it counts as a possible close.
		closes = closes || f.name == "input"
	}
	if !merge && !closes {
		return "", false
	}
	what := "gh api " + method + " " + strings.TrimPrefix(pos[1], "/")
	sel := []string{number}
	if !placeholder {
		sel = append(sel, "--repo", owner+"/"+name)
	}
	// issues/<n> can name a plain issue, which gh pr view cannot read; the gh-api
	// plugin still refuses that write.
	return e.releaseLookup(ctx, what, sel, merge || kind == "pulls")
}
