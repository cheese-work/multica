-- pick_driver reads the cards that wait on a pick (CHE-7538).
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_card_ref_pick_pending
 ON card_ref (updated_at)
 WHERE status = 'pick_pending';
