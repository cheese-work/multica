-- CHE-12441: ListNextTurnPREvents and MarkStartedPREventsDelivered read only
-- the events still waiting for a wake (accepted, next_turn, notified), but with
-- no index on those statuses every bridge tick read the whole issue_pr_event
-- history (C00: about 7.8 full scans a minute, most of the rows delivered or
-- superseded). This partial index holds only the waiting events of the kinds
-- the fallback can select, in the order ListNextTurnPREvents walks them.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_issue_pr_event_next_turn_pending
    ON issue_pr_event (observed_at, id)
    WHERE status IN ('accepted', 'next_turn', 'notified')
      AND kind NOT IN ('draft', 'ready', 'merged');
