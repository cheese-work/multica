import argparse
import datetime
import json
import os
import re
import subprocess
import sys


QUEUE_REF_PREFIX = "refs/heads/gh-readonly-queue/"
QUEUE_REF_IDLE = datetime.timedelta(hours=1)
REBUILDABLE_PREFIXES = ("buildkit-blob-", "index-")


def parse_time(value):
    return datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))


def plan_deletions(
    caches,
    default_ref="refs/heads/main",
    target=9_000_000_000,
    limit=10_000_000_000,
    now=None,
):
    now = now or datetime.datetime.now(datetime.timezone.utc)
    newest = {}
    deleted = []
    for cache in sorted(caches, key=lambda entry: (entry["created_at"], entry["id"]), reverse=True):
        # A merge-queue ref is deleted once its entry merges, so nothing can restore this
        # entry again. Wait an hour so a run still using it is not disturbed.
        if cache["ref"].startswith(QUEUE_REF_PREFIX) and now - parse_time(
            cache["last_accessed_at"]
        ) > QUEUE_REF_IDLE:
            deleted.append(cache["id"])
            continue
        family = cache["key"]
        managed = family.startswith(
            ("turbo-", "go-build-race-", "release-go-", "golangci-lint.cache-", "go-job-", "index-")
        )
        if managed:
            if family.startswith("index-"):
                family = re.sub(r"#\d+$", "", family)
            else:
                family = family.split("-refs/", 1)[0]
                family = re.sub(r"-(?:[a-f0-9]{40}|[a-f0-9]{64})$", "", family)
        group = (cache["ref"], family, None if managed else cache.get("version"))
        if group in newest:
            deleted.append(cache["id"])
        else:
            newest[group] = cache
    # BuildKit layer blobs and indexes are rebuilt by the next web build, so a main entry is
    # never protected: LRU deletes the oldest blobs first, keeping default-branch index
    # manifests until last so surviving blobs remain reachable (CHE-9063, CHE-11959).
    protected = {
        cache["id"]
        for cache in newest.values()
        if cache["ref"] == default_ref and not cache["key"].startswith(REBUILDABLE_PREFIXES)
    }
    required = sum(cache["size_in_bytes"] for cache in newest.values() if cache["id"] in protected)
    if required > limit:
        raise ValueError(
            f"Required default-branch caches need {required} bytes; free limit is {limit} bytes. Stop; no paid storage."
        )
    remaining = list(newest.values())
    size = sum(cache["size_in_bytes"] for cache in remaining)
    for cache in sorted(
        remaining,
        key=lambda entry: (
            entry["ref"] == default_ref and entry["key"].startswith("index-"),
            entry["last_accessed_at"],
            entry["id"],
        ),
    ):
        if size <= max(target, required):
            break
        if cache["id"] not in protected:
            deleted.append(cache["id"])
            size -= cache["size_in_bytes"]
    return sorted(deleted)


def api(endpoint):
    return json.loads(subprocess.check_output(["gh", "api", endpoint], text=True))


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--repo", default=os.environ.get("GITHUB_REPOSITORY"))
    parser.add_argument("--dry-run", action="store_true")
    arguments = parser.parse_args()
    if not arguments.repo or not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", arguments.repo):
        parser.error("--repo must name owner/repository")
    repository = arguments.repo
    default_ref = "refs/heads/" + api(f"repos/{repository}")["default_branch"]
    caches = []
    page = 1
    while True:
        batch = api(f"repos/{repository}/actions/caches?per_page=100&page={page}")["actions_caches"]
        caches.extend(batch)
        if len(batch) < 100:
            break
        page += 1
    deletions = plan_deletions(caches, default_ref)
    deleted_bytes = sum(cache["size_in_bytes"] for cache in caches if cache["id"] in deletions)
    print(
        json.dumps(
            {
                "repository": repository,
                "dry_run": arguments.dry_run,
                "before_bytes": sum(cache["size_in_bytes"] for cache in caches),
                "delete_ids": deletions,
                "delete_bytes": deleted_bytes,
                "projected_bytes": sum(cache["size_in_bytes"] for cache in caches) - deleted_bytes,
            }
        )
    )
    if not arguments.dry_run:
        for identifier in deletions:
            try:
                subprocess.run(
                    ["gh", "cache", "delete", str(identifier), "--repo", repository],
                    check=True,
                    capture_output=True,
                    text=True,
                )
            except subprocess.CalledProcessError as error:
                if not re.search(
                    r"\bHTTP 404\b|Could not find a cache matching\b", error.stderr or ""
                ):
                    raise
                print(f"Cache {identifier} is already absent; continuing.", file=sys.stderr)
        print(json.dumps(api(f"repos/{repository}/actions/cache/usage")))


if __name__ == "__main__":
    main()
