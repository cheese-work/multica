package guard

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/multica-ai/multica/server/internal/proseguard"
)

const emptyTreeSHA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

type parsedGitPush struct {
	prefix   []string
	subcmd   string
	isHelp   bool
	all      bool
	branches bool
	tags     bool
	mirror   bool
	delete   bool
	remote   string
	refspecs []string
}

type pushTip struct {
	localRef  string
	remoteRef string
	commitOID string
}

type commitNode struct {
	oid     string
	parents []string
}

type diffTreeEntry struct {
	status  string
	oldPath string
	newPath string
}

func (e *Engine) gitPushProsePreflight(ctx context.Context, args []string) (decision, bool) {
	pol := e.pol()
	mode := proseguard.ModeOff
	var prosePol *proseguard.Policy
	if pol != nil && pol.Prose != nil {
		prosePol = pol.Prose
		mode = prosePol.EffectiveMode()
	}
	if mode == proseguard.ModeOff {
		return pass(args), false
	}

	runCtx := proseguard.RunContextFromEnv(e.getenv)
	if !runCtx.Managed {
		// Human Git invocations outside a daemon-managed run remain outside the checker.
		return pass(args), false
	}

	parsed, err := parseGitPushCall(args)
	if err != nil {
		return e.proseFailure(mode, "malformed-push-args", err.Error(), args), true
	}
	if parsed.isHelp {
		return pass(args), false
	}
	if parsed.subcmd == "" {
		return pass(args), false
	}
	if parsed.subcmd != "push" {
		if r, rerr := e.runGit(ctx, parsed.prefix, "config", "--get", "alias."+parsed.subcmd); rerr == nil && r.Exit == 0 && strings.TrimSpace(r.Stdout) != "" {
			return e.proseFailure(mode, "git-alias-refused", "cannot resolve Git alias; use git push directly", args), true
		}
		return pass(args), false
	}
	if parsed.delete {
		return pass(args), false
	}

	remote, err := e.resolvePushRemote(ctx, parsed)
	if err != nil {
		return e.proseFailure(mode, "missing-ancestry", err.Error(), args), true
	}

	remoteRefs, err := e.fetchRemoteAdvertisedRefs(ctx, parsed.prefix, remote)
	if err != nil {
		return e.proseFailure(mode, "missing-ancestry", err.Error(), args), true
	}

	tips, err := e.resolvePushTips(ctx, parsed, remote, remoteRefs)
	if err != nil {
		return e.proseFailure(mode, "missing-ancestry", err.Error(), args), true
	}
	if len(tips) == 0 {
		return pass(args), false
	}

	commits, err := e.enumerateOutgoingCommits(ctx, parsed.prefix, tips, remoteRefs)
	if err != nil {
		return e.proseFailure(mode, "missing-ancestry", err.Error(), args), true
	}

	isUpstreamSync := anyUpstreamSyncRef(tips)
	var candidates []proseguard.Candidate
	var exclusions []proseguard.Candidate

	if len(commits) == 0 && isUpstreamSync {
		for _, tip := range tips {
			if e.isAncestorOfAny(ctx, parsed.prefix, tip.commitOID, remoteRefs.upstreamMirrorList) {
				exclusions = append(exclusions, proseguard.Candidate{
					ID:              shortSHA(tip.commitOID) + ":upstream-sync",
					Route:           "git.push",
					Kind:            "doc",
					ExclusionReason: "verified_upstream_import",
				})
				break
			}
		}
	}

	for _, c := range commits {
		if len(c.parents) >= 2 {
			// Never lint a merge commit's combined diff. Verify imported parents on upstream-sync pushes.
			mergedUpstream := false
			for _, p := range c.parents[1:] {
				if e.isAncestorOfAny(ctx, parsed.prefix, p, remoteRefs.upstreamMirrorList) {
					mergedUpstream = true
				} else if isUpstreamSync && !e.isAncestorOfAny(ctx, parsed.prefix, p, remoteRefs.knownLocalList) {
					return e.proseFailure(mode, "unverifiable-upstream-import",
						fmt.Sprintf("merge %s parent %s is not reachable from any advertised origin ref", shortSHA(c.oid), shortSHA(p)), args), true
				}
			}
			if mergedUpstream {
				exclusions = append(exclusions, proseguard.Candidate{
					ID:              shortSHA(c.oid) + ":upstream-import",
					Route:           "git.push",
					Kind:            "doc",
					ExclusionReason: "verified_upstream_import",
				})
			} else if isUpstreamSync || e.mergeTouchesProseDocs(ctx, parsed.prefix, c) {
				exclusions = append(exclusions, proseguard.Candidate{
					ID:              shortSHA(c.oid) + ":merge",
					Route:           "git.push",
					Kind:            "doc",
					ExclusionReason: "merge_commit",
				})
			}
			continue
		}

		parentRef := emptyTreeSHA
		if len(c.parents) == 1 {
			parentRef = c.parents[0]
		}
		entries, err := e.diffTreeRaw(ctx, parsed.prefix, parentRef, c.oid)
		if err != nil {
			return e.proseFailure(mode, "missing-ancestry", err.Error(), args), true
		}

		for _, ent := range entries {
			if ent.newPath == "UPSTREAM_VERSION" && !e.isAncestorOfAny(ctx, parsed.prefix, c.oid, remoteRefs.upstreamMirrorList) {
				return e.proseFailure(mode, "unverifiable-upstream-import",
					fmt.Sprintf("commit %s modifies UPSTREAM_VERSION without advertised origin mirror ancestry", shortSHA(c.oid)), args), true
			}
			if ent.status == "D" || !proseguard.IsProseDocPath(ent.newPath) {
				continue
			}
			ranges, err := e.diffZeroContextHunks(ctx, parsed.prefix, parentRef, c.oid, ent)
			if err != nil {
				return e.proseFailure(mode, "missing-ancestry", err.Error(), args), true
			}
			if len(ranges) == 0 {
				if (strings.HasPrefix(ent.status, "R") || strings.HasPrefix(ent.status, "C")) &&
					ent.oldPath != "" && !proseguard.IsProseDocPath(ent.oldPath) {
					blob, err := e.readGitBlob(ctx, parsed.prefix, c.oid, ent.newPath)
					if err != nil {
						return e.proseFailure(mode, "unreadable-content", err.Error(), args), true
					}
					if nLines := countLFProofLines(blob); nLines > 0 {
						ranges = [][2]int{{1, nLines}}
					}
				}
			}
			if len(ranges) == 0 {
				exclusions = append(exclusions, proseguard.Candidate{
					ID:              shortSHA(c.oid) + ":" + ent.newPath,
					Route:           "git.push",
					Kind:            docKindForPath(ent.newPath),
					ExclusionReason: "unchanged_history",
				})
				continue
			}
			blob, err := e.readGitBlob(ctx, parsed.prefix, c.oid, ent.newPath)
			if err != nil {
				return e.proseFailure(mode, "unreadable-content", err.Error(), args), true
			}
			sum := sha256.Sum256(blob)
			blobSHA := hex.EncodeToString(sum[:])
			b64 := base64.StdEncoding.EncodeToString(blob)
			candidates = append(candidates, proseguard.Candidate{
				ID:            shortSHA(c.oid) + ":" + ent.newPath,
				Route:         "git.push",
				Kind:          docKindForPath(ent.newPath),
				ContentB64:    &b64,
				BlobSHA256:    blobSHA,
				ChangedRanges: ranges,
			})
		}
	}

	allCandidates := make([]proseguard.Candidate, 0, len(candidates)+len(exclusions))
	allCandidates = append(allCandidates, candidates...)
	allCandidates = append(allCandidates, exclusions...)
	if len(allCandidates) == 0 {
		return pass(args), false
	}

	policySHA := prosePol.PolicySHA256
	if policySHA == "" {
		policySHA = strings.TrimSpace(e.getenv(PolicySHAEnv))
	}
	active := prosePol.ActiveDenyRules
	if active == nil {
		active = []string{}
	}
	req := proseguard.BatchRequest{
		Schema: proseguard.BatchRequestSchema,
		Policy: proseguard.PolicyRequest{
			Version:               prosePol.Version,
			Mode:                  mode,
			ActiveDenyRules:       active,
			ExpectedCheckerSHA256: prosePol.ExpectedCheckerSHA256,
			PolicySHA256:          policySHA,
		},
		Run:        runCtx,
		Candidates: allCandidates,
	}
	cfg := proseguard.Config{
		BundleDir: e.getenv(proseguard.BundleEnv),
		PythonBin: e.getenv(proseguard.PythonEnv),
	}
	resp, err := proseguard.CheckBatch(ctx, cfg, req)
	if err != nil {
		return e.proseFailure(mode, "checker-error", err.Error(), args), true
	}

	// Log intermediate candidates directly so every blob/range digest is captured.
	var primary decision
	hasPrimary := false
	for i, cand := range resp.Candidates {
		d := decisionFromCandidate(mode, cand, args)
		if i == len(resp.Candidates)-1 && !hasPrimary {
			primary = d
			hasPrimary = true
		} else if d.kind == KindRefused && (!hasPrimary || primary.kind != KindRefused) {
			if hasPrimary {
				e.log(&Plugin{Name: "ste-prose"}, "git", args, primary)
			}
			primary = d
			hasPrimary = true
		} else {
			e.log(&Plugin{Name: "ste-prose"}, "git", args, d)
		}
	}
	if !hasPrimary {
		return pass(args), false
	}
	if mode == proseguard.ModeDeny && resp.Disposition != "publish" && primary.kind != KindRefused {
		return e.proseFailure(mode, "checker-error", "batch disposition refused", args), true
	}
	return primary, true
}

func decisionFromCandidate(mode string, cand proseguard.CandidateResult, args []string) decision {
	gd := cand.GuardDecision
	note := enrichCandidateNote(gd.Note, cand)
	switch gd.Action {
	case KindRefused:
		msg := gd.Line
		if msg == "" && cand.Error != nil {
			msg = cand.Error.Code + ": " + cand.Error.Message
		}
		if msg == "" {
			msg = fmt.Sprintf("ste-prose (%s): refused %s", mode, cand.ID)
		}
		d := refuse(2, "%s", msg)
		d.note = note
		d.issue = gd.Issue
		return d
	case KindPluginError:
		msg := gd.Line
		if msg == "" && cand.Error != nil {
			msg = cand.Error.Code + ": " + cand.Error.Message
		}
		return decision{kind: KindPluginError, args: args, line: msg, note: note, issue: gd.Issue}
	case KindShadowHit:
		return decision{kind: KindShadowHit, args: args, note: note, issue: gd.Issue}
	default:
		return decision{kind: KindPass, args: args, note: note, issue: gd.Issue}
	}
}

func enrichCandidateNote(raw string, cand proseguard.CandidateResult) string {
	hasBlob := cand.BlobSHA256 != nil && *cand.BlobSHA256 != ""
	hasRanges := cand.ChangedRangesSHA256 != nil && *cand.ChangedRangesSHA256 != ""
	hasExcl := cand.ExclusionReason != nil && *cand.ExclusionReason != ""
	if !hasBlob && !hasRanges && !hasExcl {
		return raw
	}
	m := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return raw
		}
	}
	if hasBlob {
		if _, ok := m["blob_sha256"]; !ok {
			m["blob_sha256"] = *cand.BlobSHA256
		}
	}
	if hasRanges {
		if _, ok := m["changed_ranges_sha256"]; !ok {
			m["changed_ranges_sha256"] = *cand.ChangedRangesSHA256
		}
	}
	if hasExcl {
		if _, ok := m["exclusion_reason"]; !ok {
			m["exclusion_reason"] = *cand.ExclusionReason
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return string(b)
}

func (e *Engine) proseFailure(mode, code, msg string, args []string) decision {
	noteBytes, _ := json.Marshal(map[string]string{"error_code": code})
	if mode == proseguard.ModeDeny {
		d := refuse(2, "ste-prose (%s): %s: %s", mode, code, msg)
		d.note = string(noteBytes)
		return d
	}
	return decision{
		kind: KindPluginError,
		args: args,
		line: fmt.Sprintf("ste-prose could not check this call (%s: %s); running it unchecked", code, firstLine(msg, 160)),
		note: string(noteBytes),
	}
}

func parseGitPushCall(args []string) (parsedGitPush, error) {
	var p parsedGitPush
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		a := args[i]
		if a == "--version" || a == "--help" || a == "-h" {
			p.isHelp = true
			return p, nil
		}
		p.prefix = append(p.prefix, a)
		i++
		switch {
		case a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" || a == "--namespace" || a == "--config-env":
			if i == len(args) {
				return p, fmt.Errorf("cannot resolve git global option %s", a)
			}
			p.prefix = append(p.prefix, args[i])
			i++
		case a == "--no-pager" || a == "--paginate" || a == "--bare" || a == "--no-optional-locks" ||
			strings.HasPrefix(a, "--git-dir=") || strings.HasPrefix(a, "--work-tree=") ||
			strings.HasPrefix(a, "--config-env=") || strings.HasPrefix(a, "--namespace=") ||
			strings.HasPrefix(a, "-C") || strings.HasPrefix(a, "-c"):
		default:
			return p, fmt.Errorf("cannot resolve git global option %s", a)
		}
	}
	if i == len(args) {
		return p, nil
	}
	p.subcmd = args[i]
	if p.subcmd != "push" {
		return p, nil
	}
	i++
	endFlags := false
	var positionals []string
	for i < len(args) {
		a := args[i]
		i++
		if a == "--" && !endFlags {
			endFlags = true
			continue
		}
		if !endFlags && strings.HasPrefix(a, "-") {
			switch {
			case a == "--help" || a == "-h":
				p.isHelp = true
				return p, nil
			case a == "--repo":
				if i == len(args) {
					return p, fmt.Errorf("push --repo needs a value")
				}
				p.remote = args[i]
				i++
			case strings.HasPrefix(a, "--repo="):
				p.remote = strings.TrimPrefix(a, "--repo=")
			case a == "--all":
				p.all = true
			case a == "--branches":
				p.branches = true
			case a == "--tags":
				p.tags = true
			case a == "--mirror":
				p.mirror = true
			case a == "--delete" || a == "-d":
				p.delete = true
			case a == "--receive-pack" || a == "--exec" || a == "-o" || a == "--push-option":
				if i == len(args) {
					return p, fmt.Errorf("push option %s needs a value", a)
				}
				i++
			case strings.HasPrefix(a, "--receive-pack=") || strings.HasPrefix(a, "--exec=") ||
				strings.HasPrefix(a, "--push-option=") || strings.HasPrefix(a, "--force-with-lease=") ||
				strings.HasPrefix(a, "--signed=") || strings.HasPrefix(a, "-o"):
			case contains([]string{"--prune", "--follow-tags", "--force", "--force-with-lease",
				"--force-if-includes", "--no-force-if-includes", "--dry-run", "--porcelain",
				"--set-upstream", "--verbose", "--quiet", "--progress", "--no-progress",
				"--no-verify", "--verify", "--atomic", "--no-atomic", "--ipv4", "--ipv6",
				"--signed", "--no-signed", "--thin", "--no-thin", "-f", "-n", "-u", "-v", "-q", "-4", "-6"}, a):
			default:
				return p, fmt.Errorf("cannot resolve push option %s", a)
			}
			continue
		}
		positionals = append(positionals, a)
	}
	if len(positionals) > 0 {
		p.remote = positionals[0]
		p.refspecs = positionals[1:]
	}
	return p, nil
}

func (e *Engine) runGit(ctx context.Context, prefix []string, extra ...string) (Result, error) {
	args := make([]string, 0, len(prefix)+len(extra))
	args = append(args, prefix...)
	args = append(args, extra...)
	return e.Runner.Run(ctx, "git", args...)
}

func (e *Engine) runGitStdin(ctx context.Context, stdin []byte, prefix []string, extra ...string) (Result, error) {
	args := make([]string, 0, len(prefix)+len(extra))
	args = append(args, prefix...)
	args = append(args, extra...)
	if sr, ok := e.Runner.(StdinRunner); ok {
		return sr.RunWithInput(ctx, stdin, "git", args...)
	}
	return e.Runner.Run(ctx, "git", args...)
}

func (e *Engine) resolvePushRemote(ctx context.Context, p parsedGitPush) (string, error) {
	if p.remote != "" {
		return p.remote, nil
	}
	if branchRes, err := e.runGit(ctx, p.prefix, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil && branchRes.Exit == 0 {
		branch := strings.TrimSpace(branchRes.Stdout)
		for _, key := range []string{"branch." + branch + ".pushRemote", "remote.pushDefault", "branch." + branch + ".remote"} {
			if r, err := e.runGit(ctx, p.prefix, "config", "--get", key); err == nil && r.Exit == 0 && strings.TrimSpace(r.Stdout) != "" {
				return strings.TrimSpace(r.Stdout), nil
			}
		}
	}
	r, err := e.runGit(ctx, p.prefix, "remote")
	if err != nil || r.Exit != 0 || strings.TrimSpace(r.Stdout) == "" {
		return "", fmt.Errorf("cannot resolve push remote")
	}
	all := strings.Fields(r.Stdout)
	if len(all) == 1 {
		return all[0], nil
	}
	if contains(all, "origin") {
		return "origin", nil
	}
	return "", fmt.Errorf("cannot resolve push remote")
}

type remoteRefState struct {
	remoteRefOID       map[string]string
	knownLocal         map[string]bool
	knownLocalList     []string
	upstreamMirrorList []string
}

func isUpstreamMirrorRef(ref string) bool {
	return ref == "refs/heads/upstream-main" ||
		strings.HasPrefix(ref, "refs/heads/upstream/") ||
		strings.HasPrefix(ref, "refs/heads/mirror/")
}

func (e *Engine) fetchRemoteAdvertisedRefs(ctx context.Context, prefix []string, remote string) (*remoteRefState, error) {
	res, err := e.runGit(ctx, prefix, "ls-remote", remote)
	if err != nil || res.Exit != 0 {
		why := firstLine(res.Stderr, 120)
		if err != nil {
			why = err.Error()
		}
		return nil, fmt.Errorf("cannot read remote advertised refs from %s (%s)", remote, why)
	}
	st := &remoteRefState{
		remoteRefOID: map[string]string{},
		knownLocal:   map[string]bool{},
	}
	var uniqueOIDs []string
	seenOID := map[string]bool{}
	for _, line := range strings.Split(res.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		oid, ref, ok := strings.Cut(line, "\t")
		if !ok || oid == "" || ref == "" {
			continue
		}
		if strings.HasSuffix(ref, "^{}") {
			baseRef := strings.TrimSuffix(ref, "^{}")
			st.remoteRefOID[baseRef] = oid
		} else if _, exists := st.remoteRefOID[ref]; !exists {
			st.remoteRefOID[ref] = oid
		}
		if !seenOID[oid] {
			seenOID[oid] = true
			uniqueOIDs = append(uniqueOIDs, oid)
		}
	}
	if len(uniqueOIDs) > 0 {
		types, err := e.checkLocalCommitOIDs(ctx, prefix, uniqueOIDs)
		if err != nil {
			return nil, err
		}
		for oid, isCommit := range types {
			if isCommit {
				st.knownLocal[oid] = true
				st.knownLocalList = append(st.knownLocalList, oid)
			}
		}
	}
	seenMirror := map[string]bool{}
	for ref, oid := range st.remoteRefOID {
		if isUpstreamMirrorRef(ref) && st.knownLocal[oid] && !seenMirror[oid] {
			seenMirror[oid] = true
			st.upstreamMirrorList = append(st.upstreamMirrorList, oid)
		}
	}
	return st, nil
}

func (e *Engine) checkLocalCommitOIDs(ctx context.Context, prefix, oids []string) (map[string]bool, error) {
	out := make(map[string]bool, len(oids))
	if _, ok := e.Runner.(StdinRunner); ok {
		input := strings.Join(oids, "\n") + "\n"
		res, err := e.runGitStdin(ctx, []byte(input), prefix, "cat-file", "--batch-check=%(objecttype)")
		if err != nil || res.Exit != 0 {
			return nil, fmt.Errorf("cat-file batch-check failed: %s", firstLine(res.Stderr, 120))
		}
		lines := strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n")
		for i, oid := range oids {
			if i < len(lines) && strings.TrimSpace(lines[i]) == "commit" {
				out[oid] = true
			}
		}
		return out, nil
	}
	for _, oid := range oids {
		res, err := e.runGit(ctx, prefix, "cat-file", "-t", oid)
		if err == nil && res.Exit == 0 && strings.TrimSpace(res.Stdout) == "commit" {
			out[oid] = true
		}
	}
	return out, nil
}

func (e *Engine) resolvePushTips(ctx context.Context, p parsedGitPush, remote string, remoteRefs *remoteRefState) ([]pushTip, error) {
	var tips []pushTip
	addRef := func(localRef, remoteRef string) error {
		r, err := e.runGit(ctx, p.prefix, "rev-parse", "--verify", localRef+"^{commit}")
		if err != nil || r.Exit != 0 {
			// Check if it is a valid non-commit object (e.g. blob/tree tag); skip non-commits.
			if chk, cerr := e.runGit(ctx, p.prefix, "rev-parse", "--verify", localRef); cerr == nil && chk.Exit == 0 {
				return nil
			}
			return fmt.Errorf("cannot resolve local ref %s", localRef)
		}
		oid := strings.TrimSpace(r.Stdout)
		if remoteRef != "" {
			if remOID, exists := remoteRefs.remoteRefOID[remoteRef]; exists && !remoteRefs.knownLocal[remOID] {
				return fmt.Errorf("remote ref %s (%s) is missing locally; fetch before pushing", remoteRef, shortSHA(remOID))
			}
		}
		tips = append(tips, pushTip{localRef: localRef, remoteRef: remoteRef, commitOID: oid})
		return nil
	}
	addAllBranches := func() error {
		r, err := e.runGit(ctx, p.prefix, "for-each-ref", "--format=%(refname)", "refs/heads")
		if err != nil || r.Exit != 0 {
			return fmt.Errorf("cannot list local branches")
		}
		for _, ref := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
			if ref == "" {
				continue
			}
			if err := addRef(ref, ref); err != nil {
				return err
			}
		}
		return nil
	}
	addAllTags := func() error {
		r, err := e.runGit(ctx, p.prefix, "for-each-ref", "--format=%(refname)", "refs/tags")
		if err != nil || r.Exit != 0 {
			return fmt.Errorf("cannot list local tags")
		}
		for _, ref := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
			if ref == "" {
				continue
			}
			if err := addRef(ref, ref); err != nil {
				return err
			}
		}
		return nil
	}
	resolveRefspecs := func(specs []string) error {
		for _, rawSpec := range specs {
			spec := strings.TrimPrefix(rawSpec, "+")
			if strings.ContainsAny(spec, "*?[") {
				return fmt.Errorf("cannot resolve wildcard push refspec %s", rawSpec)
			}
			src, dst, hasColon := strings.Cut(spec, ":")
			if hasColon && src == "" {
				continue // deletion refspec
			}
			if src == "" {
				src = "HEAD"
			}
			localRef := src
			if dst == "" {
				if src == "HEAD" {
					sym, err := e.runGit(ctx, p.prefix, "symbolic-ref", "--quiet", "HEAD")
					if err != nil || sym.Exit != 0 || strings.TrimSpace(sym.Stdout) == "" {
						return fmt.Errorf("detached HEAD without explicit refspec target")
					}
					dst = strings.TrimSpace(sym.Stdout)
					localRef = dst
				} else {
					dst = normalizeBranchRef(src)
				}
			} else {
				dst = normalizeBranchRef(dst)
			}
			if err := addRef(localRef, dst); err != nil {
				return err
			}
		}
		return nil
	}

	if p.all || p.branches || p.mirror {
		if err := addAllBranches(); err != nil {
			return nil, err
		}
	}
	if p.tags || p.mirror {
		if err := addAllTags(); err != nil {
			return nil, err
		}
	}
	if len(p.refspecs) > 0 {
		if err := resolveRefspecs(p.refspecs); err != nil {
			return nil, err
		}
		return tips, nil
	}
	if p.all || p.branches || p.tags || p.mirror {
		return tips, nil
	}

	// Plain push without CLI refspecs or --all/--branches/--tags/--mirror:
	// honor remote.<name>.mirror, remote.<name>.push, then push.default.
	if remote != "" {
		mr, err := e.runGit(ctx, p.prefix, "config", "--bool", "--get", "remote."+remote+".mirror")
		if err != nil || (mr.Exit != 0 && mr.Exit != 1) {
			return nil, fmt.Errorf("cannot read remote.%s.mirror", remote)
		}
		if mr.Exit == 0 && strings.TrimSpace(mr.Stdout) == "true" {
			if err := addAllBranches(); err != nil {
				return nil, err
			}
			if err := addAllTags(); err != nil {
				return nil, err
			}
			return tips, nil
		}

		pr, err := e.runGit(ctx, p.prefix, "config", "--get-all", "remote."+remote+".push")
		if err != nil || (pr.Exit != 0 && pr.Exit != 1) {
			return nil, fmt.Errorf("cannot read remote.%s.push", remote)
		}
		if pr.Exit == 0 {
			var cfgSpecs []string
			for _, line := range strings.Split(strings.TrimSpace(pr.Stdout), "\n") {
				if s := strings.TrimSpace(line); s != "" {
					cfgSpecs = append(cfgSpecs, s)
				}
			}
			if len(cfgSpecs) > 0 {
				if err := resolveRefspecs(cfgSpecs); err != nil {
					return nil, err
				}
				return tips, nil
			}
		}
	}

	pdRes, err := e.runGit(ctx, p.prefix, "config", "--get", "push.default")
	if err != nil || (pdRes.Exit != 0 && pdRes.Exit != 1) {
		return nil, fmt.Errorf("cannot read push.default")
	}
	pushDefault := ""
	if pdRes.Exit == 0 {
		pushDefault = strings.TrimSpace(pdRes.Stdout)
	}

	switch pushDefault {
	case "nothing":
		return nil, nil
	case "matching":
		r, err := e.runGit(ctx, p.prefix, "for-each-ref", "--format=%(refname)", "refs/heads")
		if err != nil || r.Exit != 0 {
			return nil, fmt.Errorf("cannot list local branches for matching push")
		}
		for _, ref := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
			if ref == "" {
				continue
			}
			if _, onRemote := remoteRefs.remoteRefOID[ref]; onRemote {
				if err := addRef(ref, ref); err != nil {
					return nil, err
				}
			}
		}
		return tips, nil
	case "current", "upstream", "tracking", "simple", "":
		sym, err := e.runGit(ctx, p.prefix, "symbolic-ref", "--quiet", "HEAD")
		if err != nil || sym.Exit != 0 || strings.TrimSpace(sym.Stdout) == "" {
			return nil, fmt.Errorf("detached HEAD without explicit refspec")
		}
		fullBranch := strings.TrimSpace(sym.Stdout)
		remoteRef := fullBranch
		short := strings.TrimPrefix(fullBranch, "refs/heads/")
		if pushDefault != "current" {
			m, err := e.runGit(ctx, p.prefix, "config", "--get", "branch."+short+".merge")
			if err == nil && m.Exit == 0 && strings.TrimSpace(m.Stdout) != "" {
				remoteRef = normalizeBranchRef(strings.TrimSpace(m.Stdout))
			} else if pushDefault == "upstream" || pushDefault == "tracking" {
				return nil, fmt.Errorf("branch %s has no upstream merge configuration", short)
			}
		}
		if err := addRef(fullBranch, remoteRef); err != nil {
			return nil, err
		}
		return tips, nil
	default:
		return nil, fmt.Errorf("unsupported push.default %q", pushDefault)
	}
}

func normalizeBranchRef(ref string) string {
	if strings.HasPrefix(ref, "refs/") || ref == "HEAD" {
		return ref
	}
	return "refs/heads/" + ref
}

func (e *Engine) enumerateOutgoingCommits(ctx context.Context, prefix []string, tips []pushTip, remoteRefs *remoteRefState) ([]commitNode, error) {
	var stdinLines []string
	seenTip := map[string]bool{}
	for _, t := range tips {
		if !seenTip[t.commitOID] {
			seenTip[t.commitOID] = true
			stdinLines = append(stdinLines, t.commitOID)
		}
	}
	for _, oid := range remoteRefs.knownLocalList {
		stdinLines = append(stdinLines, "^"+oid)
	}

	var res Result
	var err error
	if _, ok := e.Runner.(StdinRunner); ok {
		res, err = e.runGitStdin(ctx, []byte(strings.Join(stdinLines, "\n")+"\n"), prefix, "rev-list", "--parents", "--topo-order", "--stdin")
	} else {
		args := append([]string{"rev-list", "--parents", "--topo-order"}, stdinLines...)
		res, err = e.runGit(ctx, prefix, args...)
	}
	if err != nil || res.Exit != 0 {
		return nil, fmt.Errorf("rev-list failed: %s", firstLine(res.Stderr, 120))
	}

	shallowGrafts := e.readShallowGrafts(ctx, prefix)
	var nodes []commitNode
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if shallowGrafts[fields[0]] {
			return nil, fmt.Errorf("shallow clone boundary at %s prevents full ancestry proof", shortSHA(fields[0]))
		}
		nodes = append(nodes, commitNode{oid: fields[0], parents: fields[1:]})
	}
	return nodes, nil
}

func (e *Engine) readShallowGrafts(ctx context.Context, prefix []string) map[string]bool {
	grafts := map[string]bool{}
	sh, err := e.runGit(ctx, prefix, "rev-parse", "--is-shallow-repository")
	if err != nil || sh.Exit != 0 || strings.TrimSpace(sh.Stdout) != "true" {
		return grafts
	}
	gp, err := e.runGit(ctx, prefix, "rev-parse", "--path-format=absolute", "--git-path", "shallow")
	if err != nil || gp.Exit != 0 {
		return grafts
	}
	raw, err := os.ReadFile(strings.TrimSpace(gp.Stdout))
	if err != nil {
		return grafts
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			grafts[line] = true
		}
	}
	return grafts
}

func anyUpstreamSyncRef(tips []pushTip) bool {
	for _, t := range tips {
		for _, ref := range []string{t.localRef, t.remoteRef} {
			short := strings.TrimPrefix(ref, "refs/heads/")
			if short == "upstream-main" {
				continue
			}
			for _, pfx := range []string{"upstream-sync/", "sync/upstream", "merge/upstream", "upstream/"} {
				if strings.HasPrefix(short, pfx) {
					return true
				}
			}
		}
	}
	return false
}

func (e *Engine) isAncestorOfAny(ctx context.Context, prefix []string, commitOID string, refs []string) bool {
	for _, r := range refs {
		if r == commitOID {
			return true
		}
		res, err := e.runGit(ctx, prefix, "merge-base", "--is-ancestor", commitOID, r)
		if err == nil && res.Exit == 0 {
			return true
		}
	}
	return false
}

func (e *Engine) mergeTouchesProseDocs(ctx context.Context, prefix []string, c commitNode) bool {
	entries, err := e.diffTreeRaw(ctx, prefix, c.parents[0], c.oid)
	if err != nil {
		return false
	}
	for _, ent := range entries {
		if proseguard.IsProseDocPath(ent.newPath) {
			return true
		}
	}
	return false
}

func (e *Engine) diffTreeRaw(ctx context.Context, prefix []string, parentRef, commitOID string) ([]diffTreeEntry, error) {
	res, err := e.runGit(ctx, prefix, "diff", "-M", "-C", "-z", "--raw", "--no-ext-diff", parentRef, commitOID)
	if err != nil || res.Exit != 0 {
		return nil, fmt.Errorf("git diff --raw %s..%s failed: %s", shortSHA(parentRef), shortSHA(commitOID), firstLine(res.Stderr, 120))
	}
	return parseDiffRawZ(res.Stdout), nil
}

func parseDiffRawZ(raw string) []diffTreeEntry {
	tokens := strings.Split(raw, "\x00")
	var out []diffTreeEntry
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if !strings.HasPrefix(tok, ":") {
			continue
		}
		fields := strings.Fields(tok)
		if len(fields) < 5 {
			continue
		}
		status := fields[4]
		if i+1 >= len(tokens) {
			break
		}
		p1 := tokens[i+1]
		i++
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			if i+1 >= len(tokens) {
				break
			}
			p2 := tokens[i+1]
			i++
			out = append(out, diffTreeEntry{status: status, oldPath: p1, newPath: p2})
		} else {
			out = append(out, diffTreeEntry{status: status, oldPath: p1, newPath: p1})
		}
	}
	return out
}

func (e *Engine) diffZeroContextHunks(ctx context.Context, prefix []string, parentRef, commitOID string, ent diffTreeEntry) ([][2]int, error) {
	args := []string{"diff", "-M", "-U0", "--no-ext-diff", "--no-color", parentRef, commitOID, "--"}
	if ent.oldPath != "" && ent.oldPath != ent.newPath {
		args = append(args, ent.oldPath, ent.newPath)
	} else {
		args = append(args, ent.newPath)
	}
	res, err := e.runGit(ctx, prefix, args...)
	if err != nil || res.Exit != 0 {
		return nil, fmt.Errorf("git diff -U0 %s failed: %s", ent.newPath, firstLine(res.Stderr, 120))
	}
	return parseUnifiedZeroHunks(res.Stdout), nil
}

func parseUnifiedZeroHunks(diffOut string) [][2]int {
	var ranges [][2]int
	for _, line := range strings.Split(diffOut, "\n") {
		if !strings.HasPrefix(line, "@@ ") {
			continue
		}
		rest := strings.TrimPrefix(line, "@@ ")
		endHdr := strings.Index(rest, " @@")
		if endHdr < 0 {
			continue
		}
		hdr := rest[:endHdr]
		plusIdx := strings.Index(hdr, "+")
		if plusIdx < 0 {
			continue
		}
		newSpec := strings.Fields(hdr[plusIdx+1:])[0]
		startStr, countStr, hasComma := strings.Cut(newSpec, ",")
		start, err := strconv.Atoi(startStr)
		if err != nil || start < 1 {
			continue
		}
		count := 1
		if hasComma {
			count, err = strconv.Atoi(countStr)
			if err != nil {
				continue
			}
		}
		if count <= 0 {
			continue // deletion-only hunk adds no lines in the new blob
		}
		ranges = append(ranges, [2]int{start, start + count - 1})
	}
	return ranges
}

func (e *Engine) readGitBlob(ctx context.Context, prefix []string, commitOID, repoPath string) ([]byte, error) {
	res, err := e.runGit(ctx, prefix, "cat-file", "-p", commitOID+":"+repoPath)
	if err != nil || res.Exit != 0 {
		return nil, fmt.Errorf("git cat-file %s:%s failed: %s", shortSHA(commitOID), repoPath, firstLine(res.Stderr, 120))
	}
	return []byte(res.Stdout), nil
}

func docKindForPath(p string) string {
	base := path.Base(filepath.ToSlash(p))
	if strings.HasPrefix(base, "plan") {
		return "plan"
	}
	return "doc"
}

func countLFProofLines(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := bytesCountLF(b)
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

func bytesCountLF(b []byte) int {
	n := 0
	for _, c := range b {
		if c == '\n' {
			n++
		}
	}
	return n
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
