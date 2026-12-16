import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";

import {
  buildDaily,
  checkAgentFacing,
  daily,
  dueDateICT,
  cliDiff,
  diffFromFiles,
  isUpstreamSyncPr,
  lastAdoption,
  main,
  multicaExecutable,
  newCliFlags,
  parseAdoptionMode,
  parseAdoptionSpec,
  parseAgentFacing,
  parseUpstreamChecklist,
  reconcileSupersededDeployIssues,
  touchesAgentSurface,
  withAdoptionLock,
} from "./agent-adoption.mjs";

const template = readFileSync(new URL("../.github/PULL_REQUEST_TEMPLATE.md", import.meta.url), "utf8");

// PR template field (CHE-2794 carry-over).
test("the template carries an unfilled Agent-facing field and an Adoption item line", () => {
  assert.match(template, /^Agent-facing: yes \| no$/m);
  assert.match(template, /^Adoption item:/m);
  assert.equal(parseAgentFacing(template).agentFacing, null, "the placeholder counts as missing");
});

test("parseAgentFacing reads the answer and the adoption item, ignoring comments and fences", () => {
  assert.deepEqual(parseAgentFacing("Agent-facing: yes\nAdoption item: use --property on issue create"), {
    agentFacing: "yes",
    adoptionItem: "use --property on issue create",
  });
  assert.deepEqual(parseAgentFacing("Agent-facing: No\nAdoption item:"), { agentFacing: "no", adoptionItem: null });
  assert.equal(parseAgentFacing("<!--\nAgent-facing: yes\n-->").agentFacing, null);
  assert.equal(parseAgentFacing("```\nAgent-facing: yes\n```").agentFacing, null);
  assert.equal(parseAgentFacing("Agent-facing: maybe").agentFacing, null);
  assert.equal(parseAgentFacing(undefined).agentFacing, null);
});

test("touchesAgentSurface matches CLI commands, the daemon and the agent brief, not tests or docs", () => {
  for (const path of [
    "server/cmd/multica/cmd_issue.go",
    "server/internal/daemon/daemon.go",
    "server/internal/handler/agent_decision_brief.go",
    "server/internal/handler/agent.go",
    "server/internal/issueworkflow/issueworkflow.go",
  ]) assert.equal(touchesAgentSurface([path]), true, path);
  for (const path of [
    "server/cmd/multica/cmd_issue_test.go",
    "server/internal/issueworkflow/rules_test.go",
    "apps/web/page.tsx",
    "README.md",
  ]) assert.equal(touchesAgentSurface([path]), false, path);
});

test("checkAgentFacing requires the field only when the PR touches an agent surface", () => {
  const cli = ["server/cmd/multica/cmd_issue.go"];
  assert.match(checkAgentFacing("no field here", cli)[0], /Agent-facing/);
  assert.deepEqual(checkAgentFacing("Agent-facing: no", cli), []);
  assert.match(checkAgentFacing("Agent-facing: yes", cli)[0], /Adoption item/);
  assert.deepEqual(checkAgentFacing("Agent-facing: yes\nAdoption item: add --x\nAdoption mode: none: no agent reads it", cli), []);
  assert.deepEqual(checkAgentFacing("no field here", ["apps/web/page.tsx"]), []);
});

// CHE-10447 (CHE-7712 S1): a yes PR states how agents get the new path.
const cliPaths = ["server/cmd/multica/cmd_issue.go", "scripts/agent-adoption.test.mjs"];
const yes = (...lines) => ["Agent-facing: yes", "Adoption item: use --x", ...lines].join("\n");
const RERUN = "Edit the PR body, then re-run this failed job (it reads the live body), or push.";
const cobraFixtures = {
  "server/cmd/multica/main.go": `rootCmd = &cobra.Command{Use: "multica"}; rootCmd.AddCommand(issueCmd)`,
  "server/cmd/multica/cmd_issue.go": `issueCmd = &cobra.Command{Use: "issue"}; issueCmd.AddCommand(issueLabelCmd, issueListCmd, issueCreateCmd)`,
  "server/cmd/multica/cmd_issue_label.go": `issueLabelCmd = &cobra.Command{Use: "label"}; issueListCmd = &cobra.Command{Use: "list"}; issueCreateCmd = &cobra.Command{Use: "create"}`,
};

test("a yes PR without an Adoption mode line fails and names the line", () => {
  const [error, ...rest] = checkAgentFacing(yes(), cliPaths);
  assert.equal(rest.length, 0);
  assert.match(error, /Adoption mode:/);
  assert.ok(error.endsWith(RERUN), error);
});

test("each of the four modes passes when its required parts are there", () => {
  for (const body of [
    yes("Adoption mode: default", "Adoption proof: scripts/agent-adoption.test.mjs"),
    yes("Adoption mode: refuse", "Adoption proof: `scripts/agent-adoption.test.mjs`"),
    yes("Adoption mode: none: only the daemon logs change"),
    yes("Adoption mode: instruction: multica-cheese-work-issue — the product cannot know the issue type"),
  ]) assert.deepEqual(checkAgentFacing(body, cliPaths), [], body);
});

test("a mode that lacks a required part fails", () => {
  for (const [mode, expect] of [
    ["default", /Adoption proof:/],
    ["refuse", /Adoption proof:/],
    ["none:", /`none: <reason>`/],
    ["none:   ", /`none: <reason>`/],
    ["instruction: multica-cheese-work-issue", /`instruction: <skill name> — <why/],
    ["instruction: multica-cheese-work-issue — ", /`instruction: <skill name> — <why/],
    ["instruction: ~/private/skill.md — no default possible", /skill by its name/],
    ["sometimes", /Adoption mode:/],
    ["<default | refuse | none: <reason> | instruction: <skill> — <why>>", /Adoption mode:/],
  ]) {
    const errors = checkAgentFacing(yes(`Adoption mode: ${mode}`), cliPaths);
    assert.equal(errors.length, 1, mode);
    assert.match(errors[0], expect, mode);
    assert.ok(errors[0].endsWith(RERUN), errors[0]);
  }
});

test("default or refuse with a proof path outside the changed files fails", () => {
  for (const mode of ["default", "refuse"]) {
    const [error] = checkAgentFacing(yes(`Adoption mode: ${mode}`, "Adoption proof: scripts/other.test.mjs"), cliPaths);
    assert.match(error, /scripts\/other\.test\.mjs/);
    assert.match(error, /changed files/);
  }
});

test("a mode inside an HTML comment or a code fence does not count", () => {
  const hidden = [
    yes("<!-- Adoption mode: none: x -->"),
    yes("```", "Adoption mode: none: x", "```"),
    yes("<!--", "Adoption mode: default", "Adoption proof: scripts/agent-adoption.test.mjs", "-->"),
  ];
  for (const body of hidden) assert.match(checkAgentFacing(body, cliPaths)[0], /Adoption mode:/, body);
  assert.match(checkAgentFacing(yes("Adoption mode: default", "<!-- Adoption proof: scripts/agent-adoption.test.mjs -->"), cliPaths)[0], /Adoption proof:/);
});

test("two Adoption mode lines fail: a PR carries one", () => {
  assert.match(checkAgentFacing(yes("Adoption mode: none: a", "Adoption mode: none: b"), cliPaths)[0], /one `Adoption mode:`/);
});

test("Agent-facing: no and a PR with no field on a non-agent-surface path need no mode", () => {
  assert.deepEqual(checkAgentFacing("Agent-facing: no", cliPaths), []);
  assert.deepEqual(checkAgentFacing("Agent-facing: no", ["apps/web/page.tsx"]), []);
  assert.deepEqual(checkAgentFacing("no field here", ["apps/web/page.tsx"]), []);
});

test("an explicit yes PR needs a valid mode on any path, not only on agent-surface paths", () => {
  for (const paths of [["apps/web/page.tsx"], ["scripts/agent-adoption.mjs"], ["scripts/agent-adoption.test.mjs"]]) {
    const [error, ...rest] = checkAgentFacing("Agent-facing: yes", paths);
    assert.equal(rest.length, 0);
    assert.match(error, /Adoption mode:/);
    assert.ok(error.endsWith(RERUN), error);
    assert.deepEqual(checkAgentFacing(yes("Adoption mode: none: web copy only"), paths), []);
    assert.deepEqual(checkAgentFacing(yes("Adoption mode: refuse", "Adoption proof: scripts/agent-adoption.test.mjs"), [...paths, "scripts/agent-adoption.test.mjs"]), []);
    assert.match(checkAgentFacing(yes("Adoption mode: refuse", "Adoption proof: scripts/agent-adoption.test.mjs"), paths.filter((p) => !p.endsWith("test.mjs")))[0] ?? "", /changed files/);
  }
});

test("parseAdoptionMode reads the mode, its reason and its proof", () => {
  assert.deepEqual(parseAdoptionMode(yes("Adoption mode: refuse", "Adoption proof: a.test.mjs")), { mode: "refuse", proof: "a.test.mjs", count: 1 });
  assert.deepEqual(parseAdoptionMode(yes("Adoption mode: none: why")), { mode: "none: why", proof: null, count: 1 });
  assert.deepEqual(parseAdoptionMode("Agent-facing: no"), { mode: null, proof: null, count: 0 });
});

test("the template carries unfilled Adoption mode and proof lines, a public-repo note, and AGENTS.md states the rule", () => {
  assert.match(template, /^Adoption mode:\s*$/m);
  assert.match(template, /^Adoption proof:\s*$/m);
  assert.match(template, /repo is public[^]*skill by its name/i);
  assert.deepEqual(parseAdoptionMode(template), { mode: null, proof: null, count: 0 });
  const agents = readFileSync(new URL("../AGENTS.md", import.meta.url), "utf8");
  assert.match(agents, /Adoption mode:/);
});

test("newCliFlags lists added flags with their derived command path", () => {
  const diff = [
    "+++ b/server/cmd/multica/main.go",
    '+\trootCmd.PersistentFlags().String("profile", "", "x")',
    "+++ b/server/cmd/multica/cmd_issue_label.go",
    '+\t\tissueLabelCmd.Flags().Bool("full-id", false, "x")',
    '+\tissueListCmd.Flags().Bool("resolved", false, "x")',
    '-\tissueListCmd.Flags().String("old", "", "removed")',
    '+\t\tissueLabelCmd.Flags().StringVar(&out, "output", "table", "x")',
  ].join("\n");
  assert.deepEqual(newCliFlags(diff, cobraFixtures), [
    { command: "", flag: "profile" },
    { command: "issue label", flag: "full-id" },
    { command: "issue list", flag: "resolved" },
    { command: "issue label", flag: "output" },
  ]);
});

test("newCliFlags ignores real #2244 and #2363 accessor reads without resolving receivers", () => {
  const pr2244 = [
    "+++ b/server/cmd/multica/cmd_github_pr_signers.go",
    '+\trepo, _ := cmd.Flags().GetString("repo")',
    '+\tpr, _ := cmd.Flags().GetInt("pr")',
    '+\thead, _ := cmd.Flags().GetString("head")',
    '+\tissue, _ := cmd.Flags().GetString("issue")',
    '+\tif output, _ := cmd.Flags().GetString("output"); output == "json" {',
  ].join("\n");
  const pr2363 = [
    "+++ b/server/cmd/multica/cmd_decision.go",
    '+\tbyDecision, _ := command.Flags().GetString("by-decision")',
    '+\treason, _ := command.Flags().GetString("reason")',
    '+\tif scopeKey, _ := command.Flags().GetString("scope-key"); scopeKey != "" {',
  ].join("\n");
  assert.deepEqual(newCliFlags(pr2244, {}), []);
  assert.deepEqual(newCliFlags(pr2363, {}), []);
});

test("newCliFlags resolves generic receivers from Cobra Use and AddCommand source", () => {
  const diff = [
    "+++ b/server/cmd/multica/cmd_github_pr_signers.go",
    '+\tgithubPRSignersCmd.Flags().String("repo", "", "x")',
    "+++ b/server/cmd/multica/cmd_decision.go",
    '+\tdecisionRequestCmd.Flags().String("scope-key", "", "x")',
  ].join("\n");
  const source = {
    "server/cmd/multica/root.go": `rootCmd = &cobra.Command{Use: "multica"}; rootCmd.AddCommand(githubCmd, decisionCmd)`,
    "server/cmd/multica/cmd_github.go": `githubCmd = &cobra.Command{Use: "github"}; githubCmd.AddCommand(githubPRSignersCmd)`,
    "server/cmd/multica/cmd_github_pr_signers.go": `githubPRSignersCmd = &cobra.Command{Use: "pr-signers"}; func init() { githubPRSignersCmd.Flags().String("repo", "", "x") }`,
    "server/cmd/multica/cmd_decision.go": `decisionCmd = &cobra.Command{Use: "decision"}; decisionCmd.AddCommand(decisionRequestCmd); decisionRequestCmd = &cobra.Command{Use: "request"}; func init() { decisionRequestCmd.Flags().String("scope-key", "", "x") }`,
  };
  assert.deepEqual(newCliFlags(diff, source), [
    { command: "github pr-signers", flag: "repo" },
    { command: "decision request", flag: "scope-key" },
  ]);
});

test("newCliFlags expands a literal Cobra registration loop to each command path", () => {
  const source = {
    ...cobraFixtures,
    "server/cmd/multica/cmd_issue.go": `${cobraFixtures["server/cmd/multica/cmd_issue.go"]}; for _, command := range []*cobra.Command{issueLabelCmd, issueListCmd, issueCreateCmd} { command.Flags().String("shared", "", "x") }`,
  };
  assert.deepEqual(newCliFlags('+\tcommand.Flags().String("shared", "", "x")', source), [
    { command: "issue label", flag: "shared" },
    { command: "issue list", flag: "shared" },
    { command: "issue create", flag: "shared" },
  ]);
});

test("newCliFlags resolves decision commands added through their shared command loop", () => {
  const source = {
    "server/cmd/multica/main.go": `var rootCmd = &cobra.Command{Use: "multica"}; rootCmd.AddCommand(decisionCmd)`,
    "server/cmd/multica/cmd_decision.go": `
      var decisionCmd = &cobra.Command{Use: "decision"}
      var decisionRequestCmd = &cobra.Command{Use: "request"}
      var decisionSupersedeCmd = &cobra.Command{Use: "supersede <open-id>"}
      for _, command := range []*cobra.Command{decisionRequestCmd, decisionSupersedeCmd} {
        command.Flags().String("output", "json", "x")
        decisionCmd.AddCommand(command)
      }`,
  };
  assert.deepEqual(newCliFlags('+\tdecisionSupersedeCmd.Flags().String("reason", "", "x")', source), [
    { command: "decision supersede", flag: "reason" },
  ]);
});

test("newCliFlags extracts the documented pflag signatures and ignores accessors and mutators", () => {
  const diff = [
    '+\tissueListCmd.Flags().StringP("name", "n", "", "x")',
    '+\tissueListCmd.Flags().BoolVar(&enabled, "enabled", false, "x")',
    '+\tissueListCmd.Flags().IntVarP(&count, "count", "c", 0, "x")',
    '+\tissueListCmd.Flags().StringSliceVar(&values, "values", nil, "x")',
    '+\tissueListCmd.Flags().StringSliceVarP(&values, "more-values", "m", nil, "x")',
    '+\tissueListCmd.Flags().GetBool("read")',
    '+\tissueListCmd.Flags().GetStringSlice("read-many")',
    '+\tissueListCmd.Flags().Changed("changed")',
    '+\tissueListCmd.Flags().Lookup("lookup")',
    '+\tissueListCmd.Flags().Set("set", "value")',
  ].join("\n");
  assert.deepEqual(newCliFlags(diff, cobraFixtures), [
    { command: "issue list", flag: "name" },
    { command: "issue list", flag: "enabled" },
    { command: "issue list", flag: "count" },
    { command: "issue list", flag: "values" },
    { command: "issue list", flag: "more-values" },
  ]);
});

test("newCliFlags supports Int64/Int32/Duration/Float64/Uint pflags, rejects exotic pflag registrations, and includes StringArray Var forms", () => {
  assert.throws(
    () => newCliFlags('+\tissueListCmd.Flags().BytesHex("raw", nil, "x")', cobraFixtures),
    /unsupported pflag construction BytesHex in /,
  );
  const numericDiff = [
    '+\tissueListCmd.Flags().Int64("expected-revision", 0, "x")',
    '+\tissueListCmd.Flags().Int32("page-size", 0, "x")',
    '+\tissueListCmd.Flags().Duration("wait", 0, "x")',
    '+\tissueListCmd.Flags().DurationVar(&waitDur, "timeout", 0, "x")',
    '+\tissueListCmd.Flags().Float64("ratio", 0, "x")',
    '+\tissueListCmd.Flags().Uint("retries", 0, "x")',
    '+\tissueListCmd.Flags().StringArrayVar(&values, "tags", nil, "x")',
  ].join("\n");
  assert.deepEqual(newCliFlags(numericDiff, cobraFixtures), [
    { command: "issue list", flag: "expected-revision" },
    { command: "issue list", flag: "page-size" },
    { command: "issue list", flag: "wait" },
    { command: "issue list", flag: "timeout" },
    { command: "issue list", flag: "ratio" },
    { command: "issue list", flag: "retries" },
    { command: "issue list", flag: "tags" },
  ]);
});

test("newCliFlags resolves constructor-returned Cobra commands and keeps per-file command loops isolated", () => {
  const source = {
    "server/cmd/multica/main.go": `var rootCmd = &cobra.Command{Use: "multica"}\nfunc init() { rootCmd.AddCommand(issueCmd, newWakeupDefinitionCommand()) }`,
    "server/cmd/multica/cmd_issue.go": `var issueCmd = &cobra.Command{Use: "issue"}\nvar issueTimelineCmd = &cobra.Command{Use: "actual-timeline"}\nfunc init() {\n  for _, cmd := range []*cobra.Command{issueTimelineCmd} { cmd.Flags().String("request-file", "", "x") }\n  issueCmd.AddCommand(issueTimelineCmd)\n}`,
    "server/cmd/multica/cmd_wakeup_definition.go": `func newWakeupDefinitionCommand() *cobra.Command {\n  root := &cobra.Command{Use: "wakeup-definition"}\n  update := &cobra.Command{Use: "update <rule>"}\n  update.Flags().Int64("revision", 0, "x")\n  root.AddCommand(update)\n  return root\n}`,
    "server/cmd/multica/cmd_other.go": `var otherCmd = &cobra.Command{Use: "other"}\nfunc init() {\n  rootCmd.AddCommand(otherCmd)\n  for _, cmd := range []*cobra.Command{otherCmd} { cmd.Flags().String("other-flag", "", "x") }\n}`,
  };
  const diff = [
    "+++ b/server/cmd/multica/cmd_issue.go",
    '+\t\tcmd.Flags().String("request-file", "", "x")',
    "+++ b/server/cmd/multica/cmd_wakeup_definition.go",
    '+\tupdate.Flags().Int64("revision", 0, "x")',
  ].join("\n");
  assert.deepEqual(newCliFlags(diff, source), [
    { command: "issue actual-timeline", flag: "request-file" },
    { command: "wakeup-definition update", flag: "revision" },
  ]);
});

test("newCliFlags fails closed for missing or ambiguous command source and deduplicates registrations", () => {
  const diff = '+\tissueListCmd.Flags().Bool("resolved", false, "x")';
  assert.throws(() => newCliFlags(diff, {}), /Cobra source/);
  const ambiguous = {
    ...cobraFixtures,
    "server/cmd/multica/other.go": `otherCmd = &cobra.Command{Use: "other"}; otherCmd.AddCommand(issueListCmd)`,
  };
  assert.throws(() => newCliFlags(diff, ambiguous), /cannot resolve Cobra command/);
  assert.deepEqual(newCliFlags(`${diff}\n${diff}`, cobraFixtures), [{ command: "issue list", flag: "resolved" }]);
});

test("dueDateICT adds working days in ICT and skips weekends", () => {
  assert.equal(dueDateICT(new Date("2026-12-04T16:30:00Z"), 1), "2026-12-07");
  assert.equal(dueDateICT(new Date("2026-12-05T01:00:00Z"), 8), "2026-12-08");
  assert.equal(dueDateICT(new Date("2026-12-06T16:59:00Z"), 0), "2026-12-07");
});

test("the daily creation payload carries one ICT due date based on the final estimate", () => {
  let nowCalls = 0;
  const d = deps({ now: () => (nowCalls++, new Date("2026-12-04T16:30:00Z")) });
  daily(d);
  assert.equal(nowCalls, 1);
  assert.equal(d.created[0].dueDate, "2026-12-07");
});

test("daily CLI selection honors MULTICA_CLI_PATH", () => {
  assert.equal(multicaExecutable({ MULTICA_CLI_PATH: "/opt/multica/bin/multica" }), "/opt/multica/bin/multica");
  assert.equal(multicaExecutable({}), "multica");
});

// CHE-5717: the daily collection step.
const prev = "a".repeat(40);
const next = "b".repeat(40);
const agentPr = {
  number: 12,
  title: "feat(cli): property flag",
  author: "alice",
  body: "Agent-facing: yes\nAdoption item: pass --property on issue create",
  paths: ["server/cmd/multica/cmd_issue.go"],
  diff: '+\tissueCreateCmd.Flags().StringArray("property", nil, "")', cobraSource: cobraFixtures, mergeCommit: "c".repeat(40),
};
const otherAgentPr = { ...agentPr, number: 15, title: "feat(daemon): guard shim", author: "bob", body: "Agent-facing: yes\nAdoption item: no raw sleep", diff: "" };
const plainPr = { number: 13, title: "fix(web): copy", author: "carol", body: "Agent-facing: no", paths: ["apps/web/a.tsx"], diff: "" };
const missingFieldPr = { number: 14, title: "fix(daemon): retry", author: "dan", body: "", paths: ["server/internal/daemon/daemon.go"], diff: "" };

test("each agent-facing PR gets one line: feature, what agents change, owner", () => {
  const out = buildDaily({ prev, next, prs: [agentPr, plainPr, otherAgentPr] });
  assert.equal(out.issue, true);
  assert.match(out.body, /- #12 feat\(cli\): property flag — agents change: pass --property on issue create — owner: alice/);
  assert.match(out.body, /- #15 feat\(daemon\): guard shim — agents change: no raw sleep — owner: bob/);
  assert.doesNotMatch(out.body, /#13/);
  assert.deepEqual(out.prs, [12, 15]);
});

test("a PR is listed once, and never again when an earlier adoption issue listed it", () => {
  const twice = buildDaily({ prev, next, prs: [agentPr, agentPr] });
  const rows = /## Agent-facing PRs\n([\s\S]*?)(?=\n## |$)/.exec(twice.body)[1];
  assert.equal(rows.match(/^- #12 /gm).length, 1);
  const out = buildDaily({ prev, next, prs: [agentPr, otherAgentPr], seen: new Set([12]) });
  assert.deepEqual(out.prs, [15]);
  assert.equal(buildDaily({ prev, next, prs: [agentPr], seen: new Set([12]) }).issue, false);
});

test("a day with no agent-facing PR opens nothing and logs why", () => {
  const out = buildDaily({ prev, next, prs: [plainPr] });
  assert.equal(out.issue, false);
  assert.match(out.log, /no agent-facing PR in aaaaaaaaaaaa\.\.bbbbbbbbbbbb/);
  assert.equal(buildDaily({ prev, next, prs: [] }).issue, false);
});

test("only an explicit Agent-facing: yes lists a PR; a missing field is the PR check's job, not the daily issue's", () => {
  const out = buildDaily({ prev, next, prs: [missingFieldPr] });
  assert.equal(out.issue, false);
  assert.deepEqual(buildDaily({ prev, next, prs: [missingFieldPr, agentPr] }).prs, [12]);
});

test("the body is ready: marker, Estimate first line, 3 numbered acceptance criteria, host readback per new flag", () => {
  const { body, title } = buildDaily({ prev, next, prs: [agentPr] });
  assert.match(title, /^Agent adoption: C00 deploy bbbbbbbbbbbb$/);
  assert.match(body, /^Estimate: [0-9.]+ h\n/);
  assert.ok(Number(/^Estimate: ([0-9.]+) h/.exec(body)[1]) <= 2);
  assert.match(body, new RegExp(`<!-- agent-adoption-daily: sha:${next} -->`));
  const criteria = /## Acceptance criteria\n([\s\S]*?)(?=\n## |$)/.exec(body)[1];
  assert.ok((criteria.match(/^\d+\. /gm) ?? []).length >= 3);
  for (const host of ["X99", "MBP", "C00"]) assert.match(body, new RegExp(`\\| ${host} \\|.*multica issue create --help.*--property`));
});

test("daily rows show each adoption mode, and only instruction or missing rows need an owner line", () => {
  const withMode = (number, mode) => ({
    ...agentPr,
    number,
    body: `Agent-facing: yes\nAdoption item: change ${number}${mode ? `\nAdoption mode: ${mode}` : ""}`,
  });
  const { body } = buildDaily({
    prev,
    next,
    prs: [withMode(20, "default"), withMode(21, "refuse"), withMode(22, "none: no prior path"), withMode(23, "instruction: skill — product cannot default"), withMode(24, null)],
  });
  for (const [number, mode] of [[20, "default"], [21, "refuse"], [22, "none: no prior path"], [23, "instruction: skill — product cannot default"], [24, "missing"]]) {
    assert.ok(rowOf(body, number).includes(`\n  - mode: ${mode}`), `#${number} mode`);
  }
  const ownerLines = /## Owner lines needed\n([\s\S]*?)(?=\n## |$)/.exec(body)[1];
  assert.match(ownerLines, /#23/);
  assert.match(ownerLines, /#24/);
  assert.doesNotMatch(ownerLines, /#20|#21|#22/);
  assert.match(body, /<!-- agent-adoption-mode: instruction=1 missing=1 total=5 -->/);
  assert.match(body, /2 of 5 rows need an owner line; previous issue: not recorded/);
  const withPrevious = buildDaily({
    prev,
    next,
    prs: [withMode(20, "default")],
    previousTally: { instruction: 2, missing: 1, total: 6 },
  });
  assert.match(withPrevious.body, /0 of 1 rows need an owner line; previous issue: 3 of 6/);
});

test("daily says no owner line is needed when every row has a non-instruction mode", () => {
  const { body } = buildDaily({
    prev,
    next,
    prs: [
      { ...agentPr, body: "Agent-facing: yes\nAdoption item: default\nAdoption mode: default" },
      { ...otherAgentPr, body: "Agent-facing: yes\nAdoption item: none\nAdoption mode: none: no old path" },
    ],
  });
  assert.match(body, /No owner line is needed\./);
  assert.match(body, /<!-- agent-adoption-mode: instruction=0 missing=0 total=2 -->/);
  assert.match(body, /0 of 2 rows need an owner line; previous issue: not recorded/);
});

const issue = (sha, prs, created_at, title = `Agent adoption: C00 deploy ${sha.slice(0, 12)}`) => ({
  identifier: `CHE-${prs[0]}`,
  title,
  created_at,
  description: `<!-- agent-adoption-daily: sha:${sha} -->\n${prs.map((n) => `- #${n} x`).join("\n")}`,
});
const filler = (n) => ({ identifier: `CHE-${n}`, title: `other ${n}`, created_at: "2026-11-01T00:00:00Z", description: "mentions agent-adoption-daily only in prose" });
// One list page: {issues, has_more}, as `multica issue list --output json` prints it.
const pageOf = (issues, has_more = false) => JSON.stringify({ issues, has_more });
const pages = (...all) => (offset) => all[offset] === undefined ? pageOf([]) : all[offset];

test("lastAdoption takes the newest adoption issue's SHA and the PRs it listed, walking pages until it finds it", () => {
  const seenOffsets = [];
  const list = (offset) => {
    seenOffsets.push(offset);
    return offset === 0 ? pageOf([filler(1), filler(2)], true) : pageOf([filler(3), issue("2".repeat(40), [9], "2026-11-05T00:00:00Z"), issue("1".repeat(40), [3, 4], "2026-11-01T00:00:00Z")]);
  };
  const out = lastAdoption(list);
  assert.equal(out.sha, "2".repeat(40));
  assert.deepEqual([...out.prs], [9]);
  assert.deepEqual(seenOffsets, [0, 2], "pages advance by the number of issues returned");
});

test("lastAdoption ignores a marker in an issue that is not an adoption issue", () => {
  const forged = issue("3".repeat(40), [1], "2026-11-09T00:00:00Z", "quotes the marker in prose");
  assert.equal(lastAdoption(pages(pageOf([forged, issue("2".repeat(40), [9], "2026-11-05T00:00:00Z")]))).sha, "2".repeat(40));
});

test("lastAdoption returns no SHA when every page is read and none is an adoption issue", () => {
  assert.equal(lastAdoption(pages(pageOf([filler(1)]))).sha, null);
  assert.equal(lastAdoption(pages()).sha, null);
});

test("lastAdoption reads a previous tally and keeps old issues without one readable", () => {
  const legacy = issue("4".repeat(40), [7, 8], "2026-11-02T00:00:00Z");
  const current = issue("5".repeat(40), [9], "2026-11-03T00:00:00Z");
  current.description += "\n<!-- agent-adoption-mode: instruction=2 missing=1 total=6 -->";
  const previous = lastAdoption(pages(pageOf([current])));
  assert.equal(previous.sha, "5".repeat(40));
  assert.deepEqual([...previous.prs], [9]);
  assert.deepEqual(previous.tally, { instruction: 2, missing: 1, total: 6 });

  const old = lastAdoption(pages(pageOf([legacy])));
  assert.equal(old.sha, "4".repeat(40));
  assert.deepEqual([...old.prs], [7, 8]);
  assert.equal(old.tally, null);
});

test("lastAdoption fails closed on unreadable, malformed or never-ending history", () => {
  assert.throws(() => lastAdoption(() => "not json"));
  assert.throws(() => lastAdoption(() => JSON.stringify({ error: "x" })), /issues array/);
  assert.throws(() => lastAdoption(() => pageOf([filler(1)], true), { maxPages: 3 }), /page limit/);
  assert.throws(() => lastAdoption(() => pageOf([], true)), /empty page/);
});

function deps(over = {}) {
  const created = [];
  return {
    created,
    liveShort: () => "bbbbbbb",
    resolve: () => next,
    list: pages(pageOf([issue(prev, [3], "2026-11-01T00:00:00Z")])),
    initial: () => null,
    relation: () => "ahead",
    ready: () => {},
    collectPrs: () => [agentPr, plainPr],
    create: (t) => (created.push(t), "CHE-900"),
    ...over,
  };
}

test("daily: an agent-facing PR since the last adoption opens exactly one issue", () => {
  const d = deps();
  const out = daily(d);
  assert.equal(out.created, "CHE-900");
  assert.equal(d.created.length, 1);
  assert.match(d.created[0].body, /#12/);
});

test("daily: carries the previous mode tally into the new issue body", () => {
  const previous = issue(prev, [3], "2026-11-01T00:00:00Z");
  previous.description += "\n<!-- agent-adoption-mode: instruction=2 missing=1 total=6 -->";
  const d = deps({ list: pages(pageOf([previous])) });

  daily(d);

  assert.match(d.created[0].body, /previous issue: 3 of 6/);
});

test("daily: the next run, with that issue now present, opens nothing", () => {
  const d = deps({ list: pages(pageOf([issue(next, [12], "2026-11-14T00:00:00Z")])) });
  const out = daily(d);
  assert.equal(out.created, null);
  assert.equal(d.created.length, 0);
});

test("daily: the range starts at the last adoption's SHA and skips PRs it listed", () => {
  const seenCalls = [];
  const d = deps({
    list: pages(pageOf([issue(prev, [12], "2026-11-13T00:00:00Z")])),
    collectPrs: (p, n) => (seenCalls.push([p, n]), [agentPr, otherAgentPr]),
  });
  daily(d);
  assert.deepEqual(seenCalls, [[prev, next]]);
  assert.deepEqual(d.created.length, 1);
  assert.doesNotMatch(d.created[0].body, /- #12 /);
  assert.match(d.created[0].body, /- #15 /);
});

test("daily: a PR merged days ago and deployed today is in range, because the range is by SHA, not by time", () => {
  const calls = [];
  const d = deps({ collectPrs: (p, n) => (calls.push([p, n]), [{ ...agentPr, merged_at: "2026-10-01T00:00:00Z" }]) });
  assert.equal(daily(d).created, "CHE-900");
  assert.deepEqual(calls, [[prev, next]]);
});

test("daily: with no adoption issue yet, the explicit initial boundary starts the range", () => {
  const calls = [];
  const start = "c".repeat(40);
  const d = deps({ list: pages(), initial: () => start, collectPrs: (p, n) => (calls.push([p, n]), [agentPr]) });
  assert.equal(daily(d).created, "CHE-900");
  assert.deepEqual(calls, [[start, next]]);
});

test("daily: with no adoption issue and no initial boundary it fails closed and opens nothing", () => {
  const d = deps({ list: pages() });
  assert.throws(() => daily(d), /initial/);
  assert.equal(d.created.length, 0);
});

test("daily: a truncated or unreadable history fails closed and opens nothing", () => {
  const d = deps({ list: () => pageOf([filler(1)], true) });
  assert.throws(() => daily(d), /page limit/);
  assert.equal(d.created.length, 0);
  const bad = deps({ list: () => "{" });
  assert.throws(() => daily(bad));
  assert.equal(bad.created.length, 0);
});

test("daily: a no-op day opens nothing and says so", () => {
  const d = deps({ collectPrs: () => [plainPr] });
  const out = daily(d);
  assert.equal(out.created, null);
  assert.match(out.log, /no agent-facing PR/);
});

test("daily: nothing deployed since the last adoption opens nothing and collects nothing", () => {
  let collected = 0;
  const d = deps({ list: pages(pageOf([issue(next, [12], "2026-11-14T00:00:00Z")])), collectPrs: () => (collected++, []) });
  assert.equal(daily(d).created, null);
  assert.equal(collected, 0);
});

test("daily: an unreadable live revision fails instead of creating a possible duplicate", () => {
  const d = deps({ liveShort: () => { throw new Error("C00 unreachable"); } });
  assert.throws(() => daily(d), /C00 unreachable/);
  assert.equal(d.created.length, 0);
});

test("daily: a deploy that fails its health readback opens nothing", () => {
  const d = deps({ ready: () => { throw new Error("C00 /readyz returned 503"); } });
  assert.throws(() => daily(d), /503/);
  assert.equal(d.created.length, 0);
});

test("daily: a rollback or an unrelated revision opens nothing", () => {
  for (const relation of ["behind", "diverged"]) {
    const d = deps({ relation: () => relation });
    assert.throws(() => daily(d), /not a descendant|rollback/i, relation);
    assert.equal(d.created.length, 0, relation);
  }
});

test("daily: the health readback is for the exact revision the range ends at", () => {
  const asked = [];
  daily(deps({ ready: (sha) => asked.push(sha) }));
  assert.deepEqual(asked, [next]);
});

test("main usage errors exit 2", () => {
  assert.equal(main(["nope"], {}), 2);
});

test("check mode reads the PR event and the changed-file list, never the PR checkout", () => {
  const dir = mkdtempSync(join(tmpdir(), "adoption-check-"));
  const file = (name, text) => (writeFileSync(join(dir, name), text), join(dir, name));
  const files = file("files.txt", "server/cmd/multica/cmd_issue.go\nREADME.md\n");
  const run = (body, list = files) =>
    main(["check", "--event", file("event.json", JSON.stringify({ pull_request: { body } })), "--files", list], {});
  assert.equal(run("Agent-facing: no"), 0);
  assert.equal(run("Agent-facing: yes\nAdoption item: use --x\nAdoption mode: none: internal"), 0);
  assert.equal(run("Agent-facing: yes\nAdoption item: use --x"), 1);
  assert.equal(run("nothing"), 1);
  assert.equal(run("Agent-facing: yes"), 1);
  assert.equal(run("nothing", file("docs.txt", "README.md\n")), 0);
  assert.equal(run("Agent-facing: no", join(dir, "missing.txt")), 1, "an unreadable file list fails closed");
});

// Recovery (CHE-7712 plan r2, Sol F3): the job reads the live PR body, so a re-run after a body edit passes.
test("check --body judges the live body file, not the body saved in the event", () => {
  const dir = mkdtempSync(join(tmpdir(), "adoption-live-"));
  const file = (name, text) => (writeFileSync(join(dir, name), text), join(dir, name));
  const files = file("files.txt", "server/cmd/multica/cmd_issue.go\n");
  const event = file("event.json", JSON.stringify({ pull_request: { body: "Agent-facing: yes\nAdoption item: use --x" } }));
  const run = (body) => main(["check", "--event", event, "--files", files, "--body", body], {});
  assert.equal(main(["check", "--event", event, "--files", files], {}), 1, "the saved body has no mode");
  assert.equal(run(file("live.md", "Agent-facing: yes\nAdoption item: use --x\nAdoption mode: none: internal")), 0);
  assert.equal(run(file("live-no.md", "Agent-facing: yes\nAdoption item: use --x")), 1, "the live body decides, a failing one fails");
});

test("check --body that cannot be read fails and says to re-run", () => {
  const dir = mkdtempSync(join(tmpdir(), "adoption-live-"));
  const file = (name, text) => (writeFileSync(join(dir, name), text), join(dir, name));
  const files = file("files.txt", "server/cmd/multica/cmd_issue.go\n");
  const event = file("event.json", JSON.stringify({ pull_request: { body: "Agent-facing: no" } }));
  const logs = [];
  const log = console.log;
  console.log = (line) => logs.push(line);
  try {
    assert.equal(main(["check", "--event", event, "--files", files, "--body", join(dir, "missing.md")], {}), 1);
  } finally {
    console.log = log;
  }
  assert.match(logs.join("\n"), /Could not read the live PR body; re-run the check/);
});

// CHE-10123 (CHE-9922 W5): per-deploy adoption issue lists features, signals, owners and result lines.
const specPr = {
  ...agentPr,
  body: [
    "Refs CHE-9561",
    "Agent-facing: yes",
    "Adoption item: pass --property on issue create",
    "Adoption signal: `issue create --property` used",
    "Adoption base: issues created by agents in 7 days, at least 20",
    "Adoption target: 3 or more issues by 2 or more agents in 7 days",
  ].join("\n"),
};
// The result-line parser of adoption-reconcile (private store, CHE-10121), reduced to its field rules.
const parsesAsResult = (line) => {
  const t = line.trim().replace(/^- /, "");
  const kv = Object.fromEntries(t.split(" ").slice(1).map((p) => p.split("=")));
  return t.startsWith("ADOPTION-RESULT ") && /^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(kv.feature ?? "") && /^[A-Z]+-\d+$/.test(kv.issue ?? "") &&
    /^[0-9a-f]{40}$/.test(kv.deployed_sha ?? "") && /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$/.test(kv.window_start ?? "") &&
    /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$/.test(kv.window_end ?? "") && ["PASS", "FAIL", "unknown"].includes(kv.verdict);
};
const rowOf = (body, n) => new RegExp(`^- #${n} [^\\n]*(?:\\n  [^\\n]*)*`, "m").exec(body)[0];

test("the template carries Adoption signal, base, target and old-path lines, all unfilled", () => {
  for (const key of ["signal", "base", "target", "old-path"]) assert.match(template, new RegExp(`^Adoption ${key}:`, "m"), key);
  assert.deepEqual(parseAdoptionSpec(template), { signal: null, base: null, target: null, oldPath: null });
});

test("parseAdoptionSpec reads the lines, ignoring placeholders, comments and fences", () => {
  assert.deepEqual(parseAdoptionSpec(specPr.body), {
    signal: "`issue create --property` used",
    base: "issues created by agents in 7 days, at least 20",
    target: "3 or more issues by 2 or more agents in 7 days",
    oldPath: null,
  });
  assert.equal(parseAdoptionSpec("Adoption signal: <one positive-use signal>").signal, null);
  assert.equal(parseAdoptionSpec("<!--\nAdoption target: x\n-->").target, null);
  assert.equal(parseAdoptionSpec("```\nAdoption target: x\n```").target, null);
  assert.equal(parseAdoptionSpec("Adoption old-path: 0 calls of `issue create --field`").oldPath, "0 calls of `issue create --field`");
  assert.equal(parseAdoptionSpec(undefined).signal, null);
});

test("a PR with signal, base and target is listed with them, its owner and one pending result slot", () => {
  const row = rowOf(buildDaily({ prev, next, prs: [specPr] }).body, 12);
  assert.match(row, /^- #12 feat\(cli\): property flag — agents change: pass --property on issue create — owner: alice/);
  assert.match(row, /\n  - signal: `issue create --property` used/);
  assert.match(row, /\n  - base: issues created by agents in 7 days, at least 20/);
  assert.match(row, /\n  - target: 3 or more issues by 2 or more agents in 7 days/);
  assert.match(row, /\n  - result: pending/);
  assert.doesNotMatch(row, /result: unknown/);
  const slot = /\n  - result line: (ADOPTION-RESULT .*)/.exec(row)[1];
  assert.match(slot, new RegExp(`^ADOPTION-RESULT feature=pr-12 issue=CHE-9561 deployed_sha=${next} `));
  assert.match(slot, /verdict=<PASS\|FAIL\|unknown>$/);
  assert.equal(parsesAsResult(slot), false, "a slot is never a result the reconciler reads");
});

test("a PR without a signal, base or target gets result unknown with each missing line named", () => {
  for (const [drop, reason] of [["signal", "signal"], ["base", "base"], ["target", "target"]]) {
    const body = specPr.body.split("\n").filter((l) => !l.startsWith(`Adoption ${drop}:`)).join("\n");
    const row = rowOf(buildDaily({ prev, next, prs: [{ ...specPr, body }] }).body, 12);
    assert.match(row, new RegExp(`\\n  - result: unknown — reason: no ${reason} line`), drop);
    assert.doesNotMatch(row, /result: pending/, drop);
  }
  const none = rowOf(buildDaily({ prev, next, prs: [agentPr] }).body, 12);
  assert.match(none, /result: unknown — reason: no signal line, no base line, no target line/);
  assert.match(none, /issue=<KEY-N>/, "no Closes or Refs line: the issue key stays a placeholder");
});

test("multiple linked feature issues stay UNKNOWN instead of choosing one", () => {
  const pr = { ...agentPr, number: 2300, body: "Agent-facing: yes\nAdoption item: use new behavior\nAdoption signal: calls\nAdoption base: main\nAdoption target: cli\nCloses CHE-11093\nRefs CHE-11094", diff: "" };
  const { body } = buildDaily({ prev, next, prs: [pr] });
  assert.match(body, /result: unknown .*ambiguous linked feature issues/);
  assert.match(body, /feature=pr-2300 issue=<KEY-N>/);
});

test("an old-path count alone never gives PASS: it is shown as optional and the result stays unknown", () => {
  const row = rowOf(buildDaily({ prev, next, prs: [{ ...agentPr, body: `${agentPr.body}\nAdoption old-path: 0 calls of the old flag` }] }).body, 12);
  assert.match(row, /\n  - old path \(optional, never enough alone\): 0 calls of the old flag/);
  assert.match(row, /result: unknown — reason: no signal line/);
  assert.doesNotMatch(row, /result: pending/);
});

test("the issue body states evidence rules A1 to A4 and the 7-day window with one extension", () => {
  const { body } = buildDaily({ prev, next, prs: [specPr] });
  for (const rule of ["A1", "A2", "A3", "A4"]) assert.match(body, new RegExp(`^- ${rule}\\. `, "m"), rule);
  assert.match(body, /all four hold/i);
  assert.match(body, /7 days from the `deployed` write/);
  assert.match(body, /extends once by 7 days/);
  assert.match(body, /then report the gap/);
  assert.match(body, /below its minimum/i);
  assert.match(body, /one ADOPTION-RESULT line per feature/);
  assert.match(body, /adoption-reconcile format doc/);
});

test("the result-line format in the body is one the reconciler's parser accepts once filled", () => {
  const filled = `ADOPTION-RESULT feature=pr-12 issue=CHE-9561 deployed_sha=${next} window_start=2026-11-27T06:00:00Z window_end=2026-12-04T06:00:00Z verdict=PASS`;
  assert.equal(parsesAsResult(filled), true);
  const { body } = buildDaily({ prev, next, prs: [specPr, otherAgentPr] });
  for (const line of body.split("\n")) assert.equal(parsesAsResult(line), false, `line must not parse as a result: ${line}`);
});

test("a new-format issue still gives lastAdoption its SHA and only the PR rows, not the sub-lines", () => {
  const { body } = buildDaily({ prev, next, prs: [specPr, otherAgentPr] });
  const found = lastAdoption(pages(pageOf([{ identifier: "CHE-1", title: "Agent adoption: C00 deploy bbbbbbbbbbbb", description: body }])));
  assert.equal(found.sha, next);
  assert.deepEqual([...found.prs].sort((a, b) => a - b), [12, 15]);
});

test("diffFromFiles rebuilds the CLI diff from the PR files API when the PR diff is too large (PR 1834, 2913 files)", () => {
  const files = [
    { filename: "server/cmd/multica/cmd_issue.go", patch: '@@ -1 +1,2 @@\n+\tissueListCmd.Flags().Bool("resolved", false, "x")' },
    { filename: "apps/web/a.tsx", patch: "@@ -1 +1 @@\n+x" },
    { filename: "server/cmd/multica/binary.png" },
  ];
  const diff = diffFromFiles(files);
  assert.deepEqual(newCliFlags(diff, cobraFixtures), [{ command: "issue list", flag: "resolved" }]);
  assert.doesNotMatch(diff, /apps\/web/);
});

test("diffFromFiles and cliDiff drop _test.go files: test fixtures are not CLI flags (CHE-10123 review P1)", () => {
  const files = [
    { filename: "server/cmd/multica/cmd_issue_test.go", patch: '@@ -1 +1,2 @@\n+\ttestCmd.Flags().Bool("help", false, "x")' },
    { filename: "server/cmd/multica/cmd_issue.go", patch: '@@ -1 +1,2 @@\n+\tissueListCmd.Flags().Bool("resolved", false, "x")' },
  ];
  assert.deepEqual(newCliFlags(diffFromFiles(files), cobraFixtures), [{ command: "issue list", flag: "resolved" }]);
  const full = files.map((f) => `diff --git a/${f.filename} b/${f.filename}\n+++ b/${f.filename}\n${f.patch}\n`).join("");
  assert.deepEqual(newCliFlags(cliDiff(full), cobraFixtures), [{ command: "issue list", flag: "resolved" }]);
});

// CHE-10289 (CHE-9942 W4) + CHE-11713: per-host CLI build check and host CLI/daemon binary version readback across all 4 hosts (including E5).
// Host labels come from the generated table rows so workspace literals stay untouched.
const HOSTS_UNDER_TEST = [...new Set(buildDaily({ prev, next, prs: [agentPr] }).body.match(/^\| ([A-Z0-9]+) \|/gm).map((row) => /^\| ([A-Z0-9]+) \|/.exec(row)[1]))].filter((h) => h !== "Host");
const mergeA = "079af87397" + "a".repeat(30);
const mergeB = "1234567890" + "b".repeat(30);
const usageDiff = 'diff --git a/server/cmd/multica/cmd_issue.go b/server/cmd/multica/cmd_issue.go\n+++ b/server/cmd/multica/cmd_issue.go\n+\tUse: "status <id> <status>",\n';
// The PR #2139 shape: a changed usage string, no new flag. `paths` has no CLI entry because gh lists only the first 100 files.
const usagePr = { ...agentPr, number: 2139, title: "feat(cli): finding revision", diff: usageDiff, paths: [], mergeCommit: mergeA };
const noCliPr = { ...otherAgentPr, mergeCommit: mergeB };
const buildSection = (body) => /## CLI build per host\n[\s\S]*?(?=\n## )/.exec(body)?.[0];
const daemonSection = (body) => /## Host CLI and daemon version per host\n[\s\S]*?(?=\n## )/.exec(body)?.[0];
const stripBuild = (body) =>
  body.replace(/## CLI build per host\n[\s\S]*?\n(?=## )/, "").replace(/^Estimate: [0-9.]+ h/, "Estimate: <h>").replace(/^\d+\. Every host row in `CLI build per host`.*\n/m, "");

test("W4 (a): a CLI-source PR without a new flag lists all 4 host rows (including E5) with its merge commit and adds the acceptance line", () => {
  const { body } = buildDaily({ prev, next, prs: [usagePr] });
  const section = buildSection(body);
  assert.ok(section, "section present");
  assert.equal(HOSTS_UNDER_TEST.length, 4);
  assert.ok(HOSTS_UNDER_TEST.includes("E5"), "E5 must be in HOSTS");
  assert.match(section, /These PRs change CLI source: #2139 \(`079af87397`\)\. Run on each host; paste the commit and the compare result for every listed merge commit\./);
  for (const host of HOSTS_UNDER_TEST) {
    assert.match(section, new RegExp(`^\\| ${host} \\| .*git merge-base --is-ancestor`, "m"));
  }
  assert.equal((section.match(/^\| (?!Host )[A-Z0-9]+ \|/gm) ?? []).length, 4);
  assert.ok(section.includes("exit 0 PASS, 1 behind, other exits or missing objects UNKNOWN/error"));
  const criteria = /## Acceptance criteria\n([\s\S]*?)(?=\n## |$)/.exec(body)[1];
  assert.match(criteria, /^5\. Every host row in `CLI build per host` passes \(or the section is absent\) before any instruction is applied\.$/m);
  // order: flag readback, then the build section, then host CLI/daemon version, then the evidence section
  assert.ok(body.indexOf("## CLI readback per host") < body.indexOf("## CLI build per host"));
  assert.ok(body.indexOf("## CLI build per host") < body.indexOf("## Host CLI and daemon version per host"));
  assert.ok(body.indexOf("## Host CLI and daemon version per host") < body.indexOf("## Evidence and result lines"));
  assert.match(body, /No new CLI flags in this range\./);
});

test("W4 (b): a PR with an empty CLI diff adds no section, no acceptance line and no estimate change", () => {
  const { body } = buildDaily({ prev, next, prs: [noCliPr] });
  assert.equal(buildSection(body), undefined);
  assert.doesNotMatch(body, /CLI build per host/);
  assert.equal((/## Acceptance criteria\n([\s\S]*?)$/.exec(body)[1].match(/^\d+\. /gm) ?? []).length, 4);
  assert.match(body, /^Estimate: 1 h\n/);
});

test("W4 (c): the PR rows, flag rows and evidence section stay byte-identical; only the section, the acceptance line and the estimate differ", () => {
  const withSection = buildDaily({ prev, next, prs: [usagePr, noCliPr] }).body;
  const without = buildDaily({ prev, next, prs: [{ ...usagePr, diff: "" }, noCliPr] }).body;
  assert.equal(stripBuild(withSection), stripBuild(without));
  // with a flag row too: the flag table is unchanged and sits before the new section
  const flagged = buildDaily({ prev, next, prs: [{ ...agentPr, mergeCommit: mergeA }] }).body;
  const flagRows = /## CLI readback per host\n([\s\S]*?)\n## CLI build per host/.exec(flagged)[1];
  assert.match(flagRows, /\| [A-Z0-9]+ \| `multica issue create --help \\\| grep -- --property` \| pending \|/);
  assert.match(flagRows, /\| E5 \| `multica issue create --help \\\| grep -- --property` \| pending \|/);
  assert.match(flagRows, /Do not apply any instruction before every host row reads back with its flag listed\.\n$/);
});

test("W4 (d): the estimate adds 0.5 h with the section and keeps the 2 h cap", () => {
  const est = (prs) => Number(/^Estimate: ([0-9.]+) h/.exec(buildDaily({ prev, next, prs }).body)[1]);
  assert.equal(est([noCliPr]), 1);
  assert.equal(est([usagePr]), 1.5);
  const many = (cli) => Array.from({ length: 7 }, (_, i) => ({ ...(cli ? usagePr : noCliPr), number: 100 + i }));
  assert.equal(est(many(false)), 2);
  assert.equal(est(many(true)), 2);
});

test("W4 (e): the trigger is the CLI diff, not paths (gh lists only 100 files of a 3000-file merge)", () => {
  const bigMerge = { ...usagePr, number: 1834, paths: ["server/internal/foo/a.go"], mergeCommit: mergeB };
  const section = buildSection(buildDaily({ prev, next, prs: [bigMerge] }).body);
  assert.ok(section);
  assert.match(section, /#1834 \(`1234567890`\)/);
  assert.equal(buildSection(buildDaily({ prev, next, prs: [{ ...bigMerge, paths: ["server/cmd/multica/cmd_issue.go"], diff: "" }] }).body), undefined);
});

test("W4: several CLI PRs list every merge commit in the intro and in each row", () => {
  const section = buildSection(buildDaily({ prev, next, prs: [usagePr, { ...usagePr, number: 2163, mergeCommit: mergeB }] }).body);
  assert.match(section, /#2139 \(`079af87397`\), #2163 \(`1234567890`\)/);
  assert.equal((section.match(/\| `079af87397`, `1234567890` \| pending \|/g) ?? []).length, 4);
});

test("W4: a CLI-source PR with no merge commit fails closed instead of printing an empty check", () => {
  assert.throws(() => buildDaily({ prev, next, prs: [{ ...usagePr, mergeCommit: undefined }] }), /merge commit/);
});

// CHE-11713: per-host CLI & daemon binary version readback against the deployed commit, including E5.
test("CHE-11713: every generated adoption issue carries per-host CLI and daemon binary version readback against the deployed commit for all 4 hosts including E5", () => {
  const { body } = buildDaily({ prev, next, prs: [noCliPr] });
  const section = daemonSection(body);
  assert.ok(section, "Host CLI and daemon version per host section present even without CLI flag diff");
  assert.match(section, new RegExp(next.slice(0, 12)));
  assert.match(section, /"\$MULTICA_CLI_PATH" version/);
  assert.match(section, /"\$MULTICA_CLI_PATH" daemon status --output json/);
  assert.equal((section.match(/^\| (?!Host )[A-Z0-9]+ \|/gm) ?? []).length, 4);
  assert.match(section, /^\| E5 \|/m);
  for (const host of HOSTS_UNDER_TEST) {
    assert.match(section, new RegExp(`^\\| ${host} \\|`, "m"), host);
  }
});

// CHE-11713: upstream sync PR adoption checklist gate.
const syncPaths = [
  "UPSTREAM_VERSION",
  "server/cmd/multica/cmd_issue.go",
  "server/internal/daemon/daemon.go",
  "server/internal/service/builtin_skills/multica-platform/SKILL.md",
];
const validUpstreamChecklist = [
  "## Upstream adoption checklist",
  "- [x] CLI: checked new `--description-base-revision` and `--blocked` flags; server defaults preserve existing CLI callers",
  "- [x] Daemon: checked sandbox provider home staging and daemon heartbeat payloads; auto-reload behavior unchanged",
  "- [x] Skills: checked bundled `multica-platform` skill additions against workspace skills; no conflicting instructions",
  "- [x] Limits: checked payload size caps, rate limits, and run-authority rejections; machine credentials unchanged for governed flows",
].join("\n");

test("CHE-11713: upstream sync PR touching agent surfaces is rejected on bare Adoption mode: none without itemized checklist", () => {
  const pr2382LikeBody = [
    "Agent-facing: yes",
    "Adoption item: Sync upstream v0.14.1 CLI, daemon, and server run-authority changes.",
    "Adoption mode: none: upstream v0.14.1 run-authority and daemon changes apply automatically via server/CLI defaults.",
    "## Upstream merge waiver",
    `P: ${"1".repeat(40)}`,
    `U: ${"2".repeat(40)}`,
    `M: ${"3".repeat(40)}`,
  ].join("\n");
  assert.equal(isUpstreamSyncPr(pr2382LikeBody, syncPaths), true);
  const errors = checkAgentFacing(pr2382LikeBody, syncPaths, { title: "chore(upstream): sync upstream v0.14.1 (CHE-11436) [merge]", commits: 100 });
  assert.ok(errors.length > 0, "bare Adoption mode: none on upstream sync PR must fail");
  assert.match(errors.join("\n"), /checklist/i);
  for (const item of ["CLI", "Daemon", "Skills", "Limits"]) {
    assert.match(errors.join("\n"), new RegExp(item, "i"));
  }
});

test("CHE-11713: upstream sync PR cannot bypass the itemized checklist with Agent-facing: no, unchecked items, placeholders, or comments", () => {
  assert.ok(checkAgentFacing("Agent-facing: no", syncPaths).length > 0, "Agent-facing: no without checklist must fail");
  const unchecked = validUpstreamChecklist.replace("- [x] Limits:", "- [ ] Limits:");
  const errsUnchecked = checkAgentFacing(`${yes("Adoption mode: none: all automatic")}\n${unchecked}`, syncPaths);
  assert.equal(errsUnchecked.length, 1);
  assert.match(errsUnchecked[0], /Limits/i);

  const placeholder = validUpstreamChecklist.replace(/checked bundled.*/, "<fill in>");
  const errsPlaceholder = checkAgentFacing(`${yes("Adoption mode: none: all automatic")}\n${placeholder}`, syncPaths);
  assert.equal(errsPlaceholder.length, 1);
  assert.match(errsPlaceholder[0], /Skills/i);

  const commentedOut = `<!--\n${validUpstreamChecklist}\n-->`;
  assert.ok(checkAgentFacing(`${yes("Adoption mode: none: all automatic")}\n${commentedOut}`, syncPaths).length > 0);
});

test("CHE-11713: upstream sync PR passes when itemized CLI/Daemon/Skills/Limits checklist is complete, and multi-surface large syncs are also detected", () => {
  const acceptedBody = `${yes("Adoption mode: none: all bundled surfaces verified compatible")}\n${validUpstreamChecklist}`;
  assert.deepEqual(parseUpstreamChecklist(acceptedBody).missing, []);
  assert.deepEqual(checkAgentFacing(acceptedBody, syncPaths, { title: "chore(upstream): sync upstream v0.14.1 [merge]", commits: 100 }), []);

  // Multi-surface large sync without UPSTREAM_VERSION path still requires the checklist.
  const largeSyncPaths = [
    "server/cmd/multica/cmd_issue.go",
    "server/internal/daemon/daemon.go",
    ...Array.from({ length: 55 }, (_, i) => `apps/web/file_${i}.tsx`),
  ];
  assert.equal(isUpstreamSyncPr("", largeSyncPaths, { commits: 20 }), true);
  assert.ok(checkAgentFacing(yes("Adoption mode: none: blanket"), largeSyncPaths, { commits: 20 }).length > 0);
  assert.deepEqual(checkAgentFacing(acceptedBody, largeSyncPaths, { commits: 20 }), []);
});

// CHE-11713: idempotent checkpoint handling under concurrent runs and retries.
test("CHE-11713: daily re-checks lastAdoption before create so a concurrent post-deploy + schedule race never creates duplicate issues", () => {
  let reads = 0;
  const d = deps({
    // First read (at start of daily): checkpoint is still `prev`.
    // Second read (immediately before create, after collectPrs): another runner already created the issue for `next`.
    list: () => {
      reads += 1;
      return reads === 1
        ? pageOf([issue(prev, [3], "2026-11-01T00:00:00Z")])
        : pageOf([issue(next, [12], "2026-11-14T00:00:00Z"), issue(prev, [3], "2026-11-01T00:00:00Z")]);
    },
  });
  const out = daily(d);
  assert.equal(out.created, null);
  assert.equal(d.created.length, 0);
  assert.match(out.log, /already opened|still runs/);
});

test("CHE-11713: withAdoptionLock serializes or skips a concurrent run holding the lock file", () => {
  const dir = mkdtempSync(join(tmpdir(), "adoption-lock-"));
  const lockPath = join(dir, "daily.lock");
  let innerResult = "not-run";
  const outer = withAdoptionLock(lockPath, () => {
    innerResult = withAdoptionLock(lockPath, () => "ran-twice");
    return "ran-once";
  });
  assert.equal(outer, "ran-once");
  assert.equal(innerResult, null, "nested/concurrent non-blocking lock acquisition returns null instead of running twice");
  assert.equal(withAdoptionLock(lockPath, () => "ran-after-release"), "ran-after-release");
});

// Superseded C00 deploy issues (notify-only reconcile).
const sha = (c) => c.repeat(40);
const ENV = "c00";
const target = sha("1");
const live = sha("2");
const deployIssue = (identifier, over = {}) => ({
  identifier,
  status: "in_progress",
  title: `deploy plan: C00 deploy of ${target}`,
  description: "Ship it to C00.",
  ...over,
});
const openLister = (...issues) => (status, offset) =>
  offset === 0 ? pageOf(issues.filter((i) => i.status === status)) : pageOf([]);
const comment = (content) => ({ content });
function reconcileDeps(issues, over = {}) {
  const posted = [];
  return {
    posted,
    live,
    listOpen: openLister(...issues),
    compare: () => ({ status: "ahead", ahead_by: 496, behind_by: 0 }),
    comments: () => JSON.stringify([]),
    notify: (n) => posted.push(n),
    ...over,
  };
}

test("reconcile: an open deploy issue whose target is an ancestor of the live SHA gets exactly one marked notice", () => {
  const d = reconcileDeps([deployIssue("CHE-10580", { description: `Keep C ${target} unless authorised.` })]);
  const out = reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 1);
  assert.equal(d.posted[0].identifier, "CHE-10580");
  assert.ok(d.posted[0].body.startsWith(`<!-- deploy-superseded env=${ENV} sha=${target} -->`));
  assert.match(d.posted[0].body, /496 commits/);
  assert.deepEqual(out.notified, ["CHE-10580"]);
});

test("reconcile: an existing marker for the same target makes the re-run post nothing", () => {
  const d = reconcileDeps([deployIssue("CHE-10580")], {
    comments: () => JSON.stringify([comment(`<!-- deploy-superseded env=${ENV} sha=${target} -->\nearlier notice`)]),
  });
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 0);
});

test("reconcile: a marker for a different target does not suppress the notice", () => {
  const d = reconcileDeps([deployIssue("CHE-10580")], {
    comments: () => JSON.stringify([comment(`<!-- deploy-superseded env=${ENV} sha=${sha("3")} -->`)]),
  });
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 1);
});

test("reconcile: behind, diverged or unknown relations post nothing", () => {
  for (const status of ["behind", "diverged", "weird"]) {
    const d = reconcileDeps([deployIssue("CHE-1")], { compare: () => ({ status, ahead_by: 0, behind_by: 5 }) });
    reconcileSupersededDeployIssues(d);
    assert.equal(d.posted.length, 0, status);
  }
  const both = reconcileDeps([deployIssue("CHE-1")], { compare: () => ({ status: "ahead", ahead_by: 2, behind_by: 1 }) });
  reconcileSupersededDeployIssues(both);
  assert.equal(both.posted.length, 0, "ahead with behind_by > 0 is not an ancestor");
});

test("reconcile: identical to the live SHA counts as already deployed", () => {
  const d = reconcileDeps([deployIssue("CHE-7")], { compare: () => ({ status: "identical", ahead_by: 0, behind_by: 0 }) });
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 1);
  assert.match(d.posted[0].body, /runs `[0-9a-f]{12}`, the target/);
});

test("reconcile: non-deploy issues, adoption issues, and issues without a full SHA post nothing", () => {
  const d = reconcileDeps([
    deployIssue("CHE-2", { title: `fix parser for ${target}` }),
    deployIssue("CHE-3", { title: "Agent adoption: C00 deploy 111111111111", description: `Deployed to C00: \`${target}\`` }),
    deployIssue("CHE-4", { title: "deploy plan for C00", description: "abc1234 is short" }),
    deployIssue("CHE-14", { title: "deploy plan: C00 deploy", description: `Quotes an unrelated ${target} with no marker.` }),
    deployIssue("CHE-15", { title: "fix(cd): fence deployment observation ownership", description: `commit ${target}` }),
    deployIssue("CHE-16", { title: "ops(perf): attribute post-deploy latency", description: `commit ${target}` }),
  ]);
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 0);
});

test("reconcile: a full SHA in the title is a target without any description marker", () => {
  const d = reconcileDeps([deployIssue("CHE-17", { title: `cd-deploy of ${target} to C00`, description: "" })]);
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 1);
});

test("reconcile: an explicit `commit <sha>` marker in the description names the target", () => {
  const d = reconcileDeps([deployIssue("CHE-5", { title: "cd-deploy precondition", description: `Blocked on other ${sha("9")}.\ncommit ${target}` })]);
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 1);
  assert.match(d.posted[0].body, new RegExp(target));
});

test("reconcile (review R1): a staging deploy plan is not a C00 deploy and posts nothing", () => {
  const d = reconcileDeps([deployIssue("CHE-20", { title: `Deploy plan for staging ${target}`, description: "" })]);
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 0);
});

test("reconcile (review R1): the C00 deploy target wins over a previous commit; an ambiguous pair is skipped", () => {
  const prev = sha("b");
  const d = reconcileDeps([
    deployIssue("CHE-21", { title: `C00 deploy ${target}`, description: `Previous commit ${prev}` }),
    deployIssue("CHE-22", { title: "C00 deploy plan", description: `commit ${target}\ncommit ${prev}` }),
  ]);
  const out = reconcileSupersededDeployIssues(d);
  assert.deepEqual(out.notified, ["CHE-21"]);
  assert.match(d.posted[0].body, new RegExp(`env=${ENV} sha=${target}`));
  assert.doesNotMatch(d.posted[0].body, new RegExp(prev));
});

test("reconcile (review R1): backlog and a differently titled blocked gate issue are both covered", () => {
  const d = reconcileDeps([
    deployIssue("CHE-23", { status: "backlog", title: `C00 deploy ${target}`, description: "" }),
    deployIssue("CHE-24", { status: "blocked", title: "Release gate", description: `C00 deploy target commit ${target}` }),
  ]);
  const out = reconcileSupersededDeployIssues(d);
  assert.deepEqual(out.notified.sort(), ["CHE-23", "CHE-24"]);
});

test("reconcile (review R1): the marker names the environment, posts once and is recognised on rerun", () => {
  const issues = [deployIssue("CHE-25")];
  const first = reconcileDeps(issues);
  reconcileSupersededDeployIssues(first);
  assert.equal(first.posted.length, 1);
  assert.ok(first.posted[0].body.startsWith(`<!-- deploy-superseded env=${ENV} sha=${target} -->`));
  const again = reconcileDeps(issues, { comments: () => JSON.stringify([comment(first.posted[0].body)]) });
  reconcileSupersededDeployIssues(again);
  assert.equal(again.posted.length, 0);
});

test("reconcile (live false positives): a C00 deploy mention elsewhere does not scope a quoted SHA", () => {
  const d = reconcileDeps([
    deployIssue("CHE-26", { title: "chore(upstream): v0.13.0 sync", description: `Roll out so that the C00 deploy can run.\nC = \`${target}\` = merge commit of a PR.` }),
    deployIssue("CHE-27", { title: "feat(action-card): render the card", description: `Later C00 deploy.\nApproved design merge SHA ${target}.` }),
  ]);
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 0);
});

test("reconcile (review R2): the shapes of CHE-10580 and CHE-10699 resolve to the explicit C, not the merge-history commit", () => {
  const merge = sha("7");
  const d = reconcileDeps([
    deployIssue("CHE-10580", { status: "blocked", title: "plan(upstream): v0.13.0 C00 deploy plan and cd-deploy re-enable card",
      description: `Receipt on M: P3-F1 fixed by PR #2253, merge commit \`${merge}\`.\nKeep kPx pending actual C rerun. Keep C ${target} unless authorized.` }),
    deployIssue("CHE-10699", { status: "in_progress", title: "chore(upstream): kPx revalidation on commit K for the v0.13.0 C00 deploy",
      description: `PR #2253 merged at merge commit \`${merge}\`.\n- **K = \`${sha("5")}\`** (merge commit of PR #2254).\n- **C = \`${target}\`** (deploy candidate, merge commit of PR #2269).` }),
  ]);
  const out = reconcileSupersededDeployIssues(d);
  assert.deepEqual(out.notified.sort(), ["CHE-10580", "CHE-10699"]);
  for (const n of d.posted) assert.match(n.body, new RegExp(`env=${ENV} sha=${target}`));
});

test("reconcile (review R2): two different explicit targets are skipped as ambiguous", () => {
  const d = reconcileDeps([deployIssue("CHE-30", { title: "C00 deploy plan", description: `C = ${target}\nC = ${sha("6")}` })]);
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 0);
});

test("reconcile (review R2): an adoption readback never triggers a notice", () => {
  const d = reconcileDeps([
    deployIssue("CHE-12724", { status: "backlog", title: "CLI/daemon readback on C00: CHE-12338",
      description: `Read back the CLI for parent CHE-12338 (adoption of C00 deploy \`${target}\`).` }),
    deployIssue("CHE-31", { title: "C00 deploy plan", description: `Adoption of C00 deploy \`${sha("6")}\` already done.` }),
  ]);
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 0);
});

test("reconcile (round 3): the env marker suppresses a rerun for its own target only", () => {
  const same = reconcileDeps([deployIssue("CHE-32")], { comments: () => JSON.stringify([comment(`<!-- deploy-superseded env=${ENV} sha=${target} -->`)]) });
  reconcileSupersededDeployIssues(same);
  assert.equal(same.posted.length, 0);
  const otherEnv = reconcileDeps([deployIssue("CHE-33")], { comments: () => JSON.stringify([comment(`<!-- deploy-superseded env=staging sha=${target} -->`)]) });
  reconcileSupersededDeployIssues(otherEnv);
  assert.equal(otherEnv.posted.length, 1, "another environment's marker does not suppress");
});

test("reconcile (round 3): a plan that mentions readback keeps its explicit target over a later merge commit", () => {
  const merge = sha("b");
  const d = reconcileDeps([
    deployIssue("CHE-34", { title: "C00 deploy plan", description: `Target commit ${target} then verify readback.\nMerge commit ${merge}` }),
    deployIssue("CHE-35", { title: "C00 deploy plan and readback", description: `Target commit ${target}.\nMerge commit ${merge}` }),
  ]);
  const out = reconcileSupersededDeployIssues(d);
  assert.deepEqual(out.notified.sort(), ["CHE-34", "CHE-35"]);
  for (const n of d.posted) {
    assert.match(n.body, new RegExp(`sha=${target}`));
    assert.doesNotMatch(n.body, new RegExp(merge));
  }
});

test("reconcile (round 3): an unclear explicit target is never replaced by a merge commit", () => {
  const d = reconcileDeps([
    deployIssue("CHE-36", { title: "C00 deploy plan", description: `C = ${target}\nC = ${sha("6")}\nMerge commit ${sha("b")}` }),
  ]);
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 0);
});

test("reconcile (round 4): a direct deploy title stays eligible when the description names a previous target", () => {
  const prev = sha("6");
  const d = reconcileDeps([
    deployIssue("CHE-37", { title: `C00 deploy ${target}`, description: `Previous target commit ${prev}` }),
  ]);
  const out = reconcileSupersededDeployIssues(d);
  assert.deepEqual(out.notified, ["CHE-37"]);
  assert.match(d.posted[0].body, new RegExp(`sha=${target}`));
  assert.doesNotMatch(d.posted[0].body, new RegExp(prev));
});

test("reconcile (round 4): a previous target plus only a merge commit is skipped", () => {
  const d = reconcileDeps([
    deployIssue("CHE-38", { title: "C00 deploy plan", description: `Previous target commit ${sha("6")}\nMerge commit ${target}` }),
  ]);
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 0);
});

test("reconcile: closed statuses are never read as open", () => {
  const d = reconcileDeps([deployIssue("CHE-6", { status: "done" }), deployIssue("CHE-8", { status: "cancelled" })]);
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 0);
});

test("reconcile: --dry-run plans the notice and writes nothing", () => {
  const d = reconcileDeps([deployIssue("CHE-10580")], { dry: true });
  const out = reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 0);
  assert.deepEqual(out.planned, ["CHE-10580"]);
  assert.match(out.log.join("\n"), /dry run.*CHE-10580/);
});

test("reconcile: an API error is logged and skipped, never thrown, and later issues still run", () => {
  let calls = 0;
  const d = reconcileDeps([deployIssue("CHE-10"), deployIssue("CHE-11")], {
    compare: () => { if (++calls === 1) throw new Error("boom"); return { status: "ahead", ahead_by: 1, behind_by: 0 }; },
  });
  const out = reconcileSupersededDeployIssues(d);
  assert.deepEqual(d.posted.map((n) => n.identifier), ["CHE-11"]);
  assert.match(out.log.join("\n"), /warning.*CHE-10.*boom/);

  const bad = reconcileDeps([deployIssue("CHE-12")], { listOpen: () => "not json" });
  assert.doesNotThrow(() => reconcileSupersededDeployIssues(bad));
  assert.equal(bad.posted.length, 0);
});

test("reconcile: a failing comment read skips the issue rather than risking a duplicate", () => {
  const d = reconcileDeps([deployIssue("CHE-13")], { comments: () => { throw new Error("down"); } });
  reconcileSupersededDeployIssues(d);
  assert.equal(d.posted.length, 0);
});

test("reconcile: the same target compared once and posts are capped per run", () => {
  const many = Array.from({ length: 30 }, (_, i) => deployIssue(`CHE-${100 + i}`));
  let compares = 0;
  const d = reconcileDeps(many, { compare: () => (compares++, { status: "ahead", ahead_by: 3, behind_by: 0 }) });
  reconcileSupersededDeployIssues(d);
  assert.equal(compares, 1);
  assert.equal(d.posted.length, 20);
});
