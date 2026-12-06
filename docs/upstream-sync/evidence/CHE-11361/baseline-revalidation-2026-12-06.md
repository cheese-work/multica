# CHE-11361 baseline revalidation — 2026-12-06

## Outcome

Revalidated the reviewed v0.14.1 sync inputs and recorded the current repository, migration reservation, ruleset, CD, and deployment receipt pins. Baseline work is complete; preparation stays gated until the 207-path ledger is replaced and reviewed. Production admission remains held: this packet does not authorize a CD hold, merge, deployment, release, or tag publication.

## Frozen inputs and range manifests

- Reviewed plan r2: SHA256 `c978dae68e3e4889438cfd9821858f0cde517a34533a960ef5a2334134d94ad6`.
- Audit r1: SHA256 `44f4031dadc49c1f1c7e27db958647625c836800980bb05747c3af4110a66263`.
- Fork `main`: `3d5c2bc8a70441f2b97326355c259bdb2dcd00be` (fetched `origin/main` and revalidated against upstream v0.14.1).
- Upstream v0.14.1: `49e38a0be816eccb2da9fe466aeda74e791cc410`.
- Upstream v0.14.0: `3d2dbf62ad2030b0617ce0db2ba1d88496f94e69`.
- `git merge-tree --write-tree --name-only 3d5c2bc8a70441f2b97326355c259bdb2dcd00be 49e38a0be816eccb2da9fe466aeda74e791cc410` returned 220 conflicts. The original audit ledger had 207 paths (S2 26, S3 44, S4 28, S5 48, S6 61). Current ownership is S2 26, S3 47, S4 28, S5 58, S6 61. All paths appear in A/B/C manifests; 13 added paths are assigned by area.
- A: upstream `B→Q`, with `Q=1420ee9699c4129bd91fbd89fa22d2b2f7c3e8e7`; 55 commits / 724 upstream paths.
- `B=35b54a3742bb51bdf5ffa688655367ec98044862` is the pinned upstream baseline; `V=3d2dbf62ad2030b0617ce0db2ba1d88496f94e69` is v0.14.0.
- B: `Q→V`; 62 commits / 697 upstream paths. Set `UPSTREAM_VERSION=0.14.0` only in B.
- C: `V→U`, with `U=49e38a0be816eccb2da9fe466aeda74e791cc410`; 47 commits / 473 upstream paths. Set `UPSTREAM_VERSION=0.14.1` only in C.
- Preserve ancestry with sequential merge PRs. Recompute affected ranges and decisions if `main` moves.
- The 13 new paths remain within S3 and S5's approved functional areas and add no new product choice or authorization. They do change the frozen path ledger and S3/S5 counts; therefore the 207-path r2 ledger is stale and needs a reviewed revision before S2–S6 preparation starts. This packet records the replacement baseline without editing reviewed plan r2 bytes.

## Migration reservation revalidation

Command path: `gh pr list --repo cheese-work/multica --state open --limit 1000 --json number,url,headRefOid,headRefName,baseRefName,title`, then paginated `gh api --paginate repos/cheese-work/multica/pulls/<number>/files` at each returned head. This refresh found 92 open PRs; each had a head SHA and successful file-list read. The complete per-PR head, files, and migration stems are attached as `open-pr-head-stems-2026-12-06.json`. No recursive-tree fallback was needed. Fork main and these 92 file lists contain no proposed `99zzzz00`–`99zzzz22` stems. The destination remains provisional until each preparation head repeats exact-stem/order checks.

Open reservations include #2203 (`99zzz01`–`99zzz95`), #2309/#2333/#2337 (`99zzz97`), and the other stems listed in the attached inventory. #2326 merged at `c2d8816fe1e736f61207321673cf69d69ea5ad8b`; current main includes its `99zzz98` up/down pair. #2313 merged at `c5c56319cc004bd8c4ae0e4fa0ad45957367710f`; current main includes its `9999977` up/down pair. Neither uses the proposed four-z namespace. The earlier audit’s 23 upstream pairs (756–778), 18 collisions, and five clear source prefixes remain the frozen input; 46 up/down files for all 23 pairs exist at U. Preserve every deployed fork stem and relocate all 23 pairs in original order.

## A/B/C verification selectors and fixtures

Use the plan’s pinned fork CI gates on each exact PR head: `backend-tests`, `frontend`, `backend`, `guard-check / PR guard rules`, and `merge_group` coverage. Preserve fork-sync, changelog/issue/adoption, license/identity/public-fork, generated-SQL, and locale checks. `range-manifests-2026-12-06.json` lists all conflict paths in A (`B..Q`), B (`Q..V`) and C (`V..U`), plus derived Go package and frontend test-file commands for each range. The plan’s browser selectors are `e2e/guest.spec.ts`, `comments.spec.ts`, `comment-agent-routing.spec.ts`, `comment-steering.spec.ts`, `decision-dm-card-renders.spec.ts`, and `docs.spec.ts`; use those whose consumer paths occur in that range. S2 adds `node scripts/migration-order-check.mjs <actual-range-map>` and `bash scripts/migration-parity.sh <exact-PR-base-SHA>` against an exclusively owned disposable PostgreSQL instance. Fixture inputs: clean empty database for fresh install; disposable snapshot at the exact PR base for upgrade; a separate disposable database at the exact candidate for bounded down and restore; and the plan’s isolated rows for migration transforms. Each executor resolves `<actual-range-map>` to that range’s recorded map, pins `<exact-PR-base-SHA>`, and records fixture IDs before execution. No selector was run in S1.

For S2, run `node scripts/migration-order-check.mjs <actual-range-map>` at each exact head and `bash scripts/migration-parity.sh <exact-PR-base-SHA>` only against an exclusively owned disposable PostgreSQL instance. Use isolated fresh-install, upgrade, bounded-down, snapshot/restore, and data-transform fixtures. The parity script drops fixed-name databases. Preserve the historical `server/cmd/migrate/renumber-map.json`; each added range gets a separate map with only its pairs. These execution checks are NOT-RUN in S1. Do not use a shared or production database.

The fork contract ledger remains as frozen in plan r2: preserve OAuth revocation, decisions/budgets/permissions/stage wakeups, fork stop/claim/config-sync, unsent input, trusted fork CI guards, and Multica License plus EE exclusions. Upstream secret encryption, account deletion, and migration 768 constraints require the plan’s real-path negative assertions and disposable fixtures; no production secret, purge, or KMS action is admitted.

## Live governance and deployed receipt

- Parent CHE-11265 metadata read on 2026-12-06 returned no `delivery_stop` key; the first description line is not a Cheese stop. No explicit null stop value was returned.
- GitHub rulesets read: `protect main`, `backend-tests`, and `upstream-main mirror-only` are active. The branch-protection endpoint returned HTTP 403 on the owner-token re-probe, so required checks are derived from the readable active rulesets and the pinned plan, not from that unavailable endpoint.
- CD workflow `360741632` (`CD deploy to C00`) is active. Run `47581525561` completed successfully; its workflow head is `5202883a0b59087de8792323606a443d611cf68b`, while its resolved/deployed candidate is `fb60353c9b660d2b5841d77496b3d5050ac420c7`, digest `sha256:cdf123b0…`. Cutover/readback receipts recorded ledger and rollback floor `99zzz96_decision_wake_deferred_paused`; the 06:44 ICT observer reported 91 samples, quiet events, zero restarts, and matching digests. These are workflow receipts, not a fresh C00 host probe.
- CHE-10580 r7 (`0e852a37b7e40462804b6417d519c799c8003facf71fc5962d3b830cccf498e1`) has plan PASS and Cheese acceptance, excluding production/CD re-enable and row699 risk acceptance. Historical C `d1259d00c4d7104f7dc6861da655aa1cb66bad13` and K `5c7bd257193c2c2aaf4cd394c7e16261c9114849` are not current P0. Its latest 4 Dec handoff says CHE-10699 is blocked and later contracts are unadmitted; that predates the 5 Dec deployment. Before rollout, the production owner reconciles current candidate/floor and CHE-10580's remaining security/recovery and row699 obligations, plus later unadmitted contracts. CHE-9417's other recovery/review children retain their named owners.

## Resource and hold disposition

S1 performed read-only API, Git, and metadata inspection; no build, test, database, device, production secret, or deployment operation was run. X99 disk read: `df -B1 .` reported 25,409,228,800 bytes available (95% used). This is not a 50 GB build admission; no build was attempted. C00 remains deploy-only.

The proposed 72-hour workflow-disable hold is not activated. Dry-run order and expected readbacks: (1) read Cheese's decision bound to r2 SHA, duration and named operator; missing approval means STOP. (2) capture fresh H0/P0, ledger/floor and all nonterminal runs/attempts; expected readback pins the candidate and queue. (3) verify A/B/C preparations, selectors, resources, abort owner and 48h/72h wakeups; any missing item means STOP. (4) named operator disables workflow `360741632`; expected state is `disabled_manually`. (5) enumerate runs/attempts again; expected result is empty of nonterminal work for the quiet window. (6) re-read delivery_stop, rules, workflow and receipts immediately before any separately gated merge; drift or missing proof means STOP. (7) before deadline, only the named operator follows separately authorized abort/normal-end; expected readback records disposition. This was a dry run; no hold action occurred. Expiry or failed abort does not auto-enable CD. The full procedure is plan r2 § “Concrete CD hold”.

## Evidence and remaining gates

Observed PASS: source hashes and pins; 220 conflict paths with complete range/owner coverage; 92-PR inventory with all head and file reads; active rulesets/CD and successful workflow receipt. Parent metadata had no `delivery_stop` key and its first description line had no Cheese stop marker.

NOT-RUN: builds, all test suites, disposable PostgreSQL parity/restore, new exact-head checks/reviews, live C00 host probe, X99 build admission, CD hold activation, production-owner rollout admission, and final Cheese review. No merge, deployment, release, tag, or production action occurred.

Evidence retention: this report, range manifest, raw PR inventory, and the exact plan r2 and audit r1 attachments. Preserve plan and audit hashes above; do not edit those reviewed bytes. Next: the parent coordinator updates the stale conflict ledger in a new plan revision and obtains review before promoting S2–S6; re-read `delivery_stop` before promotion.
