SET LOCAL lock_timeout = '2s';

-- Person-signed write of a protected-path policy (CHE-13171): a new assertion
-- purpose, bound to the workspace, the policy name, the policy before and the
-- policy after.
ALTER TABLE passkey_assertion_challenge DROP CONSTRAINT IF EXISTS passkey_assertion_challenge_purpose_check;
ALTER TABLE passkey_assertion_challenge ADD CONSTRAINT passkey_assertion_challenge_purpose_check
    CHECK (purpose IN ('decision_approve', 'passkey_revoke', 'gate_change', 'passkey_enroll', 'decision_answer', 'guard_policy_change', 'protected_path_policy_change'));
