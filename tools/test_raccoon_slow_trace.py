import json
import unittest
from raccoon_slow_trace import summarize


class SlowTraceTests(unittest.TestCase):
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
