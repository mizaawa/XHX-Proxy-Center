import json
import unittest
from raccoon_slow_trace import summarize


class SlowTraceTests(unittest.TestCase):
    def test_probe_and_gateway_comparison(self):
        safe = dict(credential_ms=10, dispatch_count=1, dispatch_start_ms=15, dispatch_to_conn_ms=100,
                    conn_to_upload_ms=5, upstream_post_upload_headers_ms=880, headers_at_ms=1000,
                    connection_reused=False, stream=True, response_start_ms=995, forward_first_read_ms=1020,
                    forward_first_token_ms=1100, upstream_decompressed=True)
        for name in ('raccoon.probe_timing', 'raccoon.stream_timing'):
            raw = dict(safe, msg=name, account_id=77, proxy_url='hidden', request_body='hidden',
                       retry_credential_ms='not-a-number', api_key='hidden')
            expected = dict(safe)
            if name == 'raccoon.probe_timing':
                expected['account_test'] = True
            self.assertEqual(summarize(json.dumps(raw), 0), expected)
            self.assertIsNone(summarize(json.dumps(raw), 5000))

    def test_allowlist_and_docker_wrapper(self):
        e = dict(msg='raccoon.stream_timing', pre_forward_ms=10, forward_first_token_ms=30001,
                 forward_first_output_flush_ms=30004, output_tokens=0, account_id=56,
                 authorization='fake-value', message_body={'anything': 'not exported'}, selection_ms=False)
        for line in (json.dumps(e), json.dumps({'log': json.dumps(e) + '\n'})):
            self.assertEqual(summarize(line, 30000), dict(pre_forward_ms=10, forward_first_token_ms=30001,
                forward_first_output_flush_ms=30004, output_tokens=0, first_token_to_local_flush_ms=3))

    def test_duration_of_success_is_not_slow_first(self):
        e = dict(message='raccoon.stream_timing', forward_first_token_ms=50, forward_ms=81000)
        self.assertIsNone(summarize(json.dumps(e), 25000))
        e.pop('forward_first_token_ms'); e['saw_first_token'] = False
        self.assertEqual(summarize(json.dumps(e), 25000), {'forward_ms': 81000, 'saw_first_token': False})

    def test_fast_reasoning_does_not_mask_late_text(self):
        e = dict(msg='raccoon.stream_timing', forward_first_token_ms=30, forward_first_text_flush_ms=32030, forward_ms=65000)
        self.assertEqual(summarize(json.dumps(e), 25000)['forward_first_text_flush_ms'], 32030)
        e['forward_first_text_flush_ms'] = 100
        self.assertIsNone(summarize(json.dumps(e), 25000))

    def test_malformed_or_unrelated_content_is_never_echoed(self):
        for line in ('not-json', '[]', '{"msg":"request","body":"raccoon.stream_timing"}', '{"log":"malformed"}'):
            self.assertIsNone(summarize(line, 0))


if __name__ == '__main__':
    unittest.main()
