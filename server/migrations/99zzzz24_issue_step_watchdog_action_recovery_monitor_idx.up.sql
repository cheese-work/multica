-- CHE-11668: partial index restricted to active protocol-owned recovery rows
-- so the 15s transport sweeper monitors delivered tasks and pending recovery
-- claims without scanning historical ledger or notice debt.
CREATE INDEX CONCURRENTLY IF NOT EXISTS issue_step_watchdog_action_recovery_monitor_idx
    ON issue_step_watchdog_action (created_at ASC, id ASC)
    WHERE action = 'recover'
      AND details->>'protocol' = 'idle_guard_recovery_v1'
      AND outcome IN ('claimed', 'monitoring_task');
