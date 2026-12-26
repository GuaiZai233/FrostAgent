import assert from 'node:assert/strict';
import { createTestDOM, query, settle } from './dom-fixture';
import { setControlToken } from '../src/api/control-auth';
import {
  createNativePluginsAPI,
  createPluginsAPI,
  type NativePlugin,
  type Plugin,
} from '../src/api/plugins';
import { mountPluginNavigation } from '../src/components/plugin-navigation';
import { instanceState } from '../src/instance-state';
import { mountPluginsPage } from '../src/pages/plugins';

const dom = createTestDOM();
try {
  const instance = {
    id: 'fixture-a',
    name: 'A',
    enabled: true,
    created_at: '',
  };
  const initialNative: NativePlugin[] = [
    {
      id: 'cache',
      source: 'native',
      version: '1.0.0',
      installed: true,
      enabled: true,
      active: true,
      state: 'active',
    },
    {
      id: 'files',
      source: 'native',
      version: '1.0.0',
      installed: true,
      enabled: false,
      active: false,
      state: 'disabled',
    },
    {
      id: 'balance-query',
      source: 'native',
      version: '1.0.0',
      installed: true,
      enabled: true,
      active: false,
      state: 'waiting',
      error: 'dependency unavailable',
    },
  ];
  let native = [...initialNative];
  const communityPlugin: Plugin = {
    id: 'test-local',
    source: 'local',
    version: '1.0.0',
    permissions: ['test.read'],
    installed: true,
    enabled: true,
    active: true,
    requiresRebind: false,
    grants: [],
    sessions: [],
    allSessions: false,
    revision: 'opaque:1',
    count: 0,
    audit: [],
  };
  let communityAvailable = false;
  let failNextNativePost = false;
  const calls: {
    url: string;
    method: string;
    auth: string | null;
    body?: unknown;
  }[] = [];
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    const method = init?.method ?? 'GET';
    const auth = new Headers(init?.headers).get('Authorization');
    const body =
      method === 'POST' && init?.body
        ? JSON.parse(String(init.body))
        : undefined;
    calls.push({ url, method, auth, body });
    if (url.endsWith('/plugins/native')) {
      if (method === 'POST') {
        if (failNextNativePost) {
          failNextNativePost = false;
          return Response.json(
            { error: 'native update failed' },
            { status: 500 },
          );
        }
        if (body.id === 'cache' && body.action === 'disable') {
          native = native.map((item) =>
            item.id === 'cache'
              ? { ...item, enabled: false, active: false, state: 'disabled' }
              : item,
          );
        }
        if (body.id === 'files' && body.action === 'enable') {
          native = native.map((item) =>
            item.id === 'files'
              ? { ...item, enabled: true, active: true, state: 'active' }
              : item,
          );
        }
      }
      return Response.json({ plugins: native });
    }
    if (url.endsWith('/plugins/data')) {
      return Response.json({
        instanceId: instance.id,
        usage: {
          instanceId: instance.id,
          instanceBytes: 0,
          instanceLimitBytes: 0,
          assetPhysicalBytes: 0,
          plugins: [],
        },
        limits: { instanceBytes: 0, pluginBytes: {} },
        owners: [],
        nativeBuiltins: [
          'storage',
          'files',
          'assets',
          'cache',
          'balance',
          'balance-query',
        ],
      });
    }
    if (url.endsWith('/plugins')) {
      if (method === 'GET' && !communityAvailable)
        return new Response('not found', { status: 404 });
      return Response.json({ plugins: [communityPlugin] });
    }
    return new Response('not found', { status: 404 });
  };
  setControlToken('synthetic-token');
  const nav = dom.root();
  nav.innerHTML =
    '<a class="nav-item" data-path="/skills"></a><a class="nav-item mobile-nav-link" data-path="/skills"></a>';
  const links = () => nav.querySelectorAll('[data-path="/plugins"]');
  mountPluginNavigation(() => {});
  instanceState.select(instance);
  await settle();
  assert.equal(
    links().length,
    2,
    'native API must expose navigation without community support',
  );
  assert.equal(calls.at(-1)!.url, '/api/instances/fixture-a/plugins/native');
  assert.equal(calls.at(-1)!.auth, 'Bearer synthetic-token');

  const root = dom.root();
  const dispose = mountPluginsPage(root);
  await settle();
  assert.equal(
    query<HTMLElement>(root, '#community-plugins-section').hidden,
    true,
    'community 404 must not hide the native management page',
  );
  const cacheCard = () =>
    query<HTMLElement>(root, '[data-native-plugin="cache"]');
  const filesCard = () =>
    query<HTMLElement>(root, '[data-native-plugin="files"]');
  assert.match(cacheCard().textContent!, /运行中/);
  assert.match(filesCard().textContent!, /已停用/);
  assert.match(
    query<HTMLElement>(root, '[data-native-plugin="balance-query"]')
      .textContent!,
    /等待依赖/,
  );
  assert.equal(cacheCard().querySelector('[data-action]'), null);
  assert.equal(filesCard().querySelector('[data-action]'), null);
  assert.ok(
    query<HTMLButtonElement>(cacheCard(), '[data-native-action="disable"]'),
  );
  assert.ok(
    query<HTMLButtonElement>(filesCard(), '[data-native-action="enable"]'),
  );

  query<HTMLButtonElement>(
    cacheCard(),
    '[data-native-action="disable"]',
  ).click();
  await settle();
  assert.equal(
    calls
      .filter(
        (call) =>
          call.url.endsWith('/plugins/native') && call.method === 'POST',
      )
      .at(-1)!.url,
    '/api/instances/fixture-a/plugins/native',
  );
  assert.deepEqual(
    calls
      .filter(
        (call) =>
          call.url.endsWith('/plugins/native') && call.method === 'POST',
      )
      .at(-1)!.body,
    { id: 'cache', action: 'disable' },
  );
  assert.equal(
    calls
      .filter(
        (call) =>
          call.url.endsWith('/plugins/native') && call.method === 'POST',
      )
      .at(-1)!.auth,
    'Bearer synthetic-token',
  );
  assert.match(cacheCard().textContent!, /已停用/);
  assert.ok(
    query<HTMLButtonElement>(cacheCard(), '[data-native-action="enable"]'),
  );
  assert.match(
    query<HTMLElement>(root, '[role="status"]').textContent!,
    /cache.*已停用/,
  );

  failNextNativePost = true;
  query<HTMLButtonElement>(
    filesCard(),
    '[data-native-action="enable"]',
  ).click();
  await settle();
  assert.match(
    query<HTMLElement>(root, '[role="alert"]').textContent!,
    /native update failed/,
  );
  assert.match(filesCard().textContent!, /已停用/);
  assert.equal(
    calls.at(-1)!.url,
    '/api/instances/fixture-a/plugins/native',
    'failed toggle must reconcile with a read, not retry the mutation',
  );
  assert.equal(calls.at(-1)!.method, 'GET');
  assert.equal(query<HTMLElement>(root, '[role="status"]').textContent, '');
  dispose();

  native = [...initialNative];
  communityAvailable = true;
  const both = mountPluginsPage(root);
  await settle();
  assert.equal(
    query<HTMLElement>(root, '#community-plugins-section').hidden,
    false,
  );
  assert.ok(root.querySelector('[data-plugin="test-local"]'));
  assert.ok(root.querySelector('[data-native-plugin="cache"]'));
  const nativePosts = calls.filter(
    (call) => call.url.endsWith('/plugins/native') && call.method === 'POST',
  ).length;
  query<HTMLButtonElement>(
    query(root, '[data-native-plugin="cache"]'),
    '[data-native-action="disable"]',
  ).click();
  await settle();
  assert.equal(
    calls.filter(
      (call) => call.url.endsWith('/plugins/native') && call.method === 'POST',
    ).length,
    nativePosts + 1,
  );
  both();

  const lifecycle = new AbortController();
  instanceState.select(instance);
  const staleNative = createNativePluginsAPI(lifecycle.signal);
  const staleCommunity = createPluginsAPI(lifecycle.signal);
  instanceState.select({ ...instance, id: 'fixture-b', name: 'B' });
  await settle();
  assert.equal(staleNative.signal.aborted, true);
  assert.equal(staleCommunity.signal.aborted, true);
  const beforeStale = calls.length;
  await assert.rejects(staleNative.change('cache', 'disable'));
  await assert.rejects(
    staleCommunity.change(communityPlugin, { action: 'disable' }),
  );
  assert.equal(
    calls.length,
    beforeStale,
    'A→B stale native and community clients must not issue requests',
  );
  console.log(
    'Native plugin management navigation, API, controls and failure checks passed.',
  );
} finally {
  dom.cleanup();
}
