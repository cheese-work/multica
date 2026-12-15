package broker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// WriteShim writes a `git` wrapper into dir and returns its path. `git push`
// becomes `multica git push`; every other command runs the real git. A push
// that dodges the wrapper (`git -c x=y push`) reaches real git with no
// credential and fails; the wrapper is a convenience, not the control.
func WriteShim(dir, realGit, multica string) (string, error) {
	for _, p := range []string{realGit, multica} {
		if !filepath.IsAbs(p) || strings.ContainsAny(p, "'\n") {
			return "", fmt.Errorf("broker shim: %q is not a plain absolute path", p)
		}
	}
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = push ]; then exec '%s' git \"$@\"; fi\nexec '%s' \"$@\"\n", multica, realGit)
	path := filepath.Join(dir, "git")
	return path, os.WriteFile(path, []byte(script), 0o755)
}

// WriteGHShim writes a `gh` wrapper into dir and returns its path. Each call
// asks `multica git read-token` for the run's read token, which the broker
// replaces when it is close to expiry (revoking the old one), and runs the real
// gh with only that token, set in gh's environment and never written to disk. With no token gh does not run: it never falls back to an ambient
// credential.
//
// The read token cannot write, so `gh pr create|edit|ready [--undo]|comment|close|merge` never reach
// real gh: the wrapper runs `multica git pr --gh-args -- ...`, which sends the
// same operation through the broker's own-PR path (or refuses it with the exact
// `multica git pr <op>` command to use). Other gh calls are unchanged.
func WriteGHShim(dir, realGH, multica string) (string, error) {
	for _, p := range []string{realGH, multica} {
		if !filepath.IsAbs(p) || strings.ContainsAny(p, "'\n") {
			return "", fmt.Errorf("broker shim: %q is not a plain absolute path", p)
		}
	}
	script := fmt.Sprintf("#!/bin/sh\nunset GH_TOKEN GITHUB_TOKEN GH_ENTERPRISE_TOKEN GITHUB_ENTERPRISE_TOKEN\n"+
		"case \"$1\" in\n  --version|version|--help|-h|help)\n    exec '%s' \"$@\"\n    ;;\nesac\n"+
		"n=0\nskip=0\nfor a in \"$@\"; do\n  if [ $skip = 1 ]; then skip=0; continue; fi\n  case \"$a\" in\n    --) break ;;\n    -R|--repo|--hostname) skip=1 ;;\n    -*) ;;\n    *) n=$((n+1)); if [ $n = 1 ]; then first=$a; else second=$a; break; fi ;;\n  esac\ndone\n"+
		"case \"$first $second\" in\n  'pr create'|'pr edit'|'pr ready'|'pr comment'|'pr close'|'pr merge')\n    exec '%s' git pr --gh-args -- \"$@\"\n    ;;\nesac\n"+
		"t=$('%s' git read-token --gh-args -- \"$@\") || exit 1\n[ -n \"$t\" ] || exit 1\n"+
		"GH_TOKEN=$t\nexport GH_TOKEN\nexec '%s' \"$@\"\n", realGH, multica, multica, realGH)
	path := filepath.Join(dir, "gh")
	return path, os.WriteFile(path, []byte(script), 0o755)
}

// InstallShims writes the `git` wrapper and, when available, the `gh` wrapper
// a restricted run puts first on its PATH. Call it once during sandbox setup,
// then prepend dir
// to PATH. Neither wrapper holds a credential: git push goes through the
// broker, and gh gets its token from the broker per call.
func InstallShims(dir, realGit, realGH, multica string) error {
	if _, err := WriteShim(dir, realGit, multica); err != nil {
		return err
	}
	if realGH != "" {
		_, err := WriteGHShim(dir, realGH, multica)
		return err
	}
	return nil
}
