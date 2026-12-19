import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { cp, mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { execPath } from 'node:process';
import test from 'node:test';
import { runInNewContext } from 'node:vm';
import { build } from 'esbuild';
import { assemble, manifest } from './artifact.mjs';

const { packages } = await assemble();
const trustPath = join(
  import.meta.dirname,
  '../../internal/plugins/artifacts/trust.json',
);
const trust = JSON.parse(await readFile(trustPath, 'utf8'));

test('full UTF-8 packages match the reviewed digests', () => {
  assert.deepEqual(Object.keys(packages), [
    'bundled.json',
    'local.json',
    'local-upgrade.json',
    'sticker.json',
    'sticker-upgrade.json',
  ]);
  for (const [name, bytes] of Object.entries(packages)) {
    assert.equal(createHash('sha256').update(bytes).digest('hex'), trust[name]);
    assert(!bytes.includes('\r'));
    assert(!bytes.includes(import.meta.dirname));
  }
});

test('a relocated CRLF checkout rebuilds identically; normal build never blesses changed code', async (t) => {
  const root = await mkdtemp(join(import.meta.dirname, '.build-test-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const sdk = join(root, 'libs/frostagent-core');
  const output = join(root, 'internal/plugins/artifacts');
  await mkdir(output, { recursive: true });
  await mkdir(sdk, { recursive: true });
  for (const path of [
    'package.json',
    'tsconfig.json',
    'artifact.mjs',
    'build.mjs',
    'src',
    'examples',
  ]) {
    await cp(join(import.meta.dirname, path), join(sdk, path), {
      recursive: true,
    });
  }
  const entry = join(sdk, 'examples/local/main.ts');
  const original = (await readFile(entry, 'utf8')).replaceAll(/\r?\n/g, '\r\n');
  await writeFile(entry, original);
  const pinned = join(output, 'trust.json');
  await cp(trustPath, pinned);
  const build = () =>
    execFileSync(execPath, [join(sdk, 'build.mjs')], { stdio: 'pipe' });
  build();
  for (const [name, bytes] of Object.entries(packages)) {
    assert.equal(await readFile(join(output, name), 'utf8'), bytes);
  }
  await writeFile(entry, original.replace('echoTool()', 'echoTool(true)'));
  assert.throws(build, /Artifact digests differ/);
  assert.deepEqual(await readFile(pinned), await readFile(trustPath));
  assert.equal(
    await readFile(join(output, 'local.json'), 'utf8'),
    packages['local.json'],
  );
});

test('manifest conversion rejects duplicates, undeclared fields, invalid versions and scope', () => {
  const metadata =
    'name: builtin\nversion: 1.0.0\napi_version: ^1.0.0\nmain: main.js\n';
  const permissions = 'permissions:\n  - name: demo.echo\n    reason: echo\n';
  for (const invalid of ['name: builtin', 'source: local', 'unknown: true']) {
    assert.throws(() => manifest('bundled', metadata + invalid, permissions));
  }
  for (const invalid of ['*', '^2.0.0', '1']) {
    assert.throws(() =>
      manifest('bundled', metadata.replace('^1.0.0', invalid), permissions),
    );
  }
  for (const invalid of [
    permissions + '    scope: all',
    permissions + '  - name: demo.echo\n    reason: duplicate',
    permissions.replace('demo.echo', 'demo.count'),
    permissions.replace('reason: echo', 'reason: " "'),
  ]) {
    assert.throws(() => manifest('bundled', metadata, invalid));
  }
});

const invoke = (args, name = 'echo') => JSON.stringify({ name, args });

function loadDispatch(js) {
  const dispatch = runInNewContext(`${js}\nP7.dispatch;`);
  return async (method, send, extra = {}) => {
    const wire = JSON.stringify({
      ...header,
      method,
      payload: method === 'invoke' ? invoke('{"text":"Hi 雪"}') : '',
      ...extra,
    });
    return JSON.parse(await dispatch(wire, send));
  };
}

function load(filename) {
  return loadDispatch(JSON.parse(packages[filename])['main.js']);
}

const header = { protocolVersion: 1, requestId: 'r' };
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

for (const name of ['bundled.json', 'local.json', 'local-upgrade.json']) {
  test(`${name}: Cordis lifecycle, denied and successful one-shot Bridge calls`, async () => {
    const run = load(name);
    const upgrade = name === 'local-upgrade.json';
    const calls = [];
    const respond = (reply) => (wire) => {
      calls.push(JSON.parse(wire));
      return JSON.stringify(reply);
    };
    assert.deepEqual(await run('invoke', respond(success('early'))), failure);
    const started = await run('start');
    assert.equal(started.ok, true);
    assert.deepEqual(JSON.parse(started.data), {
      tools: [
        {
          name: 'echo',
          description: upgrade
            ? "Increment this instance's demo counter and return the supplied text (up to 4078 UTF-8 bytes) with the new count."
            : 'Return the supplied text as data (up to 4096 UTF-8 bytes).',
          parameters: {
            type: 'object',
            properties: {
              text: { type: 'string', maxLength: upgrade ? 4078 : 4096 },
            },
            required: ['text'],
            additionalProperties: false,
          },
        },
      ],
      subscriptions: [],
    });
    assert.deepEqual(await run('start'), failure);
    assert.deepEqual(
      await run(
        'invoke',
        respond({ ...header, ok: false, error: { code: 'permission_denied' } }),
      ),
      failure,
    );
    assert.deepEqual(
      await run('invoke', respond(success(upgrade ? '42' : 'Host reply'))),
      success(upgrade ? 'Hi 雪 #42' : 'Host reply'),
    );
    assert.deepEqual(await run('stop'), success('disposed'));
    assert.deepEqual(await run('invoke', respond(success('late'))), failure);
    const expected = {
      ...header,
      method: upgrade ? 'demo.count' : 'demo.echo',
      payload: upgrade ? '' : 'Hi 雪',
    };
    assert.deepEqual(calls, [expected, expected]);
  });
}

test('invalid requests never reach Host; mismatched or malformed replies fail closed', async () => {
  const run = load('local-upgrade.json');
  assert.equal((await run('start')).ok, true);
  let calls = 0;
  for (const extra of [
    { protocolVersion: 2 },
    { payload: null },
    { payload: 'null' },
    { payload: '{' },
    { payload: invoke('{}', 'missing') },
    { payload: JSON.stringify({ name: 'echo', args: { text: 'not raw' } }) },
    { method: 'unknown' },
  ]) {
    assert.deepEqual(await run('invoke', () => ++calls, extra), failure);
  }
  assert.equal(calls, 0);
  for (const reply of [
    '{',
    null,
    success('1'),
    'null',
    '[]',
    JSON.stringify({ ...success('1'), requestId: 'another' }),
    JSON.stringify({ ...success('1'), protocolVersion: 2 }),
    JSON.stringify(success(1)),
    JSON.stringify(success('1.5')),
    JSON.stringify(success('0')),
  ]) {
    assert.deepEqual(await run('invoke', () => reply), failure);
  }
  assert.deepEqual(await run('stop'), success('disposed'));
});

for (const [filename, limit] of [
  ['bundled.json', 4096],
  ['local.json', 4096],
  ['local-upgrade.json', 4078],
]) {
  test(`${filename}: rejects invalid arguments before making a Bridge request`, async () => {
    const run = load(filename);
    assert.equal((await run('start')).ok, true);
    let calls = 0;
    const respond = (wire) => {
      const request = JSON.parse(wire);
      calls++;
      return JSON.stringify(
        success(
          request.method === 'demo.count' ? String(calls) : request.payload,
        ),
      );
    };
    const text = '雪'.repeat(Math.floor(limit / 3)) + 'a'.repeat(limit % 3);
    for (const args of [
      '',
      '{',
      'null',
      '[]',
      '{}',
      '{"text":null}',
      '{"text":4}',
      '{"text":"valid","extra":true}',
      '{"text":"first","text":"second"}',
      String.raw`{"text":"first","t\u0065xt":"second"}`,
      String.raw`{"\u0074ext":"first","text":"second"}`,
      '{"text":"valid"} {}',
      JSON.stringify({ text: text + 'a' }),
    ]) {
      assert.deepEqual(
        await run('invoke', respond, { payload: invoke(args) }),
        failure,
      );
    }
    assert.equal(calls, 0);
    assert.deepEqual(
      await run('invoke', respond, {
        payload: invoke(`{ "t\\u0065xt": ${JSON.stringify(text)} }`),
      }),
      success(filename === 'local-upgrade.json' ? `${text} #1` : text),
    );
    assert.equal(calls, 1);
  });
}

async function loadFixture(activate) {
  const { outputFiles } = await build({
    absWorkingDir: import.meta.dirname,
    stdin: {
      resolveDir: import.meta.dirname,
      contents: `
        import { createDispatch } from './src/runtime';
        export const dispatch = createDispatch(${activate});`,
    },
    bundle: true,
    write: false,
    format: 'iife',
    globalName: 'P7',
    platform: 'neutral',
    target: 'es2022',
  });
  return loadDispatch(outputFiles[0].text);
}

test('reserved invoke subscription is rejected at startup', async () => {
  const run = await loadFixture(
    `(core) => core.subscribe('invoke', () => ({}))`,
  );
  assert.deepEqual(await run('start'), failure);
  assert.deepEqual(
    await run('subscribe', undefined, {
      payload: '{"name":"invoke","event":{}}',
    }),
    failure,
  );
});

test('stale subscription disposer cannot remove a replacement with the same callback', async () => {
  const run = await loadFixture(`(core) => {
    const handler = () => ({ notified: true });
    const first = core.subscribe('notice', handler);
    first();
    const second = core.subscribe('notice', handler);
    first();
    return second;
  }`);
  const start = await run('start');
  assert.equal(start.ok, true);
  assert.deepEqual(JSON.parse(start.data).subscriptions, ['notice']);
  assert.deepEqual(
    await run('subscribe', undefined, {
      payload: '{"name":"notice","event":{}}',
    }),
    success('{"notified":true}'),
  );
  assert.deepEqual(await run('stop'), success('disposed'));
});

for (const mode of ['metadata-only', 'throw', 'unserializable']) {
  test(`failed ${mode} activation is rolled back and can be retried`, async () => {
    const run = await loadFixture(`(() => {
      const mode = ${JSON.stringify(mode)};
      let starts = 0;
      let disposals = 0;
      let previousCore;
      return (core) => {
        const first = ++starts === 1;
        const metadata = core.metadata({
          generation: first && mode === 'unserializable' ? 1n : starts,
        });
        if (first) previousCore = core;
        if (first && mode === 'metadata-only') {
          return () => { disposals++; metadata(); };
        }
        const tool = core.tool({
          name: 'status', description: 'Read state', parameters: { type: 'object' },
          run() { return JSON.stringify({ disposals, retired }); },
        });
        const event = core.subscribe('notice', () => ({ starts }));
        if (first && mode === 'throw') throw Error('activation failed after registration');
        let retired = false;
        if (!first) {
          try { previousCore.subscribe('stale', () => ({})); } catch { retired = true; }
        }
        return () => { disposals++; tool(); event(); metadata(); };
      };
    })()`);
    assert.deepEqual(await run('start'), failure);
    assert.deepEqual(
      await run('invoke', undefined, { payload: invoke('{}', 'status') }),
      failure,
    );
    const start = await run('start');
    assert.equal(start.ok, true);
    assert.deepEqual(JSON.parse(start.data), {
      tools: [
        {
          name: 'status',
          description: 'Read state',
          parameters: { type: 'object' },
        },
      ],
      subscriptions: ['notice'],
      metadata: { generation: 2 },
    });
    assert.deepEqual(
      await run('invoke', undefined, { payload: invoke('{}', 'status') }),
      success(
        JSON.stringify({ disposals: mode === 'throw' ? 0 : 1, retired: true }),
      ),
    );
    assert.deepEqual(await run('stop'), success('disposed'));
  });
}

test('generic Cordis dispatch supports multiple arbitrary tools and event subscriptions', async () => {
  const run = await loadFixture(`(core) => {
          let saved;
          let total = 0;
          const parameters = { type: 'object' };
          const disposers = [
            core.tool({ name: 'index_record', description: 'Index a record', parameters,
              run({ name, args, region }, call) {
                saved = call;
                return JSON.stringify([name, args, region,
                  call.invoke('records.read', args), call.invoke('records.index', args)]);
              } }),
            core.tool({ name: 'inventory_total', description: 'Read total', parameters,
              run() { return String(total); } }),
            core.subscribe('inventory.added', ({ count }) => ({ total: total += count })),
            core.subscribe('inventory.closed', () => {
              let revoked = false;
              try { saved.invoke('records.index', 'stale'); } catch { revoked = true; }
              return { revoked };
            }),
            core.metadata({ profile: 'inventory' }),
          ];
          return () => disposers.forEach(dispose => dispose());
        }`);
  const requests = [];
  const send = (wire) => {
    const request = JSON.parse(wire);
    requests.push(request);
    return JSON.stringify(success(request.method));
  };
  const event = (name, event) =>
    run('subscribe', send, { payload: JSON.stringify({ name, event }) });
  const started = await run('start');
  assert.equal(started.ok, true);
  assert.deepEqual(JSON.parse(started.data), {
    tools: [
      {
        name: 'index_record',
        description: 'Index a record',
        parameters: { type: 'object' },
      },
      {
        name: 'inventory_total',
        description: 'Read total',
        parameters: { type: 'object' },
      },
    ],
    subscriptions: ['inventory.added', 'inventory.closed'],
    metadata: { profile: 'inventory' },
  });
  const args = ' { "region": "untrusted" } ';
  assert.deepEqual(
    await run('invoke', send, {
      payload: JSON.stringify({
        name: 'index_record',
        args,
        region: 'trusted',
      }),
    }),
    success(
      JSON.stringify([
        'index_record',
        args,
        'trusted',
        'records.read',
        'records.index',
      ]),
    ),
  );
  assert.deepEqual(
    await event('inventory.added', { count: 3 }),
    success('{"total":3}'),
  );
  assert.deepEqual(
    await event('inventory.closed', {}),
    success('{"revoked":true}'),
  );
  assert.deepEqual(await event('inventory.added', []), failure);
  assert.deepEqual(await event('missing', {}), failure);
  assert.deepEqual(
    await run('invoke', send, { payload: invoke('{}', 'inventory_total') }),
    success('3'),
  );
  assert.deepEqual(await run('stop'), success('disposed'));
  assert.deepEqual(await event('inventory.added', { count: 100 }), failure);
  assert.deepEqual(
    await run('invoke', send, { payload: invoke('{}', 'inventory_total') }),
    failure,
  );
  assert.deepEqual(await run('start'), started);
  assert.deepEqual(
    await run('invoke', send, { payload: invoke('{}', 'inventory_total') }),
    success('0'),
  );
  assert.deepEqual(await run('stop'), success('disposed'));
  assert.deepEqual(
    requests,
    ['records.read', 'records.index'].map((method) => ({
      ...header,
      method,
      payload: args,
    })),
  );
});
