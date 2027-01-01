-- v0.2.58 treated an HTTP 403 as a permanent denial without retaining the
-- upstream reason. Require verification of this login before serving traffic.
WITH restored AS (
    UPDATE accounts
       SET status = 'active', error_message = NULL, schedulable = TRUE,
           credentials = jsonb_set(credentials, '{raccoon_200109_pending}', to_jsonb(clock_timestamp()::text)),
           updated_at = NOW()
     WHERE platform = 'raccoon' AND type = 'oauth' AND deleted_at IS NULL
       AND status = 'error' AND NOT schedulable
       AND error_message = 'Raccoon upstream denied access (HTTP 403); scheduling disabled.'
       AND NOT (auto_pause_on_expired AND expires_at IS NOT NULL AND expires_at <= NOW())
       AND jsonb_typeof(credentials) = 'object'
    RETURNING id
)
INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
SELECT 'account_changed', id, NULL, NULL FROM restored;
