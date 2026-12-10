package broker

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ParseGHPRArgs turns the arguments of one `gh pr create|edit|ready|comment`
// call into the broker request that does the same thing to this run's own PR.
// args start at "pr": ["pr", "edit", "123", "--body-file", "b.md"].
//
// Only flags that map cleanly are accepted. Anything else is refused with a
// message that names the exact `multica git pr <op>` command, because the `gh`
// wrapper holds a read-only token and a write sent with it would reach GitHub
// as an opaque "Resource not accessible by integration" failure. readFile
// loads --body-file ("-" is stdin, which the caller resolves).
func ParseGHPRArgs(args []string, readFile func(path string) (string, error)) (PRRequest, error) {
	if len(args) < 2 || args[0] != "pr" {
		return PRRequest{}, errors.New("not a gh pr command")
	}
	op := args[1]
	var (
		valued map[string]string // flag name or short -> canonical long name
		bools  map[string]string
	)
	switch op {
	case "create":
		valued = map[string]string{"--title": "title", "-t": "title", "--body": "body", "-b": "body", "--body-file": "body-file", "-F": "body-file", "--base": "base", "-B": "base"}
		bools = map[string]string{"--draft": "draft", "-d": "draft"}
	case "edit":
		valued = map[string]string{"--title": "title", "-t": "title", "--body": "body", "-b": "body", "--body-file": "body-file", "-F": "body-file"}
	case "comment":
		valued = map[string]string{"--body": "body", "-b": "body", "--body-file": "body-file", "-F": "body-file"}
	case "ready":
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
		}
	}
	for i := 2; i < len(args); i++ {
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
				if long == "draft" {
					req.Draft = true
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

// prNumber accepts "123", "#123" and a github.com pull request URL.
func prNumber(s string) (int, error) {
	s = strings.TrimPrefix(s, "#")
	if i := strings.LastIndex(s, "/pull/"); i >= 0 && strings.HasPrefix(s, "https://github.com/") {
		s = strings.TrimRight(s[i+len("/pull/"):], "/")
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%q is not a PR number", s)
	}
	return n, nil
}
