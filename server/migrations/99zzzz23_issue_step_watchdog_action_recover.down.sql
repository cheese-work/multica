-- Down is intentionally a non-destructive no-op (CHE-11667): preserve 'recover' rows,
-- issue_step_watchdog_action_occurrence_uidx, and historical ledger evidence on rollback.
SELECT 1;
