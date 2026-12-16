package broker

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ParseGHPRArgs turns the arguments of one `gh pr create|edit|ready [--undo]|comment|close`
// call into the broker request that does the same thing to this run's own PR.
// args are the gh arguments: ["pr", "edit", "123", "--body-file", "b.md"]. Flags
// may come before the subcommand (`gh -R o/r pr edit 1`). `-R`/`--repo` (every
// op) and `-H`/`--head` (create) are parsed into PRRequest.Repo and .Head, not
// trusted: the broker compares them with the run's pinned repository and task
// branch and refuses a mismatch before any GitHub call. A flag with no broker
// equivalent is refused.
//
// Only flags that map cleanly are accepted. Anything else is refused with a
// message that names the exact `multica git pr <op>` command, because the `gh`
// wrapper holds a read-only token and a write sent with it would reach GitHub
// as an opaque "Resource not accessible by integration" failure. readFile
// loads --body-file ("-" is stdin, which the caller resolves).
func ParseGHPRArgs(args []string, readFile func(path string) (string, error)) (PRRequest, error) {
	op, args, ok := splitGHPR(args)
	if !ok {
		return PRRequest{}, errors.New("not a gh pr command")
	}
	var (
		valued map[string]string // flag name or short -> canonical long name
		bools  map[string]string
	)
	switch op {
	case "create":
		valued = map[string]string{"--title": "title", "-t": "title", "--body": "body", "-b": "body", "--body-file": "body-file", "-F": "body-file", "--base": "base", "-B": "base", "--head": "head", "-H": "head", "--repo": "repo", "-R": "repo"}
		bools = map[string]string{"--draft": "draft", "-d": "draft"}
	case "edit":
		valued = map[string]string{"--title": "title", "-t": "title", "--body": "body", "-b": "body", "--body-file": "body-file", "-F": "body-file", "--repo": "repo", "-R": "repo"}
	case "comment":
		valued = map[string]string{"--body": "body", "-b": "body", "--body-file": "body-file", "-F": "body-file", "--repo": "repo", "-R": "repo"}
	case "ready":
		valued = map[string]string{"--repo": "repo", "-R": "repo"}
		bools = map[string]string{"--undo": "undo"} // gh pr ready --undo converts the PR back to a draft
	case "close":
		valued = map[string]string{"--repo": "repo", "-R": "repo"}
	default:
		return PRRequest{}, fmt.Errorf("gh pr %s is not a broker PR operation", op)
	}
	hint := fmt.Sprintf("use `multica git pr %s` (see `multica git pr --help`)", op)
	unsupported := func(what string) (PRRequest, error) {
		return PRRequest{}, fmt.Errorf("gh pr %s: %s is not supported in a restricted run, whose gh token is read-only; %s", op, what, hint)
	}

	req := PRRequest{Op: op}
	var (
		bodyFile string
		pos      []string
	)
	set := func(name, val string) {
		switch name {
		case "title":
			req.Title = &val
		case "body":
			req.Body = &val
		case "body-file":
			bodyFile = val
		case "base":
			req.Base = val
		case "repo":
			req.Repo = val
		case "head":
			req.Head = val
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			pos = append(pos, args[i+1:]...)
			i = len(args)
		case strings.HasPrefix(a, "--") || (len(a) > 1 && a[0] == '-'):
			name, val, hasEq := a, "", false
			if strings.HasPrefix(a, "--") {
				name, val, hasEq = strings.Cut(a, "=")
			} else if len(a) > 2 {
				name, val, hasEq = a[:2], a[2:], true // -tTitle
				if val[0] == '=' {
					val = val[1:]
				}
			}
			if long, ok := bools[name]; ok && !hasEq {
				switch long {
				case "draft":
					req.Draft = true
				case "undo":
					req.Op = "draft"
				}
				continue
			}
			long, ok := valued[name]
			if !ok {
				return unsupported("flag " + name)
			}
			if !hasEq {
				if i+1 >= len(args) {
					return PRRequest{}, fmt.Errorf("gh pr %s: flag %s requires a value", op, name)
				}
				i++
				val = args[i]
			}
			set(long, val)
		default:
			pos = append(pos, a)
		}
	}

	if bodyFile != "" {
		if req.Body != nil {
			return PRRequest{}, fmt.Errorf("gh pr %s: --body and --body-file are mutually exclusive", op)
		}
		text, err := readFile(bodyFile)
		if err != nil {
			return PRRequest{}, fmt.Errorf("gh pr %s: read body file: %w", op, err)
		}
		req.Body = &text
	}
	if op == "create" {
		if len(pos) > 0 {
			return unsupported("positional arguments")
		}
		if req.Title == nil || *req.Title == "" || req.Base == "" {
			return PRRequest{}, errors.New("gh pr create needs --title and --base in a restricted run; " + hint)
		}
		return req, nil
	}
	if len(pos) != 1 {
		return PRRequest{}, fmt.Errorf("gh pr %s needs the PR number (a branch cannot be inferred in a restricted run); %s", op, hint)
	}
	n, err := prNumber(pos[0])
	if err != nil {
		return PRRequest{}, fmt.Errorf("gh pr %s: %w; %s", op, err, hint)
	}
	req.Number = n
	return req, nil
}

// splitGHPR finds the `pr <op>` subcommand among the first two positional
// arguments, skipping flags and the values of gh's repository and host flags,
// and returns the op with the remaining arguments (flags and operands) in order.
func splitGHPR(args []string) (op string, rest []string, ok bool) {
	var pos int
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return "", nil, false
		case strings.HasPrefix(a, "-"):
			rest = append(rest, a)
			if (a == "-R" || a == "--repo" || a == "--hostname") && i+1 < len(args) {
				i++
				rest = append(rest, args[i])
			}
		default:
			pos++
			switch {
			case pos == 1 && a != "pr":
				return "", nil, false
			case pos == 2:
				return a, append(rest, args[i+1:]...), true
			}
		}
	}
	return "", nil, false
}

// prNumber accepts "123" and "#123". A URL or branch is refused: a URL can name
// another repository, and the broker acts only on the run's own repository.
func prNumber(s string) (int, error) {
	s = strings.TrimPrefix(s, "#")
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%q is not a PR number", s)
	}
	return n, nil
}

// IsGHPRMerge reports whether args are a `gh pr merge` call, so the caller
// routes it to ParseGHMergeArgs instead of ParseGHPRArgs.
func IsGHPRMerge(args []string) bool {
	op, _, ok := splitGHPR(args)
	return ok && op == "merge"
}

// ParseGHMergeArgs turns one `gh pr merge <number> --match-head-commit <sha>
// [--squash|--merge] [-R owner/repo]` call into a broker merge request. Only
// those flags are accepted: the broker never takes an admin bypass, auto-merge,
// a rebase or a branch deletion, and a call with no --match-head-commit is
// refused because the merge must land exactly the head that was reviewed.
func ParseGHMergeArgs(args []string, _ func(path string) (string, error)) (MergeRequest, error) {
	op, args, ok := splitGHPR(args)
	if !ok || op != "merge" {
		return MergeRequest{}, errors.New("not a gh pr merge command")
	}
	const hint = "use `multica git pr merge <number> --match-head-commit <sha> [--squash|--merge]`"
	var (
		req MergeRequest
		pos []string
	)
	method := func(m string) error {
		if req.Method != "" && req.Method != m {
			return errors.New("gh pr merge: --squash and --merge are mutually exclusive")
		}
		req.Method = m
		return nil
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, val, hasEq := a, "", false
		if strings.HasPrefix(a, "--") {
			name, val, hasEq = strings.Cut(a, "=")
		}
		switch {
		case a == "--":
			pos = append(pos, args[i+1:]...)
			i = len(args)
		case (name == "--squash" || name == "-s" || name == "--merge" || name == "-m") && hasEq:
			return MergeRequest{}, fmt.Errorf("gh pr merge: %s takes no value in a restricted run; pass it bare; %s", name, hint)
		case name == "--squash" || name == "-s":
			if err := method("squash"); err != nil {
				return MergeRequest{}, err
			}
		case name == "--merge" || name == "-m":
			if err := method("merge"); err != nil {
				return MergeRequest{}, err
			}
		case name == "--match-head-commit" || name == "-R" || name == "--repo":
			if !hasEq {
				if i+1 >= len(args) {
					return MergeRequest{}, fmt.Errorf("gh pr merge: flag %s requires a value", name)
				}
				i++
				val = args[i]
			}
			if name == "--match-head-commit" {
				req.MatchHead = val
			} else {
				req.Repo = val
			}
		case strings.HasPrefix(a, "-") && len(a) > 1:
			return MergeRequest{}, fmt.Errorf("gh pr merge: flag %s is not supported in a restricted run, whose gh token is read-only; %s", name, hint)
		default:
			pos = append(pos, a)
		}
	}
	if req.MatchHead == "" {
		return MergeRequest{}, errors.New("gh pr merge needs --match-head-commit <full head sha> in a restricted run; " + hint)
	}
	if len(pos) != 1 {
		return MergeRequest{}, fmt.Errorf("gh pr merge needs the PR number (a branch or URL cannot be used in a restricted run); %s", hint)
	}
	n, err := prNumber(pos[0])
	if err != nil {
		return MergeRequest{}, fmt.Errorf("gh pr merge: %w; %s", err, hint)
	}
	req.Number = n
	return req, nil
}
