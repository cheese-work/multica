// Command e2e-protected-push is the agent half of the protected-path journey in
// e2e/protected-path-allow-once.spec.ts (CHE-13086). It is test support only and
// ships in no image.
//
// It builds a local bare "GitHub" remote with a task checkout, then pushes the
// checkout through the real push broker. The broker reads the workspace policy
// and the run's one-time exceptions from the API the way the daemon does, so the
// spec sees the same 403 and the same success an agent would.
//
//	e2e-protected-push init  --dir D --branch B
//	e2e-protected-push followup --dir D
//	e2e-protected-push push  --dir D --branch B --repo-id N --api URL --token T --workspace W --task ID
//
// Each command prints one JSON object on stdout.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

type result struct {
	SHA       string `json:"sha,omitempty"`
	OK        *bool  `json:"ok,omitempty"`
	Error     string `json:"error,omitempty"`
	RemoteSHA string `json:"remote_sha"`
}

func main() {
	if len(os.Args) < 2 {
		fail(errors.New("usage: e2e-protected-push init|followup|push with --dir D"))
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	dir := fs.String("dir", "", "working directory that holds the remote, the cache and the checkout")
	branch := fs.String("branch", "", "short task branch name")
	repoID := fs.String("repo-id", "", "numeric repository ID the broker is pinned to")
	api := fs.String("api", "", "API base URL")
	token := fs.String("token", "", "bearer token the daemon client reads policy and exceptions with")
	workspace := fs.String("workspace", "", "workspace ID")
	task := fs.String("task", "", "task ID of the blocked run")
	_ = fs.Parse(os.Args[2:])
	if *dir == "" {
		fail(errors.New("--dir is required"))
	}
	var out result
	var err error
	switch cmd {
	case "init":
		out, err = initRepo(*dir, *branch)
	case "followup":
		out, err = followup(*dir)
	case "push":
		out, err = push(*dir, *branch, *repoID, *api, *token, *workspace, *task)
	default:
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		fail(err)
	}
	_ = json.NewEncoder(os.Stdout).Encode(out)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "e2e-protected-push:", err)
	os.Exit(1)
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=gc.auto", "GIT_CONFIG_VALUE_0=0", "GIT_CONFIG_KEY_1=maintenance.auto", "GIT_CONFIG_VALUE_1=false",
		"GIT_AUTHOR_NAME=e2e", "GIT_AUTHOR_EMAIL=e2e@example.com", "GIT_COMMITTER_NAME=e2e", "GIT_COMMITTER_EMAIL=e2e@example.com",
		// A fixed date: the same edit is the same commit.
		"GIT_AUTHOR_DATE=1700000000 +0000", "GIT_COMMITTER_DATE=1700000000 +0000")
	b, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, b)
	}
	return strings.TrimSpace(string(b)), nil
}

func paths(dir string) (remote, cache, work string) {
	return filepath.Join(dir, "remote.git"), filepath.Join(dir, "cache.git"), filepath.Join(dir, "work")
}

// initRepo creates the remote, the cache and a checkout one commit ahead of the
// base that changes AGENTS.md, a path the default policy protects.
func initRepo(dir, branch string) (result, error) {
	if branch == "" {
		return result{}, errors.New("--branch is required")
	}
	remote, cache, work := paths(dir)
	seed := filepath.Join(dir, "seed")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		return result{}, err
	}
	steps := [][]string{{seed, "init", "-q", "-b", "main"}}
	for _, s := range steps {
		if _, err := git(s[0], s[1:]...); err != nil {
			return result{}, err
		}
	}
	if err := os.WriteFile(filepath.Join(seed, "AGENTS.md"), []byte("rules\n"), 0o644); err != nil {
		return result{}, err
	}
	for _, s := range [][]string{
		{seed, "add", "."}, {seed, "commit", "-q", "-m", "base"},
		{dir, "clone", "-q", "--bare", seed, remote},
		{dir, "clone", "-q", "--bare", remote, cache},
		{dir, "clone", "-q", "--shared", "--no-checkout", cache, work},
	} {
		if _, err := git(s[0], s[1:]...); err != nil {
			return result{}, err
		}
	}
	base, err := git(seed, "rev-parse", "HEAD")
	if err != nil {
		return result{}, err
	}
	for _, s := range [][]string{
		{work, "checkout", "-q", "-b", branch, base},
		// The sandbox cannot reach the cache's refs; drop the origin the clone made.
		{work, "remote", "remove", "origin"},
	} {
		if _, err := git(s[0], s[1:]...); err != nil {
			return result{}, err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "base"), []byte(base), 0o644); err != nil {
		return result{}, err
	}
	return edit(dir, "reviewed upstream line\n")
}

// followup adds a second commit on top of the first, so the next push is a
// fast-forward of the branch and only the protected path can refuse it.
func followup(dir string) (result, error) {
	return edit(dir, "a different line\n")
}

func edit(dir, body string) (result, error) {
	_, _, work := paths(dir)
	if err := os.WriteFile(filepath.Join(work, "AGENTS.md"), []byte(body), 0o644); err != nil {
		return result{}, err
	}
	if _, err := git(work, "commit", "-q", "-a", "-m", "AGENTS.md: upstream line"); err != nil {
		return result{}, err
	}
	sha, err := git(work, "rev-parse", "HEAD")
	return result{SHA: sha}, err
}

func push(dir, branch, repoID, api, token, workspace, task string) (result, error) {
	for name, v := range map[string]string{"--branch": branch, "--repo-id": repoID, "--api": api, "--token": token, "--workspace": workspace, "--task": task} {
		if v == "" {
			return result{}, fmt.Errorf("%s is required", name)
		}
	}
	remote, cache, work := paths(dir)
	baseRaw, err := os.ReadFile(filepath.Join(dir, "base"))
	if err != nil {
		return result{}, err
	}
	client := daemon.NewClient(api)
	client.SetToken(token)
	pin := broker.Pin{
		Repo: repoID, Ref: "refs/heads/" + branch, Base: strings.TrimSpace(string(baseRaw)),
		RemoteURL: remote, Objects: filepath.Join(cache, "objects"), Task: task,
		Policy:     client.BrokerPolicy(workspace),
		Exceptions: client.BrokerExceptions(task),
	}
	// A unix socket path is short: the working directory can be long.
	sockDir, err := os.MkdirTemp("", "e2ep")
	if err != nil {
		return result{}, err
	}
	defer os.RemoveAll(sockDir)
	socket := filepath.Join(sockDir, "b.sock")
	b, err := broker.New(pin, socket, nil)
	if err != nil {
		return result{}, err
	}
	defer b.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var logs bytes.Buffer
	pushErr := broker.Push(ctx, socket, work, &logs)
	remoteSHA, _ := git(remote, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	ok := pushErr == nil
	res := result{OK: &ok, RemoteSHA: remoteSHA}
	if pushErr != nil {
		res.Error = pushErr.Error()
	}
	return res, nil
}
