SET ROLE planext4u_identity_owner;
CREATE INDEX account_deletion_identity_history_idx
    ON identity.account_deletion_requests (identity_id, requested_at DESC, id DESC);
RESET ROLE;
