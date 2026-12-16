import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import test from "node:test";
import { checkMigrationPrefixes } from "./migration-prefix-check.mjs";
import { checkOrder, registryKeys } from "./migration-order-check.mjs";

// Tree as fork main is at the pin: the lexically last unmapped migration is 999j_.
const unmapped = ["001_init", "99950_issue_view_preference_sidebar_projects", "9999918_skill_version_index", "999j_weekly_run_guard_refusal_action_idx"];
const file = (stem) => `${stem}.up.sql`;
const tree = (mapped) => ({
  upFiles: [...unmapped, ...mapped.map((m) => m.to)].map(file),
  downFiles: [...unmapped, ...mapped.map((m) => m.to)].map((stem) => `${stem}.down.sql`),
  registryKeys: [...unmapped],
});
const good = [
  { from: "618_a", to: "999k_a" },
  { from: "619_b", to: "999l_b" },
];

test("a map after the last unmapped stem, in order, with down files passes", () => {
  assert.deepEqual(checkOrder({ map: good, ...tree(good) }), []);
});

// The numeric suggestion of migration-prefix-check.mjs (max prefix + 1) sorts before 999j_.
test("a stem from the numeric suggestion of migration-prefix-check fails", () => {
  const { nextFree } = checkMigrationPrefixes({ files: [], main: unmapped.map((stem) => `server/migrations/${stem}.up.sql`).filter((p) => /\/\d+_/.test(p)), pulls: [] });
  const map = [{ from: "618_a", to: `${nextFree}_a` }];
  const errors = checkOrder({ map, ...tree(map) });
  assert.equal(errors.length, 1);
  assert.match(errors[0], new RegExp(`${nextFree}_a.*does not sort after 999j_`));
});

test("mapped stems out of upstream order fail", () => {
  const map = [good[1], good[0]];
  assert.match(checkOrder({ map, ...tree(map) }).join("\n"), /out of order/);
});

test("a mapped stem without a down file fails", () => {
  const t = tree(good);
  t.downFiles = t.downFiles.filter((f) => f !== "999l_b.down.sql");
  assert.match(checkOrder({ map: good, ...t }).join("\n"), /999l_b.*no down file/);
});

test("a registry key that names no existing stem fails", () => {
  const t = tree(good);
  t.registryKeys = [...t.registryKeys, "618_a"];
  assert.match(checkOrder({ map: good, ...t }).join("\n"), /618_a.*no existing migration/);
});

// Upstream order is the byte order of the source stems (the upstream runner sorts file names too).
test("source stems in reverse upstream order fail even when the target stems ascend", () => {
  const map = [{ from: "619_b", to: "999k_b" }, { from: "618_a", to: "999l_a" }];
  assert.match(checkOrder({ map, ...tree(map) }).join("\n"), /618_a.*source.*out of upstream order/);
});

test("a duplicate source stem fails", () => {
  const map = [{ from: "618_a", to: "999k_a" }, { from: "618_a", to: "999l_a" }];
  assert.match(checkOrder({ map, ...tree(map) }).join("\n"), /618_a.*source.*out of upstream order/);
});

test("a missing from or to stem fails", () => {
  const map = [{ from: "618_a" }];
  assert.match(checkOrder({ map, ...tree([]) }).join("\n"), /entry 0 needs string from and to/);
});

// CHE-12621: the registry regex missed every `99zzzzNN` key (the digits after the letters broke it),
// so a stale registry key in that family passed.
test("registryKeys reads 99zzzzNN, the last slot 99zzzz99 and the next range 99zzzza0", () => {
  const source = [
    'var a = map[string]string{',
    '\t"99zzzz57_issue_pr_event_pending_index": "idx_a",',
    '\t"99zzzz99_last_two_digit_slot":           "idx_b",',
    '\t"99zzzza0_first_slot_after_the_range":    "idx_c",',
    '\t"999j_weekly_run_guard_refusal_action_idx": "idx_d",',
    '}',
    'var b = []string{',
    '\t"99zzzzz9_last_slot",',
    '}',
  ].join("\n");
  assert.deepEqual(registryKeys(source), [
    "99zzzz57_issue_pr_event_pending_index",
    "99zzzz99_last_two_digit_slot",
    "99zzzza0_first_slot_after_the_range",
    "999j_weekly_run_guard_refusal_action_idx",
    "99zzzzz9_last_slot",
  ]);
});

test("a registry key in the 99zzzz family that names no migration fails", () => {
  const keys = registryKeys('\t"99zzzz99_gone": "idx",\n\t"99zzzza0_gone_too": "idx",\n');
  const errors = checkOrder({ map: [], upFiles: ["001_init.up.sql"], downFiles: [], registryKeys: keys });
  assert.match(errors.join("\n"), /99zzzz99_gone.*no existing migration/);
  assert.match(errors.join("\n"), /99zzzza0_gone_too.*no existing migration/);
});

test("a mapped stem on the slot after the two-digit range sorts after 99zzzz99 and passes", () => {
  const t = { upFiles: ["999j_x.up.sql", "99zzzz99_last.up.sql", "99zzzza0_first.up.sql"], downFiles: ["99zzzza0_first.down.sql"], registryKeys: [] };
  assert.deepEqual(checkOrder({ map: [{ from: "700_a", to: "99zzzza0_first" }], ...t }), []);
});

test("a mapped stem on 99zzzz99 does not sort after a taken 99zzzza0", () => {
  const t = { upFiles: ["99zzzza0_taken.up.sql", "99zzzz99_late.up.sql"], downFiles: ["99zzzz99_late.down.sql"], registryKeys: [] };
  assert.match(checkOrder({ map: [{ from: "700_a", to: "99zzzz99_late" }], ...t }).join("\n"), /99zzzz99_late does not sort after 99zzzza0_taken/);
});

test("a malformed mapped stem or registry key fails", () => {
  for (const bad of ["99zzzz9_short", "99zzzzA1_upper", "99zzzz100_long", "x1_letter_first"]) {
    const t = { upFiles: [`${bad}.up.sql`], downFiles: [`${bad}.down.sql`], registryKeys: [bad] };
    const errors = checkOrder({ map: [{ from: "700_a", to: bad }], ...t }).join("\n");
    assert.match(errors, new RegExp(`${bad}.*malformed`), bad);
  }
});

const v016Expected = [
  ["820_issue_wakeup_pr_conflicts_index", "99zzzza0_issue_wakeup_pr_conflicts_index"],
  ["821_task_usage_hourly_rollup_hour_range", "99zzzza1_task_usage_hourly_rollup_hour_range"],
  ["822_github_pr_open_draft_idx", "99zzzza2_github_pr_open_draft_idx"],
  ["823_github_pr_check_run_incomplete_idx", "99zzzza3_github_pr_check_run_incomplete_idx"],
  ["824_agent_active_name_unique_idx", "99zzzza4_agent_active_name_unique_idx"],
  ["825_agent_drop_name_unique_constraint", "99zzzza5_agent_drop_name_unique_constraint"],
  ["826_agent_name_unique_rollback_idx", "99zzzza6_agent_name_unique_rollback_idx"],
  ["827_cli_login_code_consumed_at", "99zzzza7_cli_login_code_consumed_at"],
  ["828_cli_login_code_challenge_idx", "99zzzza8_cli_login_code_challenge_idx"],
  ["829_cli_login_code_user_idx", "99zzzza9_cli_login_code_user_idx"],
  ["830_cli_login_code_unredeemed_expires_idx", "99zzzzb0_cli_login_code_unredeemed_expires_idx"],
  ["831_cli_login_code_consumed_idx", "99zzzzb1_cli_login_code_consumed_idx"],
].map(([from, to]) => ({ from, to }));

test("v0.16.0 migrations use ordered, registered fork slots", () => {
  const root = new URL("../", import.meta.url);
  const map = JSON.parse(readFileSync(new URL("server/cmd/migrate/renumber-map.json", root), "utf8"));
  const imported = map.filter(({ from }) => /^(82[0-9]|83[01])_/.test(from));
  assert.deepEqual(imported, v016Expected);

  const migrations = readdirSync(new URL("server/migrations/", root));
  const main = readFileSync(new URL("server/cmd/migrate/main.go", root), "utf8");
  assert.deepEqual(checkOrder({
    map,
    upFiles: migrations.filter((name) => name.endsWith(".up.sql")),
    downFiles: migrations.filter((name) => name.endsWith(".down.sql")),
    registryKeys: registryKeys(main),
  }), []);
});
