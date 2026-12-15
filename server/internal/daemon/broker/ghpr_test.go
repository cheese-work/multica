package broker

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func strp(s string) *string { return &s }

func TestParseGHPRArgs(t *testing.T) {
	t.Parallel()
	read := func(p string) (string, error) {
		if p == "body.md" {
			return "from file\n", nil
		}
		return "", errors.New("no such file")
	}
	cases := []struct {
		name string
		args []string
		want PRRequest
	}{
		{"edit body-file", []string{"pr", "edit", "2484", "--body-file", "body.md"}, PRRequest{Op: "edit", Number: 2484, Body: strp("from file\n")}},
		{"edit -F short", []string{"pr", "edit", "7", "-F", "body.md"}, PRRequest{Op: "edit", Number: 7, Body: strp("from file\n")}},
		{"edit flags first", []string{"pr", "edit", "--title", "T", "--body=B", "9"}, PRRequest{Op: "edit", Number: 9, Title: strp("T"), Body: strp("B")}},
		{"edit hash number", []string{"pr", "edit", "#9", "-t", "T"}, PRRequest{Op: "edit", Number: 9, Title: strp("T")}},
		{"close", []string{"pr", "close", "5"}, PRRequest{Op: "close", Number: 5}},
		{"close hash number", []string{"pr", "close", "#5"}, PRRequest{Op: "close", Number: 5}},
		{"ready", []string{"pr", "ready", "3"}, PRRequest{Op: "ready", Number: 3}},
		{"ready --undo is draft", []string{"pr", "ready", "3", "--undo"}, PRRequest{Op: "draft", Number: 3}},
		{"ready --undo first", []string{"pr", "ready", "--undo", "3", "-R", "o/r"}, PRRequest{Op: "draft", Number: 3, Repo: "o/r"}},
		{"comment", []string{"pr", "comment", "3", "--body", "hi"}, PRRequest{Op: "comment", Number: 3, Body: strp("hi")}},
		{"create", []string{"pr", "create", "-t", "T", "-B", "main", "--draft", "-F", "body.md"}, PRRequest{Op: "create", Title: strp("T"), Base: "main", Draft: true, Body: strp("from file\n")}},
		// --repo/-R and --head/-H are parsed, not trusted: the broker checks
		// them against the pinned repository and task branch.
		{"create repo head", []string{"pr", "create", "--draft", "--repo", "o/r", "--head", "agent/x/y", "--base", "main", "--title", "T", "--body-file", "body.md"}, PRRequest{Op: "create", Title: strp("T"), Base: "main", Draft: true, Body: strp("from file\n"), Repo: "o/r", Head: "agent/x/y"}},
		{"create -R -H", []string{"pr", "create", "-R", "O/R", "-H", "refs/heads/b", "-B", "main", "-t", "T"}, PRRequest{Op: "create", Title: strp("T"), Base: "main", Repo: "O/R", Head: "refs/heads/b"}},
		{"create --repo= --head=", []string{"pr", "create", "--repo=o/r", "--head=b", "-B", "main", "-t", "T"}, PRRequest{Op: "create", Title: strp("T"), Base: "main", Repo: "o/r", Head: "b"}},
		{"edit -R after op", []string{"pr", "edit", "-R", "o/r", "4", "-b", "x"}, PRRequest{Op: "edit", Number: 4, Body: strp("x"), Repo: "o/r"}},
		{"edit -R before pr", []string{"-R", "o/r", "pr", "edit", "4", "-b", "x"}, PRRequest{Op: "edit", Number: 4, Body: strp("x"), Repo: "o/r"}},
		{"edit -R between pr and op", []string{"pr", "-R", "o/r", "edit", "4", "-b", "x"}, PRRequest{Op: "edit", Number: 4, Body: strp("x"), Repo: "o/r"}},
		{"ready --repo trailing", []string{"pr", "ready", "3", "--repo", "o/r"}, PRRequest{Op: "ready", Number: 3, Repo: "o/r"}},
		{"ready --repo= first", []string{"--repo=o/r", "pr", "ready", "3"}, PRRequest{Op: "ready", Number: 3, Repo: "o/r"}},
		{"comment -R", []string{"pr", "comment", "3", "-R", "o/r", "-b", "hi"}, PRRequest{Op: "comment", Number: 3, Body: strp("hi"), Repo: "o/r"}},
		{"close -R", []string{"pr", "close", "1", "-R", "o/r"}, PRRequest{Op: "close", Number: 1, Repo: "o/r"}},
		{"close -Ro/r", []string{"pr", "close", "1", "-Ro/r"}, PRRequest{Op: "close", Number: 1, Repo: "o/r"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ParseGHPRArgs(c.args, read)
			if err != nil || !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %+v, %v; want %+v", got, err, c.want)
			}
		})
	}
}

func TestParseGHPRArgsRefusals(t *testing.T) {
	t.Parallel()
	read := func(string) (string, error) { return "x", nil }
	cases := map[string]struct {
		args []string
		msg  string
	}{
		"edit no number":       {[]string{"pr", "edit", "--body", "x"}, "multica git pr edit"},
		"edit foreign url":     {[]string{"pr", "edit", "https://github.com/other/repo/pull/12", "-b", "x"}, "not a PR number"},
		"edit same-repo url":   {[]string{"pr", "edit", "https://github.com/o/r/pull/12", "-b", "x"}, "not a PR number"},
		"hostname flag":        {[]string{"--hostname", "ghe.example", "pr", "edit", "1", "-b", "x"}, "multica git pr edit"},
		"edit head":            {[]string{"pr", "edit", "1", "--head", "x", "-b", "x"}, "multica git pr edit"},
		"ready head":           {[]string{"pr", "ready", "1", "-H", "x"}, "multica git pr ready"},
		"create merge":         {[]string{"pr", "create", "-t", "T", "-B", "main", "--reviewer", "x"}, "multica git pr create"},
		"create assignee":      {[]string{"pr", "create", "-t", "T", "-B", "main", "--assignee", "x"}, "multica git pr create"},
		"repo needs value":     {[]string{"pr", "close", "1", "-R"}, "requires a value"},
		"edit branch":          {[]string{"pr", "edit", "my-branch", "--body", "x"}, "not a PR number"},
		"edit add-label":       {[]string{"pr", "edit", "1", "--add-label", "x"}, "multica git pr edit"},
		"edit base":            {[]string{"pr", "edit", "1", "--base", "x"}, "multica git pr edit"},
		"body and body-file":   {[]string{"pr", "edit", "1", "-b", "x", "-F", "f"}, "mutually exclusive"},
		"missing flag value":   {[]string{"pr", "edit", "1", "--title"}, "requires a value"},
		"create no base":       {[]string{"pr", "create", "-t", "T"}, "multica git pr create"},
		"create fill":          {[]string{"pr", "create", "--fill", "-B", "main"}, "multica git pr create"},
		"ready undo=false":     {[]string{"pr", "ready", "1", "--undo=false"}, "multica git pr ready"},
		"ready undo head":      {[]string{"pr", "ready", "1", "--undo", "-H", "x"}, "multica git pr"},
		"comment edit-last":    {[]string{"pr", "comment", "1", "--edit-last", "-b", "x"}, "multica git pr comment"},
		"close no number":      {[]string{"pr", "close"}, "multica git pr close"},
		"close url":            {[]string{"pr", "close", "https://github.com/o/r/pull/12"}, "not a PR number"},
		"close branch":         {[]string{"pr", "close", "my-branch"}, "not a PR number"},
		"close comment":        {[]string{"pr", "close", "1", "--comment", "x"}, "multica git pr close"},
		"close delete-branch":  {[]string{"pr", "close", "1", "--delete-branch"}, "multica git pr close"},
		"close -d":             {[]string{"pr", "close", "1", "-d"}, "multica git pr close"},
		"merge is not handled": {[]string{"pr", "merge", "1"}, "not a broker PR operation"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseGHPRArgs(c.args, read)
			if err == nil || !strings.Contains(err.Error(), c.msg) {
				t.Fatalf("err = %v, want it to contain %q", err, c.msg)
			}
		})
	}
	if _, err := ParseGHPRArgs([]string{"pr", "edit", "1", "-F", "missing"}, func(string) (string, error) { return "", errors.New("boom") }); err == nil || !strings.Contains(err.Error(), "read body file") {
		t.Fatalf("unreadable body file: %v", err)
	}
}

// gh pr create|edit|ready|comment must reach `multica git pr --gh-args`, never
// `multica git read-token` and never the real gh. Reads keep the old path.
func TestGHShimRoutesPRMutationsToBroker(t *testing.T) {
	// Not parallel: scripts are written just before they are run.
	dir := t.TempDir()
	log := filepath.Join(dir, "multica.log")
	fakeMultica := filepath.Join(dir, "multica")
	fakeGH := filepath.Join(dir, "realgh")
	os.WriteFile(fakeMultica, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+log+"'\n[ \"$1 $2\" = \"git read-token\" ] && echo ghs_read\nexit 0\n"), 0o755)
	os.WriteFile(fakeGH, []byte("#!/bin/sh\necho \"REALGH $*\"\n"), 0o755)
	shim, err := WriteGHShim(dir, fakeGH, fakeMultica)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"pr", "edit", "2484", "--body-file", "b.md"},
		{"pr", "create", "-t", "T", "-B", "main"},
		{"pr", "ready", "1"},
		{"pr", "ready", "1", "--undo"},
		{"pr", "close", "1"},
		{"pr", "comment", "1", "-b", "x y"},
		{"-R", "other/repo", "pr", "edit", "1", "-b", "x"},
		{"--repo", "other/repo", "pr", "ready", "1"},
		{"--repo=other/repo", "pr", "comment", "1", "-b", "x"},
		{"pr", "merge", "7", "--squash", "--match-head-commit", "0123456789abcdef0123456789abcdef01234567"},
		{"-R", "o/r", "pr", "merge", "7", "--merge", "--match-head-commit", "0123456789abcdef0123456789abcdef01234567"},
	} {
		os.Remove(log)
		out, err := exec.Command(shim, args...).CombinedOutput()
		if err != nil || strings.Contains(string(out), "REALGH") {
			t.Fatalf("%v: real gh ran or failed: %q %v", args, out, err)
		}
		got, _ := os.ReadFile(log)
		want := "git pr --gh-args -- " + strings.Join(args, " ") + "\n"
		if string(got) != want {
			t.Fatalf("%v: multica saw %q, want %q", args, got, want)
		}
	}
	// Reads and other pr subcommands still take the read-token path.
	for _, args := range [][]string{{"pr", "view", "1"}, {"pr", "checks", "1"}, {"api", "repos/o/r/pulls/1"}, {"pr", "list"}, {"-R", "o/r", "pr", "view", "1"}, {"api", "-X", "GET", "pr"}} {
		os.Remove(log)
		out, err := exec.Command(shim, args...).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "REALGH "+strings.Join(args, " ") {
			t.Fatalf("%v: %q %v", args, out, err)
		}
		got, _ := os.ReadFile(log)
		if !strings.HasPrefix(string(got), "git read-token --gh-args -- "+strings.Join(args, " ")) {
			t.Fatalf("%v: multica saw %q, want read-token", args, got)
		}
	}
}
