import assert from 'node:assert/strict';
import test from 'node:test';
import { runInNewContext } from 'node:vm';
import { verifyExtensionFixtures } from './extension-fixture.mjs';

const packages = await verifyExtensionFixtures();
const header = { protocolVersion: 1, requestId: 'r1' };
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

function load(id) {
  const dispatch = runInNewContext(
    `${packages[id].script}\nFrostExtension.dispatch;`,
  );
  return async (method, payload = '', respond = () => success('null')) => {
    const wire = JSON.stringify({ ...header, method, payload });
    const calls = [];
    const reply = await dispatch(wire, (request) => {
      const parsed = JSON.parse(request);
      calls.push(parsed);
      return JSON.stringify(respond(parsed));
    });
    return { result: JSON.parse(reply), calls };
  };
}

test('controlled fixture bundles rebuild deterministically from TypeScript', () => {
  assert.deepEqual(Object.keys(packages), [
    'extension-provider',
    'extension-consumer',
    'extension-storage',
    'extension-storage-fail',
    'extension-resources',
    'extension-model',
  ]);
  for (const pkg of Object.values(packages)) {
    assert.equal(typeof pkg.script, 'string');
    assert(pkg.script.length > 0);
    assert(!pkg.script.includes('\r'));
  }
});

test('provider fixture registers services and middleware through the VM', async () => {
  const run = load('extension-provider');
  assert.deepEqual((await run('service', '{}')).result, failure);
  const started = await run('start');
  assert.equal(started.result.ok, true);
  assert.deepEqual(JSON.parse(started.result.data), {
    services: [
      { name: 'balance', operations: ['configured', 'query'] },
      { name: 'textkit', operations: ['transform', 'sum'] },
    ],
    requires: [],
    events: [{ name: 'fixture/waterfall', middleware: true, prepend: false }],
    tools: [],
    capabilities: [],
  });
  assert.deepEqual((await run('start')).result, failure);

  const transform = await run(
    'service',
    JSON.stringify({
      service: 'textkit',
      operation: 'transform',
      input: JSON.stringify({ text: 'hi' }),
    }),
    () => success('null'),
  );
  assert.deepEqual(transform.result, success('"[hi]"'));
  assert.equal(transform.calls.length, 0);

  const sum = await run(
    'service',
    JSON.stringify({
      service: 'textkit',
      operation: 'sum',
      input: JSON.stringify({ left: 2, right: 3 }),
    }),
  );
  assert.deepEqual(sum.result, success('5'));

  const unexpected = await run(
    'service',
    JSON.stringify({
      service: 'textkit',
      operation: 'missing',
      input: 'null',
    }),
  );
  assert.deepEqual(unexpected.result, failure);

  let nextCalls = 0;
  const event = await run(
    'event',
    JSON.stringify({
      name: 'fixture/waterfall',
      event: JSON.stringify({ text: 'start', trace: [] }),
      mode: 'waterfall',
      canNext: true,
    }),
    (request) => {
      assert.equal(request.method, 'event.next');
      assert.equal(request.requestId, 'r1');
      const payload = JSON.parse(request.payload);
      nextCalls++;
      assert.deepEqual(payload.value, {
        text: 'start|provider',
        trace: ['provider-pre'],
      });
      return success(
        JSON.stringify({ text: 'downstream', trace: ['downstream'] }),
      );
    },
  );
  assert.equal(nextCalls, 1);
  assert.equal(event.result.ok, true);
  assert.deepEqual(JSON.parse(event.result.data), {
    text: 'downstream|provider-post',
    trace: ['downstream', 'provider-post'],
  });

  const notMiddleware = await run(
    'event',
    JSON.stringify({
      name: 'fixture/waterfall',
      event: JSON.stringify({ text: 'start', trace: [] }),
      mode: 'serial',
      canNext: true,
    }),
    () =>
      success(JSON.stringify({ text: 'downstream', trace: ['downstream'] })),
  );
  assert.equal(notMiddleware.calls.length, 0);
  assert.deepEqual(notMiddleware.result, failure);

  assert.deepEqual((await run('stop')).result, success('disposed'));
  assert.deepEqual((await run('stop')).result, failure);
  const late = await run(
    'service',
    JSON.stringify({
      service: 'balance',
      operation: 'query',
      input: 'null',
    }),
  );
  assert.deepEqual(late.result, failure);
});

test('consumer fixture routes tools, services, capabilities and event middleware', async () => {
  const run = load('extension-consumer');
  const started = await run('start');
  assert.equal(started.result.ok, true);
  const declaration = JSON.parse(started.result.data);
  assert.deepEqual(declaration.requires, [
    { name: 'balance', optional: false },
    { name: 'textkit', optional: false },
  ]);
  assert.deepEqual(declaration.capabilities, ['fixture.notes']);
  assert.deepEqual(
    declaration.events.map(({ name, middleware }) => [name, middleware]),
    [
      ['fixture/waterfall', true],
      ['fixture/stored', false],
    ],
  );
  assert.deepEqual(
    declaration.tools.map(({ name }) => name),
    ['fixture_query', 'fixture_transform', 'fixture_note'],
  );

  const query = await run(
    'tool',
    JSON.stringify({ name: 'fixture_query', args: '{}' }),
    (request) => {
      assert.equal(request.method, 'service.call');
      assert.deepEqual(JSON.parse(request.payload), {
        service: 'balance',
        operation: 'query',
        input: 'null',
      });
      return success(JSON.stringify('{"balance":777}'));
    },
  );
  assert.equal(query.calls.length, 1);
  assert.deepEqual(query.result, success('{"balance":777}'));

  const transform = await run(
    'tool',
    JSON.stringify({
      name: 'fixture_transform',
      args: JSON.stringify({ text: 'abc' }),
    }),
    (request) => {
      assert.equal(request.method, 'service.call');
      const payload = JSON.parse(request.payload);
      assert.equal(payload.service, 'textkit');
      assert.equal(payload.operation, 'transform');
      assert.equal(payload.input, JSON.stringify({ text: 'abc' }));
      return success(JSON.stringify('[abc]'));
    },
  );
  assert.deepEqual(transform.result, success('[abc]'));

  const note = await run(
    'tool',
    JSON.stringify({
      name: 'fixture_note',
      args: JSON.stringify({ note: 'hello' }),
    }),
    (request) => {
      assert.equal(request.method, 'host.call');
      assert.deepEqual(JSON.parse(request.payload), {
        capability: 'fixture.notes',
        operation: 'append',
        input: JSON.stringify({ note: 'hello' }),
      });
      return success(JSON.stringify({ count: 1, request: 'r1' }));
    },
  );
  assert.deepEqual(note.result, success('{"count":1,"request":"r1"}'));

  const denied = await run(
    'tool',
    JSON.stringify({
      name: 'fixture_note',
      args: JSON.stringify({ note: 'hello' }),
    }),
    (request) => ({
      ...request,
      ok: false,
      error: { code: 'permission_denied', message: 'denied', retryable: false },
    }),
  );
  assert.deepEqual(denied.result, failure);

  let nexted = 0;
  const middleware = await run(
    'event',
    JSON.stringify({
      name: 'fixture/waterfall',
      event: JSON.stringify({ text: 'x', trace: [] }),
      mode: 'waterfall',
      canNext: true,
    }),
    (request) => {
      nexted++;
      assert.deepEqual(JSON.parse(request.payload), {
        value: { text: 'x|consumer', trace: ['consumer-pre'] },
      });
      return success(
        JSON.stringify({ text: 'y', trace: ['consumer-pre', 'mid'] }),
      );
    },
  );
  assert.equal(nexted, 1);
  assert.deepEqual(JSON.parse(middleware.result.data), {
    text: 'y|consumer-post',
    trace: ['consumer-pre', 'mid', 'consumer-post'],
  });

  const halted = await run(
    'event',
    JSON.stringify({
      name: 'fixture/waterfall',
      event: JSON.stringify({ text: 'x', trace: [], halt: true }),
      mode: 'waterfall',
      canNext: true,
    }),
  );
  assert.equal(halted.calls.length, 0);
  assert.deepEqual(JSON.parse(halted.result.data), {
    text: 'x|halted',
    trace: ['consumer-pre', 'consumer-halt'],
  });

  const observed = await run(
    'event',
    JSON.stringify({
      name: 'fixture/stored',
      event: JSON.stringify({ text: 'stored', trace: [] }),
      mode: 'serial',
      canNext: false,
    }),
  );
  assert.deepEqual(JSON.parse(observed.result.data), {
    observed: 'stored',
    by: 'consumer-ts',
  });

  assert.deepEqual((await run('stop')).result, success('disposed'));
  assert.deepEqual(
    (await run('tool', JSON.stringify({ name: 'fixture_query', args: '{}' })))
      .result,
    failure,
  );
});

test('storage fixture declares storage and routes declarative db/kv calls', async () => {
  const run = load('extension-storage');
  const started = await run('start');
  assert.equal(started.result.ok, true);
  const declaration = JSON.parse(started.result.data);
  assert.deepEqual(declaration.requires, [
    { name: 'storage', optional: false },
  ]);
  assert.deepEqual(declaration.services, []);
  assert.deepEqual(
    declaration.tools.map(({ name }) => name),
    ['fixture_storage'],
  );
  assert.deepEqual(declaration.storage, {
    storageVersion: 1,
    tables: [
      {
        table: 'stickers',
        fields: {
          id: 'unsigned',
          name: { type: 'string', unique: true },
          usageCount: { type: 'unsigned', default: 0 },
          tag: { type: 'string', nullable: true },
        },
        options: { primary: 'id', autoInc: true },
      },
    ],
  });

  const call = async (args, response = () => success('null')) => {
    const result = await run(
      'tool',
      JSON.stringify({ name: 'fixture_storage', args: JSON.stringify(args) }),
      (request) => {
        assert.equal(request.method, 'service.call');
        return response(JSON.parse(request.payload));
      },
    );
    return result;
  };

  const defined = await call(
    {
      op: 'define',
      table: 'stickers',
      fields: { id: 'unsigned', name: 'string', usageCount: 'unsigned' },
      options: { primary: 'id', autoInc: true },
    },
    (payload) => {
      assert.equal(payload.service, 'storage');
      assert.equal(payload.operation, 'define');
      assert.deepEqual(JSON.parse(payload.input), {
        table: 'stickers',
        fields: { id: 'unsigned', name: 'string', usageCount: 'unsigned' },
        options: { primary: 'id', autoInc: true },
      });
      return success(JSON.stringify({ table: 'stickers', storageVersion: 1 }));
    },
  );
  assert.equal(defined.result.ok, true);

  const created = await call(
    {
      op: 'create',
      table: 'stickers',
      values: { name: 'cat', usageCount: 3 },
    },
    (payload) => {
      assert.equal(payload.operation, 'create');
      assert.equal(
        payload.input,
        JSON.stringify({
          table: 'stickers',
          values: { name: 'cat', usageCount: 3 },
        }),
      );
      return success(JSON.stringify({ id: 1, name: 'cat', usageCount: 3 }));
    },
  );
  assert.deepEqual(JSON.parse(created.result.data), {
    id: 1,
    name: 'cat',
    usageCount: 3,
  });

  const selected = await call(
    {
      op: 'select',
      table: 'stickers',
      query: { fields: ['name'], where: { id: 1 }, limit: 1 },
    },
    (payload) => {
      assert.equal(payload.operation, 'select');
      assert.deepEqual(JSON.parse(payload.input), {
        table: 'stickers',
        fields: ['name'],
        where: { id: 1 },
        limit: 1,
      });
      return success(JSON.stringify([{ name: 'cat' }]));
    },
  );
  assert.deepEqual(JSON.parse(selected.result.data), [{ name: 'cat' }]);

  const updated = await call(
    {
      op: 'update',
      table: 'stickers',
      where: { id: 1 },
      values: { usageCount: 4 },
    },
    () => success('1'),
  );
  assert.equal(updated.result.data, '1');

  const removed = await call(
    { op: 'remove', table: 'stickers', where: { id: 1 } },
    () => success('1'),
  );
  assert.equal(removed.result.data, '1');

  const tx = await call(
    {
      op: 'transaction',
      operations: [
        { op: 'create', table: 'stickers', values: { name: 'a' } },
        { op: 'remove', table: 'stickers', where: { name: 'a' } },
      ],
    },
    (payload) => {
      assert.equal(payload.operation, 'transaction');
      assert.deepEqual(JSON.parse(payload.input).operations, [
        { op: 'create', table: 'stickers', values: { name: 'a' } },
        { op: 'remove', table: 'stickers', where: { name: 'a' } },
      ]);
      return success(JSON.stringify({ results: [{ id: 2 }, 1] }));
    },
  );
  assert.deepEqual(JSON.parse(tx.result.data), [{ id: 2 }, 1]);

  const kvSet = await call(
    { op: 'kv_set', key: 'session', value: { count: 1 } },
    (payload) => {
      assert.equal(payload.operation, 'kv_set');
      assert.deepEqual(JSON.parse(payload.input), {
        key: 'session',
        value: { count: 1 },
      });
      return success('true');
    },
  );
  assert.equal(kvSet.result.data, 'true');

  const kvGet = await call({ op: 'kv_get', key: 'session' }, () =>
    success(JSON.stringify({ count: 1 })),
  );
  assert.deepEqual(JSON.parse(kvGet.result.data), { count: 1 });

  const kvDelete = await call({ op: 'kv_delete', key: 'session' }, () =>
    success('1'),
  );
  assert.equal(kvDelete.result.data, '1');

  assert.deepEqual((await run('stop')).result, success('disposed'));
});

test('model fixture routes the public model service through host capabilities', async () => {
  const run = load('extension-model');
  const started = await run('start');
  assert.equal(started.result.ok, true);
  assert.deepEqual(JSON.parse(started.result.data), {
    services: [
      {
        name: 'model',
        operations: ['snapshot', 'resolve', 'chat', 'stream', 'embed'],
      },
    ],
    requires: [],
    events: [],
    tools: [],
    capabilities: ['model.config', 'network.http', 'model.emit'],
  });
  const snapshot = await run(
    'service',
    JSON.stringify({ service: 'model', operation: 'snapshot', input: '{}' }),
  );
  assert.equal(snapshot.result.ok, true);
  assert.deepEqual(JSON.parse(snapshot.result.data), { revision: 1 });
  assert.equal(snapshot.calls.length, 0);
  assert.deepEqual(
    (
      await run(
        'service',
        JSON.stringify({ service: 'model', operation: 'missing', input: '{}' }),
      )
    ).result,
    failure,
  );
  const resolve = await run(
    'service',
    JSON.stringify({
      service: 'model',
      operation: 'resolve',
      input: JSON.stringify({ workload: 'dialogue' }),
    }),
    () =>
      success(
        JSON.stringify({
          endpoint: 'http://127.0.0.1:12345',
          api_key: 'synthetic-model-key',
          model: 'wn',
        }),
      ),
  );
  assert.equal(resolve.calls.length, 1);
  assert.equal(resolve.calls[0].method, 'host.call');
  const call = JSON.parse(resolve.calls[0].payload);
  assert.equal(call.capability, 'model.config');
  assert.equal(call.operation, 'get');
  assert.equal(call.input, '{}');
  assert.equal(resolve.result.ok, true);
  assert.deepEqual(JSON.parse(resolve.result.data), {
    mode: 'model',
    model_id: 'ts-extension-model',
    model_display_name: 'TS Extension Model',
    upstream_model: 'wn',
    max_input_tokens: 8192,
    capabilities: [
      'text',
      'vision',
      'audio',
      'video',
      'stream',
      'tools',
      'embedding',
    ],
    inline_media: true,
    streaming: true,
    embedding_fingerprint: 'ts-extension-embedding-v1',
  });
  assert.deepEqual((await run('stop')).result, success('disposed'));
});

test('storage failure fixture carries one plugin-level migration declaration', async () => {
  const run = load('extension-storage-fail');
  const started = await run('start');
  assert.equal(started.result.ok, true);
  const declaration = JSON.parse(started.result.data);
  assert.deepEqual(
    declaration.tools.map(({ name }) => name),
    ['fixture_storage_fail'],
  );
  assert.deepEqual(declaration.storage, {
    storageVersion: 2,
    tables: [
      {
        table: 'stickers',
        fields: {
          id: 'unsigned',
          name: { type: 'string', unique: true },
          usageCount: 'unsigned',
          tag: { type: 'string', nullable: true },
        },
        options: { primary: 'id', autoInc: true },
      },
    ],
    migrations: [
      {
        version: 2,
        steps: [{ op: 'dropField', table: 'stickers', field: 'doesNotExist' }],
      },
    ],
  });
  assert.deepEqual((await run('stop')).result, success('disposed'));
});
