"""Summarize existing slow Raccoon gateway logs, without copying account IDs, URLs or payloads."""
import argparse
from collections import deque
import json
import sys


FIELDS = (
    'selection_ms', 'account_slot_ms', 'switch_count', 'pre_forward_ms', 'forward_ms',
    'credential_ms', 'retry_credential_ms', 'dispatch_count', 'dispatch_start_ms',
    'dispatch_to_conn_ms', 'conn_to_upload_ms', 'response_start_ms', 'headers_at_ms', 'forward_first_read_ms',
    'upstream_headers_ms', 'upstream_post_upload_headers_ms', 'forward_first_data_ms',
    'forward_first_token_ms', 'forward_first_output_flush_ms', 'forward_first_text_flush_ms', 'input_tokens',
    'output_tokens', 'cache_read_tokens', 'request_bytes',
)


def summarize(line, minimum):
    try:
        event = json.loads(line)
        if isinstance(event, dict) and isinstance(event.get('log'), str):  # Docker json-file wrapper
            event = json.loads(event['log'])
    except (ValueError, TypeError, RecursionError):
        return None
    if not isinstance(event, dict):
        return None
    kinds = [event.get(k) for k in ('msg', 'message', 'event')]
    probe = 'raccoon.probe_timing' in kinds
    if not probe and 'raccoon.stream_timing' not in kinds:
        return None
    out = {k: event[k] for k in FIELDS if type(event.get(k)) is int and 0 <= event[k] < 2**63}
    first = out.get('forward_first_token_ms')
    observed = out.get('forward_first_text_flush_ms', first if first is not None else out.get('forward_ms'))
    if observed is None or out.get('pre_forward_ms', 0) + observed < minimum:
        return None
    if probe:
        out['account_test'] = True
    for name in ('saw_first_token', 'connection_reused', 'stream', 'upstream_decompressed'):
        if type(event.get(name)) is bool:
            out[name] = event[name]
    flushed = out.get('forward_first_output_flush_ms')
    if first is not None and flushed is not None and flushed >= first:
        out['first_token_to_local_flush_ms'] = flushed - first
    # Missing observations are not zero. This metric stops at the gateway's
    # local writer, not at the user's reverse proxy or visual client.
    return out


def main():
    args = argparse.ArgumentParser(description=__doc__)
    args.add_argument('--min-ms', type=int, default=25000, help='minimum time to first text flush (older logs: first token, or duration if no token was seen) (default: 25000)')
    args.add_argument('--limit', type=int, default=5, help='emit the last N matching observations (default: 5)')
    cfg = args.parse_args()
    if cfg.min_ms < 0 or not 1 <= cfg.limit <= 1000:
        args.error('min-ms must be nonnegative; limit must be 1 to 1000')
    last = deque(maxlen=cfg.limit)
    for line in sys.stdin:
        result = summarize(line, cfg.min_ms)
        if result is not None:
            last.append(result)
    for event in last:
        print(json.dumps(event, separators=(',', ':')))
    if not last:
        print('No matching structured Raccoon timing event was found; this is not evidence that no slow requests occurred.', file=sys.stderr)
        return 1
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
