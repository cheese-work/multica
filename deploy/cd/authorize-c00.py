#!/usr/bin/env python3
"""Deploy and lift entry gate for cd-deploy.yml (CHE-4495, CHE-4582, CHE-9878).

Who may deploy or lift on C00: the repository owner (OWNER) plus EXTRA_AUTHORIZERS
(comma separated; the repository variable C00_DEPLOY_AUTHORIZERS). The owner is
hard-coded so an empty or edited variable can never lock the owner out or widen
the owner's own rights.

CHE-11371: EXTRA_AUTHORIZERS applies to `workflow_dispatch` only. A merge is a
deploy authorization only when the owner merged it, so a bot merge into `main`
builds and stops; it never deploys on its own.

CHE-9878 (C-10): durable suspension state lives on the C00 host
(`$C00_STATE_DIR/deploy-marker`), read and written by C00 runner jobs rather
than derived from GitHub Actions run history here.

- workflow_dispatch with `lift_decision`: both actor and triggering_actor must
  be allowlisted non-bot logins on `refs/heads/main` (attempt 1), `lift_decision`
  must match `<ISSUE-KEY>:<comment-uuid>`, and no deploy inputs may be combined
  with it. Outputs `authorized=false` so the deploy chain stays skipped while
  the lift steps in the `rollback` job run on C00.
- workflow_dispatch (deploy): the triggering actor must be allowed, otherwise
  exit 1 before any C00 step. Outputs `authorized=true` and `candidate_sha`.
- schedule (and `schedule_backup=true` from `github-actions[bot]`, CHE-5353):
  the merger of the pull request whose merge commit is HEAD_SHA must be the
  owner; anything else outputs `authorized=false` (no error). C00 suspension is
  checked under the C00 lock by `deploy/cd/deploy-marker.py`.

Outputs go to $GITHUB_OUTPUT. `gh` and its token come from the environment.
"""
import json
import os
import re
import subprocess
import sys

OWNER = "congvc-dev"
ROBOT = "github-actions[bot]"
DECISION_RE = re.compile(
    r"^([A-Z][A-Z0-9]+-[1-9][0-9]*):([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\Z"
)
DEPLOY_PATH_INPUTS = (
    "INPUT_MANIFEST_PATH",
    "INPUT_BASELINE_TUPLE_PATH",
    "INPUT_EVENT_PATH",
    "INPUT_CHECKS_PATH",
    "INPUT_PROVENANCE_PATH",
)


def gh_api(path):
    result = subprocess.run(["gh", "api", path], capture_output=True, text=True)
    if result.returncode:
        print(f"::error::GitHub API read failed ({path}): {result.stderr.strip()}", file=sys.stderr)
        sys.exit(1)
    return json.loads(result.stdout)


def allowed_logins():
    extra = [name.strip() for name in os.environ.get("EXTRA_AUTHORIZERS", "").split(",")]
    return {OWNER, *[name for name in extra if name]}


def write_outputs(authorized, candidate_sha=""):
    with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as out:
        out.write(f"authorized={'true' if authorized else 'false'}\ncandidate_sha={candidate_sha}\n")


def merger_of(repo, sha):
    """Login that merged the pull request whose merge commit on `main` is `sha`, or None."""
    for listed in gh_api(f"repos/{repo}/commits/{sha}/pulls"):
        if listed.get("merge_commit_sha") != sha or not listed.get("number"):
            continue
        pr = gh_api(f"repos/{repo}/pulls/{listed['number']}")
        if pr.get("merged_at") and pr.get("merge_commit_sha") == sha and pr.get("base", {}).get("ref") == "main":
            return (pr.get("merged_by") or {}).get("login") or None
    return None


def authorize_lift(event, allowed):
    lift_decision = os.environ.get("INPUT_LIFT_DECISION", "").strip()
    if event != "workflow_dispatch":
        print("::error::lift_decision is valid only on workflow_dispatch", file=sys.stderr)
        sys.exit(1)
    if os.environ.get("GITHUB_REF", "refs/heads/main") != "refs/heads/main":
        print("::error::lift runs only on refs/heads/main", file=sys.stderr)
        sys.exit(1)
    if os.environ.get("GITHUB_RUN_ATTEMPT", "1") != "1":
        print("::error::a lift cannot be rerun; dispatch a fresh lift (attempt must be 1)", file=sys.stderr)
        sys.exit(1)
    if (
        os.environ.get("INPUT_SCHEDULE_BACKUP", "") != ""
        or os.environ.get("INPUT_CANDIDATE_SHA", "") != ""
        or any(os.environ.get(k, "") != "" for k in DEPLOY_PATH_INPUTS)
    ):
        print("::error::lift_decision cannot be combined with deploy or schedule_backup inputs", file=sys.stderr)
        sys.exit(1)
    if not DECISION_RE.fullmatch(lift_decision):
        print("::error::lift_decision must be '<ISSUE-KEY>:<comment-uuid>'", file=sys.stderr)
        sys.exit(1)
    triggering = os.environ.get("TRIGGERING_ACTOR", "")
    actor = os.environ.get("ACTOR", "") or triggering
    allowed_lower = {login.lower() for login in allowed}
    for login in (actor, triggering):
        if not login or login.lower().endswith("[bot]") or login.lower() not in allowed_lower:
            print(
                f"::error::lift dispatch by '{login}' refused; only allowlisted human logins may lift C00 suspension",
                file=sys.stderr,
            )
            sys.exit(1)
    print(f"C00 lift dispatch by '{triggering}' admitted for decision {lift_decision}.")
    write_outputs(False, "")


def main():
    if sys.argv[1:]:
        sys.exit(f"usage: authorize-c00.py; got {' '.join(sys.argv[1:])}")
    event = os.environ["EVENT_NAME"]
    allowed = allowed_logins()

    if os.environ.get("INPUT_LIFT_DECISION", "").strip() != "":
        authorize_lift(event, allowed)
        return

    actor = os.environ.get("TRIGGERING_ACTOR", "")
    backup = event == "workflow_dispatch" and os.environ.get("INPUT_SCHEDULE_BACKUP", "") != ""
    if backup and actor != ROBOT:
        print(f"::error::backup dispatch by '{actor}' refused; only {ROBOT} may send schedule_backup", file=sys.stderr)
        sys.exit(1)

    if event == "workflow_dispatch" and not backup:
        if actor not in allowed:
            print(
                f"::error::dispatch by '{actor}' refused; only {', '.join(sorted(allowed))} may deploy to C00",
                file=sys.stderr,
            )
            sys.exit(1)
        write_outputs(True, os.environ.get("INPUT_CANDIDATE_SHA", ""))
        return

    repo, sha = os.environ["GITHUB_REPOSITORY"], os.environ["HEAD_SHA"]
    merger = merger_of(repo, sha)
    if merger != OWNER:
        print(
            f"::notice title=C00 auto-deploy::{sha} merged by '{merger or 'nobody found'}'; "
            "built, not deployed. The owner may dispatch it."
        )
        write_outputs(False)
        return
    write_outputs(True, sha)


if __name__ == "__main__":
    main()
