import { test } from 'node:test';
import assert from 'node:assert/strict';
import { hiChat, longChat, observe, completeLongStream, evaluate } from './raccoon_long_stream_probe.mjs';
const encode = s => Buffer.from(s);

test('first complete text event, not comment, role, reasoning or partial TCP read', async () => {
  let at = 0;
  async function* stream() {
    at = 5; yield encode(': heartbeat\r\n\r\ndata: {"choices":[{"delta":{"role":"assistant"}}]}\r\n\r\n');
    at = 10; yield encode('data: {"choices":[{"delta":{"reasoning_content":"reason"}}]}\n\n');
    at = 15; yield encode('data: {"choices":[{"delta":{"content":" "}}]}\n\n');
    at = 20; yield encode('data: {"choices":[{"delta":{"content":');
    at = 35; yield encode('"first"}}]}\n');
    at = 50; yield encode('\n');
    at = 1000; yield encode('data: {"choices":[{"delta":{"content":"last"},"finish_reason":"stop"}]}\n\n');
    at = 1002; yield encode('data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":4}}}\n\ndata: [DONE]\n\n');
  }
  const m = await observe(stream(), () => at);
  assert.equal(m.first_read_ms, 5); assert.equal(m.first_event_ms, 5); assert.equal(m.data_events, 6);
  assert.equal(m.first_comment_ms, 5); assert.equal(m.first_reason_ms, 10); assert.equal(m.first_text_ms, 50);
  assert.equal(m.last_text_ms, 1000); assert.equal(m.done_ms, 1002); assert.equal(m.delivery_windows, 2);
  assert.deepEqual(m.usage, { input: 10, output: 2, cache: 4 }); assert.equal(evaluate(m).passed, false);
});
test('hi can finish in one event; early zero usage is visible even with a valid trailer', async () => {
  const req = hiChat();
  assert.deepEqual(req.messages, [{ role: 'user', content: 'hi' }]);
  assert.equal(req.stream, true); assert.equal(req.stream_options.include_usage, true);
  assert.equal(req.reasoning_effort, undefined);
  const answer = 'data: {"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}],"usage":{"completion_tokens":4}}\n\ndata: [DONE]\n\n';
  const zero = 'data: {"choices":[],"usage":{"completion_tokens":0}}\n\n';
  for (const prefix of ['', zero]) {
    const m = await observe([encode(prefix + answer)], () => 1000);
    assert.equal(m.first_usage.output, prefix ? 0 : 4);
    assert.equal(m.usage.output, 4);
    assert.equal(evaluate(m, true).passed, !prefix);
    assert.equal(evaluate(m).passed, false);
  }
});
test('do not hide a zero trailer, truncated response, or stream error', async () => {
  const real = 'data: {"choices":[{"delta":{"content":"hello"}}],"usage":{"prompt_tokens":10,"completion_tokens":2}}\n\n';
  for (const [ending, output, error, done] of [['',2,false,null],['data: {"usage":{"prompt_tokens":0,"completion_tokens":0}}\n\ndata: [DONE]\n\n',0,false,1],['event: error\ndata: {}\n\n',2,true,null]]) {
    const m = await observe([encode(real + ending)], () => 1); assert.equal(m.usage.output, output); assert.equal(m.error, error); assert.equal(m.done_ms, done); assert.equal(evaluate(m).passed, false);
  }
});
test('large multi-turn payload and long-output gate are distinct from latency SLO', () => {
  const x = longChat(); assert.equal(x.messages.length, 18); assert.equal(x.reasoning_effort, 'max'); assert.ok(JSON.stringify(x).length > 400000);
  const metrics = { error:false,done_ms:60010,finish:'stop',first_text_ms:3000,last_text_ms:60000,text_chars:5000,delivery_windows:150,usage:{input:100000,output:1000} };
  assert.deepEqual(evaluate(metrics), {stream_complete:true,first_text_within_2s:false,passed:false});
  assert.ok(evaluate({...metrics,first_text_ms:2000}).passed); assert.equal(evaluate({...metrics,first_text_ms:2001}).passed,false);
  assert.equal(evaluate({...metrics,first_text_ms:null}).first_text_within_2s,false);
  assert.equal(completeLongStream({...metrics,last_text_ms:3005}),false); assert.equal(completeLongStream({...metrics,usage:{input:120000,output:23}}),false);
});

test('only dispatched reasoning text signals progress, including CR and fragmented CRLF', async () => {
  let at = 0;
  async function* stream() {
    at = 5; yield encode('data: {"choices":[{"delta":{"thinking":true,"reasoning_content":" "}}]}\r\r');
    at = 10; yield encode('data: {"choices":[\r');
    at = 20; yield encode('\ndata: {"delta":{"reasoning_summary":"sample"}}]}\r');
    at = 25; yield encode('\n\r'); // CR is already a complete blank line
    at = 34300; yield encode('\ndata: {"choices":[{"delta":{"content":"answer"}}]}\r\r');
    at = 34800; yield encode('data: [DONE]\r\r');
  }
  const m = await observe(stream(), () => at);
  assert.equal(m.reason_events, 1); assert.equal(m.first_reason_ms, 25); assert.equal(m.first_reason_or_text_ms, 25);
  assert.equal(m.first_text_ms, 34300); assert.equal(m.done_ms, 34800);
  assert.equal(evaluate(m).first_text_within_2s, false);
});
