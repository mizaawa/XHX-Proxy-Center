-- Only migrate the exact machine-written pre-0.2.39 quarantine. Do not
-- release traffic: the durable marker requires a successful same-login check.
WITH restored AS (
    UPDATE accounts
       SET status = 'active', error_message = NULL, schedulable = TRUE,
           credentials = jsonb_set(credentials, '{raccoon_200109_pending}', to_jsonb(clock_timestamp()::text)),
           updated_at = NOW()
     WHERE platform = 'raccoon' AND type = 'oauth' AND deleted_at IS NULL
       AND status = 'error' AND NOT schedulable
       AND error_message = 'Raccoon account restricted by upstream (200109). Wait for the official service to restore access, then explicitly re-enable; do not automatically retry.'
    RETURNING id
)
INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
SELECT 'account_changed', id, NULL, NULL FROM restored;
