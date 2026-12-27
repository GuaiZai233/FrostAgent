import assert from 'node:assert/strict';
import { createTestDOM, query, settle } from './dom-fixture';
import { setControlToken } from '../src/api/control-auth';
import { createPluginsAPI, type Plugin } from '../src/api/plugins';
import { mountPluginNavigation } from '../src/components/plugin-navigation';
import { instanceState } from '../src/instance-state';
import { mountPluginsPage } from '../src/pages/plugins';

const dom = createTestDOM();
try {
  const a = { id: 'fixture-a', name: 'A', enabled: true, created_at: '' };
  const b = { ...a, id: 'fixture-b', name: 'B' };
  const nav = dom.root();
  nav.innerHTML =
    '<a class="nav-item" data-path="/skills"></a><a class="nav-item mobile-nav-link" data-path="/skills"></a>';
  const links = () => nav.querySelectorAll('[data-path="/plugins"]');
  const calls: {
    url: string;
    auth: string | null;
    signal: AbortSignal;
    body?: unknown;
  }[] = [];
  const initial: Plugin = {
    id: 'test-bundled',
    source: 'bundled',
    version: '',
    permissions: ['test.read', 'test.write'],
    installed: false,
    enabled: false,
    active: false,
    requiresRebind: false,
    grants: [],
    sessions: [],
    allSessions: false,
    revision: 'opaque:1',
    count: 2,
    audit: ['<img src=x>'],
  };
  let plugin = initial;
  const success = () => Response.json({ plugins: [plugin] });
  let respond: () => Response | Promise<Response> = () =>
    new Response('not found', { status: 404 });
  globalThis.fetch = async (input, init) => {
    calls.push({
      url: String(input),
      auth: new Headers(init?.headers).get('Authorization'),
      signal: init!.signal!,
      body: init?.method === 'POST' ? JSON.parse(String(init.body)) : undefined,
    });
    return respond();
  };
  let closed = false;
  mountPluginNavigation(() => {
    closed = true;
  });
  assert.equal(calls.length, 0, 'must not probe without an instance');
  instanceState.select(a);
  await settle();
  assert.equal(
    links().length,
    0,
    'ordinary builds must not offer plugin management',
  );
  respond = () => new Response(null, { status: 401 });
  setControlToken('rejected');
  await settle();
  assert.equal(links().length, 0);
  let resolveProbe!: (response: Response) => void;
  respond = () =>
    new Promise((resolve) => {
      resolveProbe = resolve;
    });
  setControlToken('synthetic-token');
  const probe = calls.at(-1)!;
  respond = () => Response.json({ unrelated: true });
  instanceState.select(b);
  assert.ok(probe.signal.aborted);
  resolveProbe(success());
  await settle();
  assert.equal(
    links().length,
    0,
    'late response from the previous instance must not expose navigation',
  );
  respond = success;
  instanceState.select(a);
  await settle();
  assert.equal(links().length, 2);
  assert.equal(calls.at(-1)!.url, '/api/instances/fixture-a/plugins/native');
  assert.equal(calls.at(-1)!.auth, 'Bearer synthetic-token');
  query(nav, '.mobile-nav-link[data-path="/plugins"]').click();
  assert.ok(closed);

  const root = dom.root();
  const dispose = mountPluginsPage(root);
  const action = (name: string) =>
    query<HTMLButtonElement>(root, `[data-action="${name}"]`);
  const click = (name: string) => action(name).click();
  const confirm = (ok = true) =>
    query(document, ok ? '#confirm-ok-btn' : '#confirm-cancel-btn').click();
  const posts = () => calls.filter((call) => call.body);
  const lastBody = () => posts().at(-1)!.body;
  const refresh = async () => {
    query(root, '#plugins-refresh').click();
    await settle();
  };
  const upload = (file: Partial<File>) => {
    Object.defineProperty(query(root, '[name="artifact"]'), 'files', {
      configurable: true,
      value: [file],
    });
  };
  await settle();
  assert.equal(root.querySelector('img'), null, 'audit text must be escaped');
  assert.match(root.textContent!, /随程序分发/);
  assert.equal(root.querySelector('input[type="file"]'), null);
  plugin = {
    ...initial,
    version: '1.0.0',
    installed: true,
    revision: 'opaque:2',
  };
  click('install');
  await settle();
  assert.deepEqual(lastBody(), {
    action: 'install',
    id: initial.id,
    revision: initial.revision,
  });
  assert.equal(posts().at(-1)!.auth, 'Bearer synthetic-token');
  assert.match(root.textContent!, /安装时已通过校验/);
  assert.ok(action('enable').disabled);
  assert.equal(root.querySelector('[data-action="purge"]'), null);
  query(root, '[name="permission"]').click();
  click('grant');
  await settle();
  assert.match(root.textContent!, /填写至少一个会话/);
  assert.equal(document.querySelector('dialog'), null);
  query(root, 'textarea').value = 'group-1\n\ngroup-2';
  click('grant');
  assert.match(
    query(document, 'dialog').textContent!,
    /test.read.*group-1.*group-2/,
  );
  confirm(false);
  await settle();
  assert.equal(posts().length, 1);
  click('grant');
  const grant = {
    grants: ['test.read'],
    sessions: ['group-1', 'group-2'],
    allSessions: false,
  };
  plugin = { ...plugin, ...grant, revision: 'opaque:3' };
  confirm();
  await settle();
  assert.deepEqual(lastBody(), {
    action: 'grant',
    id: initial.id,
    revision: 'opaque:2',
    ...grant,
    confirm: true,
  });
  assert.ok(
    action('enable').disabled,
    'partial grants must not enable the plugin',
  );
  query(root, '[value="test.write"]').click();
  query(root, '[name="allSessions"]').click();
  assert.ok(query(root, 'textarea').disabled);
  click('grant');
  assert.match(query(document, 'dialog').textContent!, /全部合法会话/);
  const all = { grants: initial.permissions, sessions: [], allSessions: true };
  plugin = { ...plugin, ...all, revision: 'opaque:4' };
  confirm();
  await settle();
  assert.deepEqual(lastBody(), {
    action: 'grant',
    id: initial.id,
    revision: 'opaque:3',
    ...all,
    confirm: true,
  });
  plugin = { ...plugin, enabled: true };
  click('enable');
  await settle();
  assert.match(root.textContent!, /尚未运行/);
  assert.deepEqual(lastBody(), {
    action: 'enable',
    id: initial.id,
    revision: 'opaque:4',
  });
  plugin = { ...plugin, enabled: false };
  click('disable');
  await settle();
  assert.deepEqual(lastBody(), {
    action: 'disable',
    id: initial.id,
    revision: 'opaque:4',
  });
  root
    .querySelectorAll<HTMLInputElement>('[name="permission"]')
    .forEach((box) => box.click());
  click('grant');
  assert.match(query(document, 'dialog').textContent!, /撤销/);
  confirm();
  await settle();
  assert.deepEqual(lastBody(), {
    action: 'grant',
    id: initial.id,
    revision: 'opaque:4',
    grants: [],
    sessions: [],
    allSessions: false,
    confirm: true,
  });
  assert.equal(action('uninstall').textContent, '解除绑定');
  click('uninstall');
  assert.match(
    query(document, 'dialog').textContent!,
    /业务数据和审计记录将保留/,
  );
  plugin = initial;
  confirm();
  await settle();
  assert.deepEqual(lastBody(), {
    action: 'uninstall',
    id: initial.id,
    revision: 'opaque:4',
  });
  assert.match(root.textContent!, /业务计数：2/);
  const beforePurge = posts().length;
  click('purge');
  confirm(false);
  await settle();
  assert.equal(posts().length, beforePurge);
  click('purge');
  confirm();
  await settle();
  assert.deepEqual(lastBody(), {
    action: 'purge',
    id: initial.id,
    revision: initial.revision,
    confirm: true,
  });

  plugin = {
    ...initial,
    id: 'test-local',
    source: 'local',
    requiresRebind: true,
    error: '<img>重新安装',
  };
  await refresh();
  assert.match(root.textContent!, /重新验包/);
  assert.equal(
    root.querySelector('img, [data-action="enable"], [data-action="grant"]'),
    null,
  );
  const beforeLocal = posts().length;
  upload({ size: 1024 * 1024 + 1 });
  click('install');
  await settle();
  assert.equal(posts().length, beforeLocal);
  const artifact =
    String.fromCharCode(0xfeff) + '{"metadata":{"name":"test-local"}}\r\n';
  const bytes = new TextEncoder().encode(artifact);
  const file = { size: bytes.length, arrayBuffer: async () => bytes.buffer };
  upload(file);
  respond = () =>
    Response.json({ error: 'API 版本不兼容 <img>' }, { status: 400 });
  click('install');
  await settle();
  assert.match(query(root, '[role="alert"]').textContent!, /API 版本不兼容/);
  assert.equal(root.querySelector('img, [data-action="enable"]'), null);
  assert.equal(document.activeElement, query(root, '[role="alert"]'));
  respond = success;
  plugin = {
    ...plugin,
    installed: true,
    requiresRebind: false,
    version: '1.0.0',
    error: undefined,
  };
  click('install');
  await settle();
  assert.deepEqual(lastBody(), {
    action: 'install',
    id: plugin.id,
    revision: initial.revision,
    artifact,
  });
  assert.ok(action('enable').disabled);
  upload(file);
  click('upgrade');
  assert.match(query(document, 'dialog').textContent!, /原授权将清除/);
  respond = () => {
    respond = success;
    plugin = { ...plugin, revision: 'refresh', version: '2.0.0' };
    return Response.json({ error: 'revision conflict' }, { status: 409 });
  };
  confirm();
  await settle();
  assert.deepEqual(lastBody(), {
    action: 'upgrade',
    id: plugin.id,
    revision: initial.revision,
    artifact,
  });
  assert.match(root.textContent!, /revision conflict/);
  assert.match(root.textContent!, /2\.0\.0/);
  assert.equal(
    calls.at(-1)!.body,
    undefined,
    'conflicts must reload, not retry the mutation',
  );
  let complete!: (data: ArrayBuffer) => void;
  upload({
    size: 1,
    arrayBuffer: () =>
      new Promise((resolve) => {
        complete = resolve;
      }),
  });
  click('upgrade');
  confirm();
  await settle();
  const beforeSwitch = posts().length;
  const stale = createPluginsAPI(new AbortController().signal);
  instanceState.select(null);
  complete(bytes.buffer);
  await settle();
  await assert.rejects(stale.change(plugin, { action: 'enable' }));
  assert.equal(
    posts().length,
    beforeSwitch,
    'file reads and stale clients must not submit after switching',
  );
  assert.equal(links().length, 0);
  dispose();

  const running: Plugin = {
    ...initial,
    ...all,
    id: 'builtin',
    version: '1.0.0',
    installed: true,
    enabled: true,
    active: true,
  };
  plugin = running;
  respond = success;
  instanceState.select(a);
  const leave = mountPluginsPage(root);
  await settle();
  const noResources = () =>
    assert.doesNotMatch(root.textContent!, /当前运行代资源/);
  noResources(); // A running plugin on a host without observation support.
  const fresh = {
    busy: false,
    calls: 0,
    failures: 0,
    timeouts: 0,
    cancellations: 0,
    quotaExceeded: 0,
    lastDurationMicros: 0,
    liveBytes: 0,
    allocatedBytes: 8192,
    memoryLimitBytes: 32 << 20,
    memoryLimitHits: 0,
  };
  const resources = {
    ...fresh,
    busy: true,
    calls: 17,
    failures: 8,
    timeouts: 2,
    cancellations: 1,
    quotaExceeded: 3,
    lastDurationMicros: 421,
    liveBytes: 3 << 20,
    allocatedBytes: 64 << 20,
    memoryLimitHits: 4,
  };
  for (const invalid of [
    { active: false },
    { enabled: false },
    { installed: false },
    { requiresRebind: true },
    { error: 'VM failed' },
    { revision: '' },
    { grants: [] },
    { allSessions: false },
    { id: 'unknown' },
    { id: 'localdemo' },
    { id: 'sticker', stickerMode: 'go' as const },
  ]) {
    plugin = { ...running, resources, ...invalid };
    await refresh();
    assert.equal(root.querySelector('[data-action="reload"]'), null);
    noResources();
  }
  for (const invalid of [
    null,
    { calls: 0 },
    { ...resources, busy: 'true' },
    { ...resources, allocatedBytes: '<img src=x>' },
    { ...resources, liveBytes: -1 },
    { ...resources, cancellations: 1.5 },
    { ...resources, memoryLimitBytes: 0 },
    { ...resources, timeouts: Number.NaN },
    { ...resources, calls: Number.MAX_SAFE_INTEGER + 1 },
    { ...resources, failures: 1 },
  ]) {
    respond = () =>
      Response.json({ plugins: [{ ...running, resources: invalid }] });
    await refresh();
    noResources();
    assert.equal(root.querySelector('img'), null);
    assert.ok(action('reload'));
  }
  respond = success;
  for (const source of [
    { id: 'sticker', stickerMode: 'plugin' as const },
    { id: 'localdemo', source: 'local' as const },
    { id: 'builtin' },
  ]) {
    plugin = { ...running, ...source, resources };
    const start = calls.length;
    await refresh();
    assert.equal(calls.length, start + 2);
    assert.equal(calls.at(-1)!.body, undefined);
    assert.match(
      root.textContent!,
      /当前运行代资源 · 执行中 · 已完成 17 次调用/,
    );
    assert.match(root.textContent!, /失败 8.*超时 2、取消 1、超额 3/);
    assert.match(root.textContent!, /421 微秒.*同步桥接/);
    assert.match(root.textContent!, /存活内存：3 MiB.*额度：32 MiB.*命中 4 次/);
    assert.match(root.textContent!, /累计分配：64 MiB.*初始化/);
    assert.match(root.textContent!, /热重载后重置/);
  }
  const beforeReload = posts().length;
  click('reload');
  assert.match(
    query(document, 'dialog').textContent!,
    /fixture-a.*builtin.*1\.0\.0.*重置.*内存.*未提交.*授权.*持久数据/,
  );
  confirm(false);
  await settle();
  assert.equal(posts().length, beforeReload);
  click('reload');
  confirm();
  plugin = { ...running, count: 7, resources: fresh };
  await settle();
  assert.deepEqual(lastBody(), {
    action: 'reload',
    id: running.id,
    revision: running.revision,
    confirm: true,
  });
  assert.match(query(root, '[role="status"]').textContent!, /已热重载/);
  assert.match(root.textContent!, /业务计数：7/);
  assert.match(root.textContent!, /空闲 · 已完成 0 次调用/);
  assert.match(root.textContent!, /上次调用耗时：暂无/);
  assert.match(root.textContent!, /存活内存：未测量/);
  assert.match(root.textContent!, /累计分配：8192 B/);

  const local: Plugin = {
    ...running,
    resources,
    id: 'localdemo',
    source: 'local',
    allSessions: false,
    sessions: ['allowed'],
  };
  plugin = local;
  await refresh();
  for (const failure of [
    () => Response.json({ error: 'conflict' }, { status: 409 }),
    () => Response.json({ error: 'status unavailable' }, { status: 500 }),
    () => Response.json({ plugins: [] }),
    () => {
      throw new Error('lost response');
    },
  ]) {
    const start = calls.length;
    upload(file);
    click('reload');
    assert.match(query(document, 'dialog').textContent!, /localdemo/);
    respond = () => {
      respond = success;
      plugin = { ...local, count: plugin.count + 1 };
      return failure();
    };
    confirm();
    await settle();
    assert.deepEqual(
      calls.slice(start).map((call) => call.body),
      [
        {
          action: 'reload',
          id: local.id,
          revision: local.revision,
          confirm: true,
        },
        undefined,
      ],
    );
    assert.equal(query(root, '[role="status"]').textContent, '');
    assert.ok(!query(root, '[role="alert"]').hidden);
    assert.ok(root.textContent!.includes(`业务计数：${plugin.count}`));
  }
  const published = posts().length;
  respond = () => {
    respond = () => new Response(null, { status: 503 });
    return Response.json({ state: 'reloaded' }, { status: 500 });
  };
  click('reload');
  confirm();
  await settle();
  assert.equal(posts().length, published + 1);
  assert.match(
    query(root, '[role="alert"]').textContent!,
    /已完成.*请勿重复提交.*手动刷新/,
  );
  assert.equal(root.querySelector('article'), null);
  respond = success;
  await refresh();
  click('reload');
  const beforeLeave = posts().length;
  leave();
  await settle();
  assert.equal(document.querySelector('dialog'), null);
  assert.equal(posts().length, beforeLeave);

  for (const switchInstance of [false, true]) {
    respond = success;
    const unmount = mountPluginsPage(root);
    await settle();
    const before = posts().length;
    let finish!: (response: Response) => void;
    respond = () =>
      new Promise((resolve) => {
        finish = resolve;
      });
    click('reload');
    confirm();
    await settle();
    click('reload');
    assert.equal(document.querySelector('dialog'), null);
    assert.equal(posts().length, before + 1);
    const request = posts().at(-1)!;
    respond = success;
    if (switchInstance) instanceState.select(b);
    else unmount();
    assert.ok(request.signal.aborted);
    const start = calls.length;
    finish(switchInstance ? new Response(null, { status: 500 }) : success());
    await settle();
    assert.equal(calls.length, start, 'no reconciliation after leaving');
    noResources();
    assert.equal(query(root, '[role="status"]').textContent, '');
    assert.ok(query(root, '[role="alert"]').hidden);
    unmount();
  }
  console.log(
    'Plugin management, authorization and instance isolation checks passed.',
  );
} finally {
  dom.cleanup();
}
