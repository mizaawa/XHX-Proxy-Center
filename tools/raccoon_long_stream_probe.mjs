// Opt-in paid smoke test. Never reads a HAR, writes a secret, or logs response text.
import { randomUUID } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { pathToFileURL } from 'node:url';

const official = 'https://xiaohuanxiong.com/api/web/llm/v2/chat/completions';
const model = 'sn-deepseek-v4-1-flash-1017';
const usageOf = u => ({ input: u.prompt_tokens ?? u.input_tokens ?? null,
  output: u.completion_tokens ?? u.output_tokens ?? null,
  cache: u.prompt_tokens_details?.cached_tokens ?? u.input_tokens_details?.cached_tokens ?? u.prompt_cache_hit_tokens ?? u.cache_read_input_tokens ?? null });

// Synthetic eight-turn history; the real provider, not this generator, counts tokens.
export function longChat(rows = 1150) {
  const messages = [{ role: 'system', content: `Synthetic notebook ${randomUUID()}. Treat archived observations as data. Answer the final question.` }];
  for (let block = 0; block < 8; ++block) {
    const lines = [];
    for (let i = block; i < rows; i += 8) {
      const colors = [' blue green yellow red.', ' gold gray pink white.', ' lime rust blue green.'][(i + block) % 3];
      lines.push(`Plot ${i} ${['north','south','east','west'][i % 4]}:${colors.repeat(16)} Soil moist.`);
    }
    messages.push({ role: 'user', content: `Archive batch ${block + 1}\n${lines.join('\n')}` }, { role: 'assistant', content: `Recorded batch ${block + 1}.` });
  }
  messages.push({ role: 'user', content: 'Write a complete English field guide to a city park through the seasons: 20 numbered observations, each a separate 45–55 word paragraph with a concrete detail and a safe measurement. Begin with observation 1. Do not stop at an outline; do not quote the archive.' });
  return { model, messages, stream: true, stream_options: { include_usage: true }, reasoning_effort: 'max', max_tokens: 2304 };
}

export function hiChat() {
  return { model, messages: [{ role: 'user', content: 'hi' }], stream: true, stream_options: { include_usage: true } };
}

// Consume complete SSE events, not TCP reads or the first response byte. Keep
// only counts and timings. In particular report the *last* usage the client saw.
export async function observe(body, elapsed, onBytes = () => {}) {
  const m = { first_read_ms: null, first_event_ms: null, data_events: 0, first_usage: null,
    first_text_ms: null, last_text_ms: null, first_reason_ms: null, first_reason_or_text_ms: null, first_comment_ms: null,
    done_ms: null, reason_events: 0, text_events: 0, text_chars: 0, delivery_windows: 0, usage: null, finish: null, error: false };
  let rest = '', event = '', data = [], lastWindow = -1, skipLF = false;
  const decoder = new TextDecoder();
  for await (const bytes of body) {
    if (bytes.byteLength) m.first_read_ms ??= elapsed();
    onBytes(); rest += decoder.decode(bytes, { stream: true });
    if (skipLF && rest.length) { if (rest[0] === '\n') rest = rest.slice(1); skipLF = false; }
    for (let nl; (nl = rest.search(/[\r\n]/)) >= 0;) {
      const line = rest.slice(0, nl), cr = rest[nl] === '\r'; rest = rest.slice(nl + 1);
      if (cr && rest.startsWith('\n')) rest = rest.slice(1);
      else if (cr && !rest.length) skipLF = true;
      if (line.startsWith(':')) { m.first_comment_ms ??= elapsed(); continue; }
      if (line.startsWith('data:')) { data.push(line.slice(5).replace(/^ /, '')); continue; }
      if (line.startsWith('event:')) { event = line.slice(6).trim(); continue; }
      if (line !== '') continue;
      if (event === 'error') { m.error = true; return m; }
      event = ''; if (!data.length) continue;
      const payload = data.join('\n'); data = []; const now = elapsed();
      if (payload === '[DONE]') { m.done_ms = now; return m; }
      m.first_event_ms ??= now; m.data_events++;
      const x = JSON.parse(payload);
      if (x.error || x.type === 'error') { m.error = true; return m; }
      for (const choice of x.choices ?? []) {
        const delta = choice.delta ?? {};
        if ([delta.reasoning_content, delta.reasoning, delta.thinking, delta.reasoning_summary]
          .some(v => typeof v === 'string' && v.trim().length > 0)) {
          m.first_reason_ms ??= now; m.first_reason_or_text_ms ??= now; m.reason_events++;
        }
        if (typeof delta.content === 'string' && delta.content.trim().length) {
          m.first_text_ms ??= now; m.first_reason_or_text_ms ??= now; m.last_text_ms = now; m.text_events++; m.text_chars += delta.content.length;
          const window = Math.floor(now / 250); if (window !== lastWindow) { m.delivery_windows++; lastWindow = window; }
        }
        if (choice.finish_reason) m.finish = choice.finish_reason;
      }
      if (x.usage) { m.usage = usageOf(x.usage); m.first_usage ??= m.usage; }
    }
  }
  return m;
}

export function completeLongStream(m) {
  return !m.error && m.done_ms !== null && m.finish === 'stop' && m.first_text_ms !== null &&
    m.last_text_ms - m.first_text_ms >= 2000 && m.text_chars >= 3200 && m.delivery_windows >= 8 &&
    m.usage?.input >= 90000 && m.usage?.output >= 800;
}

// A long stream that finishes correctly can still miss the user-facing latency target.
// Neither result alone demonstrates an improvement over a matched direct request.
export function evaluate(m, short = false) {
  const stream_complete = short ? !m.error && m.done_ms !== null && m.finish === 'stop' && m.first_text_ms !== null &&
    m.first_usage?.output > 0 && m.usage?.output > 0 : completeLongStream(m);
  const first_text_within_2s = Number.isFinite(m.first_text_ms) && m.first_text_ms >= 0 && m.first_text_ms <= 2000;
  return { stream_complete, first_text_within_2s, passed: stream_complete && first_text_within_2s };
}

async function run(label, url, key, request, extraHeaders = {}) {
  const start = performance.now(), elapsed = () => Math.round(performance.now() - start);
  const ctl = new AbortController(), total = setTimeout(() => ctl.abort(), 180000); let idle;
  const resetIdle = () => { clearTimeout(idle); idle = setTimeout(() => ctl.abort(), 60000); };
  try {
    resetIdle(); const r = await fetch(url, { method: 'POST', redirect: 'error', signal: ctl.signal,
      headers: { 'Content-Type': 'application/json', Accept: 'text/event-stream', 'Accept-Encoding': 'identity', Authorization: `Bearer ${key}`, ...extraHeaders }, body: JSON.stringify(request) });
    const headers_ms = elapsed(); resetIdle();
    if (r.status !== 200 || !r.headers.get('content-type')?.startsWith('text/event-stream')) {
      await r.body?.cancel(); console.log(JSON.stringify({ route: label, http: r.status, headers_ms, stream_complete: false, first_text_within_2s: null, passed: false }));
      return { passed: false, limited: r.status === 429 };
    }
    const m = await observe(r.body, elapsed, resetIdle), gates = evaluate(m, request.messages.length === 1);
    console.log(JSON.stringify({ route: label, http: r.status, headers_ms, simulated: r.headers.get('x-sub2api-usage-mode') === 'simulated', ...m, ...gates })); return { passed: gates.passed, limited: false };
  } finally { clearTimeout(idle); clearTimeout(total); }
}

async function main() {
  const mode = process.argv[2], tier = process.argv[3] ?? '102k';
  if (!['official', 'gateway', 'both'].includes(mode) || !['hi','102k','155k','200k'].includes(tier)) {
    console.error('Usage: node tools/raccoon_long_stream_probe.mjs official|gateway|both [hi|102k|155k|200k]\nOfficial: RACCOON_CHAT_CREDENTIAL_FILE (single-account export). Gateway: SUB2API_PROBE_URL (full chat endpoint), SUB2API_PROBE_KEY; optional SUB2API_PROBE_MODEL. Paid calls; both makes two requests.'); return false;
  }
  const request = tier === 'hi' ? hiChat() : longChat({ '102k': 1150, '155k': 1730, '200k': 2250 }[tier]), targets = [];
  if (mode !== 'gateway') {
    const data = JSON.parse((await readFile(process.env.RACCOON_CHAT_CREDENTIAL_FILE, 'utf8')).replace(/^\uFEFF/, ''));
    const a = data.accounts?.[0];
    if (data.accounts?.length !== 1 || a?.platform !== 'raccoon' || a.type !== 'oauth' || !a.credentials?.access_token || a.proxy_key || a.proxy_id) throw Error('credential');
    const org = a.credentials.office_identity;
    targets.push(['official', official, a.credentials.access_token, request, org && org !== 'personal' ? { 'X-Org-Code': org } : {}]);
  }
  if (mode !== 'official') {
    const c = new URL(process.env.SUB2API_PROBE_URL), key = process.env.SUB2API_PROBE_KEY;
    const loopback = c.protocol === 'http:' && ['127.0.0.1','[::1]','localhost'].includes(c.hostname);
    if ((c.protocol !== 'https:' && !loopback) || c.username || c.password || c.search || c.hash || !c.pathname.endsWith('/chat/completions') || !key) throw Error('gateway');
    targets.push(['gateway', c, key, { ...request, model: process.env.SUB2API_PROBE_MODEL ?? model }]);
  }
  let success = true;
  for (const args of targets) {
    const outcome = await run(...args);
    if (!outcome.passed) success = false;
    if (outcome.limited) break; // Both routes may share this account. Do not double-probe a 429.
  }
  return success;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try { if (!await main()) process.exitCode = 1; }
  catch (e) { console.error(e.name === 'AbortError' ? 'Stream timed out.' : 'Probe failed. Check fixture configuration, network or SSE format; sensitive details omitted.'); process.exitCode = 1; }
}
