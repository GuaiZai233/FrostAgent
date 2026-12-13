import assert from 'node:assert/strict';
import { Buffer } from 'node:buffer';
import test from 'node:test';
import { runInNewContext } from 'node:vm';
import { assemble } from './artifact.mjs';

const { packages } = await assemble();
const header = { protocolVersion: 1, requestId: 'test' };
const success = (data) => ({ ...header, ok: true, data });
const failure = {
  ...header,
  ok: false,
  error: {
    code: 'runtime_failed',
    message: 'Runtime failed',
    retryable: false,
  },
};
const entry = (id, overrides = {}) => ({
  id,
  keywords: ['开心'],
  description: '',
  weight: 1,
  ...overrides,
});
const invocation = (args, extra = {}) => ({
  name: 'send_sticker',
  activity: '10',
  confirm: false,
  args: JSON.stringify(args),
  ...extra,
});

// Run the actual Cordis bundle. The fake Host supplies only trusted metadata
// and records requests; it never turns a preparation into a delivery receipt.
function load(filename = 'sticker.json', random = 0.5) {
  const pkg = JSON.parse(packages[filename]);
  const dispatch = runInNewContext(
    `${pkg['main.js']}\nMath.random = () => ${random}; P8.dispatch;`,
  );
  const calls = [];
  async function run(method, payload = {}, respond = () => success('')) {
    const wire = JSON.stringify({
      ...header,
      method,
      payload: JSON.stringify(payload),
    });
    return JSON.parse(
      await dispatch(wire, (request) => {
        const { method, payload, ...rest } = JSON.parse(request);
        calls.push({ method, payload: JSON.parse(payload), ...rest });
        return JSON.stringify(respond(method, JSON.parse(payload)));
      }),
    );
  }
  async function json(method, payload) {
    const result = await run(method, payload);
    assert.equal(result.ok, true);
    return JSON.parse(result.data);
  }
  async function policy(event, extra = {}) {
    return json('policy', {
      event,
      activity: '10',
      mode: 'bot_turns',
      attempts: 0,
      enforcing: false,
      ...extra,
    });
  }
  return { run, json, calls, policy };
}

function library(entries, pageSize = 32) {
  return (method, { offset }) => {
    if (method === 'messages.send') return success('');
    return success(
      JSON.stringify({
        entries: entries.slice(offset, offset + pageSize),
        more: offset + pageSize < entries.length,
      }),
    );
  };
}

for (const name of ['sticker.json', 'sticker-upgrade.json']) {
  test(`${name}: Cordis registration, scoped tools and subscriptions retire together`, async () => {
    const { run, json, calls } = load(name);
    const invoke = invocation({ id: 'sample' });
    assert.deepEqual(await run('invoke', invoke), failure);
    const { tools, guidance, resumeSummaries } = await json('start');
    assert.equal(resumeSummaries, true);
    assert.deepEqual(
      tools.map(({ name }) => name),
      ['send_sticker', 'steal_sticker'],
    );
    assert.match(guidance, /send_sticker\(query\).*send_sticker\(id\)/);
    assert(tools[0].description.endsWith(guidance));
    assert.deepEqual(Object.keys(tools[0].parameters.properties), [
      'query',
      'id',
    ]);
    assert.equal(tools[0].parameters.required, undefined);
    assert.equal(tools[1].parameters.additionalProperties, false);
    assert.equal(tools[1].parameters.properties.sticker_index.minimum, 0);
    assert.deepEqual(await run('start'), failure);
    assert.deepEqual(await run('invoke', { ...invoke, name: 'echo' }), failure);
    assert.deepEqual(await run('stop'), success('disposed'));
    for (const [method, payload] of [
      ['invoke', invoke],
      ['observe', { sample: 0 }],
      ['policy', { event: 'prepare' }],
      ['collected', { id: 'test', message_id: 'source', duplicate: false }],
    ])
      assert.deepEqual(await run(method, payload), failure);
    assert.deepEqual(calls, []);
  });
}

test('weighted selection spans pages; upgrade and rollback change policy, not library', async () => {
  const entries = [
    entry('older', { weight: 3 }),
    entry('irrelevant', { keywords: ['其他'] }),
    entry('newer', { keywords: null, description: '开心的猫' }),
    entry('disabled', { weight: 0 }),
  ];
  for (const [name, sample, selected, order] of [
    ['sticker.json', 0.25, 'older', ['older', 'newer']],
    ['sticker.json', 0.24, 'newer', ['older', 'newer']],
    ['sticker-upgrade.json', 0.25, 'newer', ['newer', 'older']],
    ['sticker.json', 0.25, 'older', ['older', 'newer']],
  ]) {
    const { run, calls } = load(name, sample);
    await run('start');
    const read = library(entries, 2);
    const result = await run(
      'invoke',
      invocation({ query: ' 开心 ' }, { confirm: true }),
      read,
    );
    const parsed = JSON.parse(result.data);
    assert.deepEqual(
      parsed.candidates.map(({ id }) => id),
      order,
    );
    assert.equal(parsed.truncated, undefined);
    assert.match(parsed.hint, /未发送/);
    assert.deepEqual(
      calls,
      [0, 2].map((offset) => ({
        ...header,
        method: 'stickers.read',
        payload: { offset },
      })),
    );
    assert.deepEqual(
      await run('invoke', invocation({ query: '开心' }), read),
      success(''),
    );
    assert.deepEqual(calls.at(-1), {
      ...header,
      method: 'messages.send',
      payload: { id: selected },
    });
    assert.equal(calls.length, 5);
    assert.deepEqual(
      await run(
        'invoke',
        invocation({ query: '开心', id: ' older ' }, { confirm: true }),
        read,
      ),
      success(''),
    );
    assert.deepEqual(calls.at(-1), {
      ...header,
      method: 'messages.send',
      payload: { id: 'older' },
    });
    assert.equal(calls.length, 6);
    await run('stop');
  }
});

test('confirmation respects UTF-8, escaped JSON and candidate budgets without sending', async () => {
  const { run, calls } = load();
  await run('start');
  for (const [count, description, expected] of [
    [20, 'ordinary', 20],
    [120, 'ordinary', 20],
    [1, '开心\u{1f642}'.repeat(1500), 1],
    [24, '<&>"\\\n\x01'.repeat(1600), null],
  ]) {
    const keywords =
      count === 1 ? Array(12).fill('开心' + '猫'.repeat(128)) : ['开心'];
    const entries = Array.from({ length: count }, (_, i) =>
      entry(`id-${i}`, { description, keywords }),
    );
    const result = await run(
      'invoke',
      invocation({ query: '开' }, { confirm: true }),
      library(entries, 3),
    );
    assert(Buffer.byteLength(result.data) <= 32768);
    const { candidates, truncated } = JSON.parse(result.data);
    assert.equal(!!truncated, count !== 20);
    if (expected) assert.equal(candidates.length, expected);
    else assert(candidates.length > 0 && candidates.length < 20);
    for (const [index, candidate] of candidates.entries()) {
      assert.equal(candidate.id, entries[index].id);
      assert(Buffer.byteLength(candidate.description) <= 2048);
      assert(candidate.description.isWellFormed());
      assert(candidate.keywords.length <= 8);
      assert(
        candidate.keywords.every(
          (word) => Buffer.byteLength(word) <= 128 && word.isWellFormed(),
        ),
      );
    }
  }
  assert(calls.every((call) => call.method === 'stickers.read'));
});

test('invalid, disabled, missing and denied sends do not retry or fabricate success', async () => {
  const { run, calls } = load();
  await run('start');
  for (const activity of ['0', '', '11', '-1', '1.5', 'bad']) {
    const result = await run(
      'invoke',
      invocation({ id: 'sample' }, { activity }),
    );
    assert.match(JSON.parse(result.data).error, /被禁用/);
  }
  assert.deepEqual(
    await run('invoke', invocation({ query: ' ' })),
    success('error:query cannot be empty'),
  );
  for (const input of [
    invocation({ id: '图'.repeat(1400) }),
    invocation({ message_id: 'x'.repeat(4050) }, { name: 'steal_sticker' }),
  ]) {
    assert.deepEqual(
      await run('invoke', input),
      success('error:invalid args: sticker reference is too long'),
    );
  }
  assert.equal(calls.length, 0);
  assert.deepEqual(
    await run('invoke', invocation({ query: 'sad' }), library([])),
    success('{"error":"查无此词条"}'),
  );
  const send = invocation({
    id: 'missing',
    target: 'elsewhere',
    path: 'untrusted',
  });
  const missing = '{"error":"指定表情包不存在或不可用"}';
  assert.deepEqual(
    await run('invoke', send, () => success(missing)),
    success(missing),
  );
  assert.deepEqual(calls.at(-1).payload, { id: 'missing' });
  for (const response of [
    failure,
    { ...success(''), requestId: 'stale' },
    success(null),
  ]) {
    assert.deepEqual(await run('invoke', send, () => response), failure);
  }
  assert.deepEqual(
    await run('invoke', invocation({ query: '开心' }), () =>
      success('{"entries":[],"more":true}'),
    ),
    failure,
  );
  assert.equal(calls.length, 6);
});

test('group sampling and explicit collection use one duplicate/summary policy even when sends are disabled', async () => {
  const { run, json, calls } = load();
  await run('start');
  const policy = { increment: true, summarize: true };
  for (const sample of [0, 0.25, 0.2501, 0.9])
    assert.deepEqual(await json('observe', { sample }), {
      collect: sample <= 0.25,
      ...policy,
    });
  assert.deepEqual(await run('observe', { sample: -1 }), failure);
  const collect = (args) =>
    invocation(args, { name: 'steal_sticker', activity: '0' });
  for (const args of [
    { url: 'untrusted' },
    { sticker_index: -1 },
    { sticker_index: 0.5 },
    { message_id: 42 },
  ]) {
    assert.match((await run('invoke', collect(args))).data, /^error:/);
  }
  assert.deepEqual(calls, []);
  assert.deepEqual(await run('invoke', collect({}), () => failure), failure);
  assert.deepEqual(
    await run('invoke', collect({ message_id: ' source ', sticker_index: 2 })),
    success(''),
  );
  assert.deepEqual(
    calls.map(({ method, payload }) => [method, payload]),
    [
      ['stickers.collect', { message_id: '', sticker_index: 0, ...policy }],
      [
        'stickers.collect',
        { message_id: 'source', sticker_index: 2, ...policy },
      ],
    ],
  );
  assert.deepEqual(await run('collected', { id: 'sample' }), failure);
  for (const duplicate of [false, true]) {
    const receipt = await json('collected', {
      id: 'sample',
      message_id: 'source',
      duplicate,
    });
    assert.deepEqual(receipt, {
      success: true,
      sticker_id: 'sample',
      message_id: 'source',
      duplicate,
      message: duplicate
        ? 'sticker already existed; weight incremented'
        : 'sticker collected and queued for summary',
    });
  }
  assert.equal(calls.length, 2);
});

test('quota is per activation, counts only the selected ingress, and pairs only due adjacent tools', async () => {
  const { run, policy } = load();
  const other = load();
  await run('start');
  await other.run('start');
  const pair = { tool: 'send_message', next: 'send_sticker' };
  for (let i = 0; i < 4; i++) await policy('bot_turns');
  await policy('all_messages');
  await policy('ack');
  const optional = await policy('prepare');
  assert.match(optional.prompt, /还剩 1 个 Bot 对话轮次/);
  assert.equal(optional.pair, false);
  assert.equal((await policy('pair', pair)).pair, false);
  await policy('bot_turns');
  assert.match(
    (await other.policy('prepare')).prompt,
    /还剩 5 个 Bot 对话轮次/,
  );
  const due = await policy('prepare');
  assert.equal(due.enforcing, true);
  assert.equal(due.pair, true);
  assert.match(due.enforcement, /ignore_enforce_sticker/);
  assert.equal((await policy('pair', pair)).pair, true);
  assert.equal((await policy('pair', { ...pair, next: '' })).pair, false);
  assert.match((await policy('delivery')).block, /额度已到期/);
  assert.deepEqual(await policy('delivery', { sticker: true }), {});
  assert.equal(
    (await policy('silence', { enforcing: true })).block,
    due.enforcement,
  );
  assert.equal((await policy('reply', { silent: true })).retry, undefined);
  assert.equal((await policy('reply', { willSend: true })).retry, true);
  assert.equal(
    (await policy('reply', { sticker: true, enforcing: true })).retry,
    undefined,
  );
  assert.equal((await policy('prepare')).enforcing, true);
  await policy('ack', { sticker: true });
  assert.deepEqual(await policy('batch', { enforcing: true, attempts: 2 }), {
    attempts: 0,
    enforcing: false,
  });
  const all = { mode: 'all_messages' };
  await policy('bot_turns', all);
  await policy('all_messages', all);
  assert.match((await policy('prepare', all)).prompt, /还剩 4 条传入消息/);
  assert.match(
    (await policy('prepare', { ...all, activity: '1' })).prompt,
    /还剩 50 条传入消息/,
  );
  assert.deepEqual(await policy('prepare', { activity: '0' }), {
    attempts: 0,
    enforcing: false,
    pair: false,
  });
  await run('stop');
  await run('start');
  assert.match((await policy('prepare')).prompt, /还剩 5 个 Bot 对话轮次/);
});

test('explicit marker or third failed attempt grants two ordinary ACKs of grace', async () => {
  for (const marker of [false, true]) {
    const { run, policy } = load();
    await run('start');
    for (let i = 0; i < 5; i++) await policy('bot_turns');
    let state = await policy('prepare');
    if (!marker) {
      state = await policy('reply', { ...state, silent: true });
      assert.deepEqual(state, { attempts: 1, enforcing: true, retry: true });
      state = await policy('batch', { ...state, conflict: true });
      assert.deepEqual(state, { attempts: 2, enforcing: true, retry: true });
    }
    const forgiven = await policy(marker ? 'reply' : 'batch', {
      ...state,
      marker,
    });
    assert.equal(forgiven.retry, true);
    assert.equal(forgiven.enforcing, false);
    assert.match(forgiven.reply, /宽容/);
    await policy('bot_turns');
    const grace = await policy('prepare');
    assert.match(grace.prompt, /还剩 2 轮回复/);
    assert.equal(grace.pair, false);
    await policy('ack');
    assert.match((await policy('prepare')).prompt, /还剩 1 轮回复/);
    await policy('ack');
    assert.equal((await policy('prepare')).enforcing, true);
  }
});
