package guard

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
)

var repositoryPart = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// CheckRepository checks a GitHub owner/name or clone URL against the workspace
// boundary. Unknown identities fail closed when a boundary is configured.
func (p *Policy) CheckRepository(raw string) error {
	if p.lockdown {
		return fmt.Errorf("%s", lockdownMessage)
	}
	if len(p.RepositoryAllowlist) == 0 {
		return nil
	}
	repo, err := repositoryIdentity(raw)
	if err != nil {
		return err
	}
	owner, name, _ := strings.Cut(repo, "/")
	for restrictedOwner, allowed := range p.RepositoryAllowlist {
		if !strings.EqualFold(owner, restrictedOwner) {
			continue
		}
		for _, candidate := range allowed {
			if strings.EqualFold(name, candidate) {
				return nil
			}
		}
		return fmt.Errorf("%s is not approved by the workspace repository allowlist", repo)
	}
	return nil
}

func repositoryIdentity(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(value), "git@github.com:") {
		value = value[len("git@github.com:"):]
	} else if strings.Contains(value, "://") {
		u, err := url.Parse(value)
		if err != nil || !strings.EqualFold(u.Hostname(), "github.com") || u.RawQuery != "" || u.Fragment != "" {
			return "", fmt.Errorf("cannot resolve repository identity")
		}
		value = strings.TrimPrefix(u.Path, "/")
	} else if strings.HasPrefix(strings.ToLower(value), "github.com/") {
		value = value[len("github.com/"):]
	}
	value = strings.TrimSuffix(strings.TrimSuffix(value, "/"), ".git")
	parts := strings.Split(value, "/")
	if len(parts) != 2 || !repositoryPart.MatchString(parts[0]) || !repositoryPart.MatchString(parts[1]) {
		return "", fmt.Errorf("cannot resolve repository identity")
	}
	return strings.Join(parts, "/"), nil
}

func (e *Engine) repositoryAccess(ctx context.Context, tool string, args []string) error {
	if len(e.Policy.RepositoryAllowlist) == 0 {
		return nil
	}
	if tool == "git" {
		return e.pushAccess(ctx, args)
	}
	if tool != "gh" {
		return nil
	}
	flags, pos := prSpec.scan(args)
	if len(pos) > 0 && !ghCore[pos[0]] {
		if pos[0] == "stack" {
			return e.stackAccess(ctx, args)
		}
		return fmt.Errorf("cannot resolve GitHub alias or extension; use gh pr directly")
	}
	if len(pos) < 2 || pos[0] != "pr" || (pos[1] != "create" && pos[1] != "comment") {
		return nil
	}
	// A PR URL selects its own repository, even with -R. Check both selectors.
	selected := false
	for _, f := range flags {
		if f.name == "repo" {
			selected = true
			if err := e.Policy.CheckRepository(f.value); err != nil {
				return err
			}
		}
	}
	if len(pos) > 2 && strings.Contains(pos[2], "://") {
		repo, err := prURLRepository(pos[2])
		if err != nil {
			return err
		}
		selected = true
		if err := e.Policy.CheckRepository(repo); err != nil {
			return err
		}
	}
	if selected {
		return nil
	}
	t, ok, why := e.target(ctx, args)
	if !ok {
		return fmt.Errorf("%s", why)
	}
	return e.Policy.CheckRepository(t.Repo)
}

// prURLRepository returns the owner/name a github.com pull request URL selects.
func prURLRepository(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Hostname(), "github.com") {
		return "", fmt.Errorf("cannot resolve PR repository")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 4 || parts[2] != "pull" {
		return "", fmt.Errorf("cannot resolve PR repository")
	}
	return strings.Join(parts[:2], "/"), nil
}

// stackSpec scans `gh stack` arguments. remote is valued so that its value is
// never read as a PR or branch argument.
var stackSpec = flagSpec{
	valued: set("base", "remote"),
	short:  map[byte]string{'h': "help"},
}

// stackAccess applies the allowlist to a call of the github/gh-stack extension.
// The extension can push branches and create PRs, so only `gh stack link` is
// let through. It takes only the PR number out of a PR URL and acts on the
// repository of the clone, so the clone's repository is what must pass the
// allowlist, and every URL must name that same repository. A bare number may be
// a local branch, which gh-stack pushes to a remote before it looks the PR up,
// and so may any other non-URL argument, so only PR URLs are accepted. --remote
// is refused for the same reason. Help is read-only and passes.
func (e *Engine) stackAccess(ctx context.Context, args []string) error {
	flags, pos := stackSpec.scan(args)
	if len(pos) == 0 || pos[0] != "stack" {
		return fmt.Errorf("cannot resolve gh stack call; use gh pr directly")
	}
	// A shell alias named stack would run instead of the extension.
	res, err := e.Runner.Run(ctx, "gh", "alias", "list")
	if err != nil || res.Exit != 0 {
		return fmt.Errorf("cannot resolve GitHub alias; use gh pr directly")
	}
	for _, l := range strings.Split(res.Stdout, "\n") {
		if name, _, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(name) == "stack" {
			return fmt.Errorf("cannot resolve GitHub alias stack; use gh pr directly")
		}
	}
	rest := pos[1:]
	if isOn(flags, "help") || len(rest) == 0 || rest[0] == "help" {
		return nil
	}
	if rest[0] != "link" {
		return fmt.Errorf("gh stack %s is not covered by the allowlist; only gh stack link is", rest[0])
	}
	for _, f := range flags {
		if f.name != "base" && f.name != "open" || (f.name == "base" && !f.hasVal) {
			return fmt.Errorf("gh stack link flag --%s is not supported by the allowlist", f.name)
		}
	}
	if len(rest) < 2 {
		return fmt.Errorf("cannot resolve the repository of gh stack link; pass PR URLs")
	}
	t, ok, why := e.target(ctx, nil)
	if !ok {
		return fmt.Errorf("%s", why)
	}
	for _, a := range rest[1:] {
		if !strings.Contains(a, "://") {
			return fmt.Errorf("gh stack link argument %q may be a branch, which gh pushes to a remote; pass PR URLs", a)
		}
		repo, err := prURLRepository(a)
		if err != nil {
			return err
		}
		if !strings.EqualFold(repo, t.Repo) {
			return fmt.Errorf("gh stack link acts on the clone's repository %s, but %s names %s", t.Repo, a, repo)
		}
	}
	return e.Policy.CheckRepository(t.Repo)
}

// explicitPushURLs returns the push URLs Git would use for an explicit URL,
// with the repository's url.<base>.pushInsteadOf and insteadOf rules applied.
// Git 2.43 cannot read a remote that exists only as -c config, so the URL is
// added as a remote in a throwaway repository, and the rules are passed to that
// repository's get-url with -c. The checked repository is never changed. Any
// failure returns ok=false, so the push is refused.
func (e *Engine) explicitPushURLs(ctx context.Context, prefix []string, raw string) (string, bool) {
	const remoteName = "multica-allowlist-target"
	// The throwaway repository must see only the rules read above. Global and
	// system config would let an includeIf that matches the temp directory
	// rewrite the URL, so both are switched off for its commands. Without an
	// env-capable runner, fail closed.
	isolated, ok := e.Runner.(EnvRunner)
	if !ok {
		return "", false
	}
	scratchEnv := []string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}
	rules, err := e.Runner.Run(ctx, "git", append(append([]string{}, prefix...), "config", "--null", "--get-regexp", `^url\..+\.(push)?insteadof$`)...)
	// Exit 1 means no rule matched; any other failure fails closed.
	if err != nil || (rules.Exit != 0 && rules.Exit != 1) {
		return "", false
	}
	var rewrites []string
	for _, entry := range strings.Split(rules.Stdout, "\x00") {
		if entry == "" {
			continue
		}
		key, value, found := strings.Cut(entry, "\n")
		if !found || strings.Contains(key, "=") || strings.ContainsAny(value, "\n") {
			return "", false
		}
		rewrites = append(rewrites, "-c", key+"="+value)
	}
	dir, err := os.MkdirTemp("", "guard-push-url-")
	if err != nil {
		return "", false
	}
	defer os.RemoveAll(dir)
	if r, err := isolated.RunEnv(ctx, scratchEnv, "git", "init", "-q", dir); err != nil || r.Exit != 0 {
		return "", false
	}
	if r, err := isolated.RunEnv(ctx, scratchEnv, "git", "-C", dir, "remote", "add", remoteName, raw); err != nil || r.Exit != 0 {
		return "", false
	}
	args := append(append([]string{"-C", dir}, rewrites...), "remote", "get-url", "--push", "--all", remoteName)
	r, err := isolated.RunEnv(ctx, scratchEnv, "git", args...)
	if err != nil || r.Exit != 0 {
		return "", false
	}
	return strings.TrimSpace(r.Stdout), true
}

// pushAccess asks Git for effective push URLs (including pushurl and URL
// rewrites), with the same global options as the eventual push. It never
// invokes push, hooks or the network to discover a destination.
func (e *Engine) pushAccess(ctx context.Context, args []string) error {
	var prefix []string
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		a := args[i]
		if a == "--version" || a == "--help" || a == "-h" {
			return nil
		}
		prefix = append(prefix, a)
		i++
		switch {
		case a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" || a == "--namespace" || a == "--config-env":
			if i == len(args) {
				return fmt.Errorf("cannot resolve git global option")
			}
			prefix = append(prefix, args[i])
			i++
		case a == "--no-pager" || a == "--paginate" || a == "--bare" || a == "--no-optional-locks" || strings.HasPrefix(a, "--git-dir=") || strings.HasPrefix(a, "--work-tree=") || strings.HasPrefix(a, "--config-env=") || strings.HasPrefix(a, "--namespace=") || strings.HasPrefix(a, "-C") || strings.HasPrefix(a, "-c"):
		default:
			// Unknown global options could hide a push. Refuse, rather than guessing.
			return fmt.Errorf("cannot resolve git command with global option %s", a)
		}
	}
	if i == len(args) {
		return nil
	}
	if args[i] != "push" {
		r, err := e.Runner.Run(ctx, "git", append(append([]string{}, prefix...), "config", "--get", "alias."+args[i])...)
		if err != nil {
			return fmt.Errorf("cannot resolve Git alias")
		}
		if r.Exit == 0 && strings.TrimSpace(r.Stdout) != "" {
			return fmt.Errorf("cannot resolve Git alias; use git push directly")
		}
		return nil
	}
	i++
	remote := ""
	endFlags := false
	for i < len(args) {
		a := args[i]
		i++
		if a == "--" && !endFlags {
			endFlags = true
			continue
		}
		if !endFlags && strings.HasPrefix(a, "-") {
			switch {
			case a == "--repo":
				if i == len(args) {
					return fmt.Errorf("push --repo needs a value")
				}
				remote = args[i]
				i++
			case strings.HasPrefix(a, "--repo="):
				remote = strings.TrimPrefix(a, "--repo=")
			case a == "--receive-pack" || a == "--exec" || a == "-o" || a == "--push-option":
				if i == len(args) {
					return fmt.Errorf("push option needs a value")
				}
				i++
			case strings.HasPrefix(a, "--receive-pack=") || strings.HasPrefix(a, "--exec=") || strings.HasPrefix(a, "--push-option=") || strings.HasPrefix(a, "--force-with-lease=") || strings.HasPrefix(a, "--signed=") || strings.HasPrefix(a, "-o"):
			case contains([]string{"--all", "--branches", "--prune", "--mirror", "--delete", "--tags", "--follow-tags", "--force", "--force-with-lease", "--force-if-includes", "--no-force-if-includes", "--dry-run", "--porcelain", "--set-upstream", "--verbose", "--quiet", "--progress", "--no-progress", "--no-verify", "--verify", "--atomic", "--no-atomic", "--ipv4", "--ipv6", "--signed", "--no-signed", "--thin", "--no-thin", "-f", "-n", "-u", "-v", "-q", "-d", "-4", "-6"}, a):
			default:
				return fmt.Errorf("cannot resolve push option %s", a)
			}
			continue
		}
		// Git's positional repository takes precedence over --repo.
		remote = a
		break // remaining positional arguments are refspecs
	}
	run := func(extra ...string) (string, bool) {
		r, err := e.Runner.Run(ctx, "git", append(append([]string{}, prefix...), extra...)...)
		return strings.TrimSpace(r.Stdout), err == nil && r.Exit == 0
	}
	if remote == "" {
		branch, _ := run("symbolic-ref", "--quiet", "--short", "HEAD")
		for _, key := range []string{"branch." + branch + ".pushRemote", "remote.pushDefault", "branch." + branch + ".remote"} {
			if v, ok := run("config", "--get", key); ok && v != "" {
				remote = v
				break
			}
		}
		if remote == "" {
			remotes, ok := run("remote")
			if !ok || remotes == "" {
				return fmt.Errorf("cannot resolve push remote")
			}
			all := strings.Fields(remotes)
			remote = "origin"
			if len(all) == 1 {
				remote = all[0]
			}
		}
	}
	urls, ok := run("remote", "get-url", "--push", "--all", remote)
	if !ok {
		// Let Git apply pushInsteadOf/insteadOf to an explicit URL too. -c is
		// process-local; it never changes the repository's config.
		if !strings.Contains(remote, ":") {
			return fmt.Errorf("cannot resolve push remote")
		}
		urls, ok = e.explicitPushURLs(ctx, prefix, remote)
	}
	if !ok || urls == "" {
		return fmt.Errorf("cannot resolve push destination")
	}
	for _, u := range strings.Split(urls, "\n") {
		if err := e.Policy.CheckRepository(u); err != nil {
			return err
		}
	}
	return nil
}
