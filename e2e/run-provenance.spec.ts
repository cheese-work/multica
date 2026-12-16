import { test, expect } from "@playwright/test";
import pg from "pg";
import { createTestApi } from "./helpers";

test("issue run rows render host, runtime, model, reasoning and preset provenance", async ({ page }) => {
  const api = await createTestApi();
  const db = new pg.Client(process.env.DATABASE_URL);
  await db.connect();
  let runtimeId = "";
  let agentId = "";
  try {
    const workspace = (await api.getWorkspaces())[0]!;
    const userId = (await db.query('SELECT id FROM "user" WHERE email=$1', [api.getEmail()])).rows[0].id;
    const issue = await api.createIssue("Run provenance strip");

    runtimeId = (await db.query(`
      INSERT INTO agent_runtime (workspace_id,name,runtime_mode,provider,status,device_info,metadata,owner_id)
      VALUES ($1,'Provenance runtime','cloud','test','offline','prov-host-1','{}',$2) RETURNING id
    `, [workspace.id, userId])).rows[0].id;
    agentId = (await db.query(`
      INSERT INTO agent (workspace_id,name,description,instructions,runtime_mode,runtime_config,runtime_id,visibility,permission_mode,max_concurrent_tasks,owner_id)
      VALUES ($1,'Provenance agent','','','cloud','{}',$2,'private','private',1,$3) RETURNING id
    `, [workspace.id, runtimeId, userId])).rows[0].id;
    // Legacy-style run: no claimed/applied model columns; model falls back to the agent's.
    await db.query("UPDATE agent SET model='prov-model-x' WHERE id=$1", [agentId]);
    await db.query(`
      INSERT INTO agent_task_queue (agent_id,runtime_id,issue_id,status,result,started_at,completed_at)
      VALUES ($1,$2,$3,'completed',$4,now()-interval '1 minute',now())
    `, [agentId, runtimeId, issue.id, JSON.stringify({ comment: "done", session_id: "prov-session" })]);

    await page.setViewportSize({ width: 1440, height: 900 });
    await page.addInitScript((token) => {
      localStorage.setItem("multica_token", token!);
      localStorage.setItem("multica:chat:isOpen", "false");
    }, api.getToken());
    const runs = page.waitForResponse((r) => new URL(r.url()).pathname.endsWith(`/issues/${issue.id}/task-runs`));
    await page.goto(`/${workspace.slug}/issues/${issue.identifier}`);
    const body = await (await runs).json();
    expect(body[0].provenance).toMatchObject({
      runtime_name: "Provenance runtime",
      host_name: "prov-host-1",
      model: "prov-model-x",
      preset_name: "default",
    });

    const strip = page.getByTestId("run-provenance").first();
    await expect(strip).toBeVisible();
    await expect(strip).toContainText("Provenance runtime");
    await expect(strip).toContainText("prov-model-x");
    await expect(strip).toContainText("preset: default");
    await page.screenshot({ path: "test-results/run-provenance.png" });

    // Live refresh: realtime events carry identifiers only, so a new run must
    // appear (with provenance) through the client's access-controlled refetch,
    // with no page reload.
    const before = await page.getByTestId("run-provenance").count();
    const refetch = page.waitForResponse((r) => new URL(r.url()).pathname.endsWith(`/issues/${issue.id}/task-runs`));
    await api.updateIssue(issue.id, { assignee_type: "agent", assignee_id: agentId });
    const live = await (await refetch).json();
    expect(live.length).toBeGreaterThan(before);
    expect(live.every((r: { provenance?: { runtime_name?: string } }) => r.provenance?.runtime_name === "Provenance runtime")).toBe(true);
    await expect.poll(() => page.getByTestId("run-provenance").count()).toBeGreaterThan(before);
    await page.screenshot({ path: "test-results/run-provenance-live.png" });
  } finally {
    await api.cleanup();
    if (agentId) await db.query("DELETE FROM agent_task_queue WHERE agent_id=$1", [agentId]);
    if (agentId) await db.query("DELETE FROM agent WHERE id=$1", [agentId]);
    if (runtimeId) await db.query("DELETE FROM agent_runtime WHERE id=$1", [runtimeId]);
    await db.end();
  }
});
