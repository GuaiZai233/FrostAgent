import assert from 'node:assert/strict';
import type { Plugin, PluginChange } from '../src/api/plugins';
import { instanceState } from '../src/instance-state';
import { mountPluginsPage } from '../src/pages/plugins';
import { createTestDOM, query, settle } from './dom-fixture';

const dom = createTestDOM();
try {
  const instance = {
    id: 'fixture-a',
    name: 'A',
    enabled: true,
    created_at: '',
  };
  instanceState.select(instance);
  const permissions = [
    'agent.tools.register',
    'agent.plugin_context.modify',
    'stickers.read',
    'stickers.collect',
    'stickers.summarize',
    'messages.send',
  ];
  const revoked = { grants: [], allSessions: false, sessions: [] };
  const authorized = { grants: permissions, allSessions: true, sessions: [] };
  const initial: Plugin = {
    id: 'sticker',
    source: 'bundled',
    version: '',
    permissions: [],
    stickerMode: 'go',
    installed: false,
    enabled: false,
    active: false,
    requiresRebind: false,
    revision: 'new',
    count: 0,
    audit: [],
    ...revoked,
  };
  const installed = {
    ...initial,
    installed: true,
    version: '1.0.0',
    permissions,
  };
  const active: Plugin = {
    ...installed,
    ...authorized,
    stickerMode: 'plugin',
    enabled: true,
    active: true,
  };
  const stopped: Plugin = { ...installed, stickerMode: 'plugin' };
  const uninstalled: Plugin = { ...initial, stickerMode: 'plugin' };
  let status = initial;
  const posts: { url: string; body: unknown }[] = [];
  let failure = 0;
  globalThis.fetch = async (input, init) => {
    if (init?.method === 'POST') {
      posts.push({ url: String(input), body: JSON.parse(String(init.body)) });
      if (failure)
        return Response.json({ error: `HTTP ${failure}` }, { status: failure });
    }
    // Keep a P7 card alongside the sticker card to catch misrouted actions.
    return Response.json({
      plugins: [{ ...initial, id: 'example', stickerMode: undefined }, status],
    });
  };
  const root = dom.root();
  const dispose = mountPluginsPage(root);
  await settle();
  const card = () => query(root, '[data-plugin="sticker"]');
  const action = (name: string) =>
    query<HTMLButtonElement>(card(), `[data-action="${name}"]`);
  const dialog = () => query(document, 'dialog').textContent!;
  const show = async (next: Plugin) => {
    status = next;
    query(root, '#plugins-refresh').click();
    await settle();
  };
  async function cancel() {
    const before = posts.length;
    query(document, '#confirm-cancel-btn').click();
    await settle();
    assert.equal(posts.length, before);
  }
  async function submit(change: PluginChange, next: Plugin) {
    const previous = status.revision;
    const before = posts.length;
    status = {
      ...next,
      revision: change.action === 'reload' ? previous : `rev-${before}`,
    };
    query(document, '#confirm-ok-btn').click();
    await settle();
    assert.equal(posts.length, before + 1);
    assert.deepEqual(posts.at(-1), {
      url: '/api/instances/fixture-a/plugins',
      body: { id: 'sticker', revision: previous, ...change },
    });
    assert.equal(
      card().querySelector('input[type=file], textarea, [data-action="purge"]'),
      null,
    );
  }
  assert.match(card().textContent!, /提供方：旧版 Go/);
  assert.equal(
    card().querySelector(
      'input, [data-action="rollback"], [data-action="purge"]',
    ),
    null,
  );
  assert.ok(
    root.querySelector('[data-plugin="example"] [data-action="purge"]'),
  );
  assert.deepEqual(
    [...card().querySelectorAll<HTMLElement>('[data-version]')].map(
      (button) => button.dataset.version,
    ),
    ['1.0.0', '1.1.0'],
  );
  const invalidVersion = query(card(), '[data-version="1.1.0"]');
  invalidVersion.dataset.version = 'unlisted';
  invalidVersion.click();
  await settle();
  assert.equal(document.querySelector('dialog'), null);
  assert.equal(posts.length, 0);
  query(card(), '[data-version="1.0.0"]').click();
  assert.match(dialog(), /fixture-a.*1\.0\.0.*加权选图.*旧版 Go 继续/);
  await submit({ action: 'install', version: '1.0.0' }, installed);
  assert.ok(action('enable').disabled);
  action('grant').click();
  assert.match(
    dialog(),
    /messages.send.*全部合法会话共享原有图片库.*自动收集群表情包.*跨会话选图.*视觉模型.*临时会话.*管理员收集.*不新增工具归档/,
  );
  await cancel();
  assert.ok(action('enable').disabled);
  action('grant').click();
  await submit(
    { action: 'grant', ...authorized, confirm: true },
    { ...installed, ...authorized },
  );
  action('enable').click();
  assert.match(
    dialog(),
    /停止旧版 Go.*send_sticker.*steal_sticker.*不会自动恢复/,
  );
  await cancel();
  action('enable').click();
  await submit({ action: 'enable', confirm: true }, active);
  assert.match(card().textContent!, /提供方：TS 插件 · 运行中/);
  action('reload').click();
  assert.match(
    dialog(),
    /fixture-a.*表情包.*1\.0\.0.*内存.*未提交.*授权.*持久数据/,
  );
  await cancel();
  action('reload').click();
  await submit({ action: 'reload', confirm: true }, active);
  assert.match(query(root, '[role="status"]').textContent!, /已热重载/);
  action('disable').click();
  assert.match(dialog(), /保留授权.*不会自动恢复.*图片/);
  await submit({ action: 'disable' }, { ...stopped, ...authorized });
  assert.match(card().textContent!, /TS 插件 · 未运行/);
  action('enable').click();
  await submit({ action: 'enable', confirm: true }, active);
  action('revoke').click();
  await submit({ action: 'grant', ...revoked, confirm: true }, stopped);
  assert.ok(action('enable').disabled);
  await show(active);
  for (const version of ['1.1.0', '1.0.0']) {
    assert.equal(action('upgrade').dataset.version, version);
    action('upgrade').click();
    assert.match(dialog(), /插件将停用并清除原授权.*不会自动恢复.*图片/);
    await submit({ action: 'upgrade', version }, { ...stopped, version });
    assert.ok(action('enable').disabled);
    assert.match(card().textContent!, /TS 插件 · 未运行/);
  }
  action('uninstall').click();
  assert.match(dialog(), /撤销授权.*不会自动恢复.*图片/);
  await submit({ action: 'uninstall' }, uninstalled);
  action('rollback').click();
  assert.match(dialog(), /停止 TS 插件并清除其授权.*旧版 Go.*图片/);
  await cancel();
  action('rollback').click();
  await submit({ action: 'rollback', confirm: true }, initial);
  assert.match(card().textContent!, /提供方：旧版 Go/);

  await show({ ...installed, ...authorized });
  action('enable').click();
  failure = 500;
  await submit(
    { action: 'enable', confirm: true },
    { ...active, active: false, error: '缺少依赖 <img>' },
  );
  assert.match(root.textContent!, /HTTP 500/);
  assert.match(card().textContent!, /缺少依赖[\s\S]*TS 插件 · 未运行/);
  assert.match(card().textContent!, /停用后重新启用，或手动恢复旧版 Go/);
  assert.equal(card().querySelector('img'), null);
  action('rollback').click();
  failure = 409;
  await submit({ action: 'rollback', confirm: true }, active);
  failure = 0;
  assert.match(root.textContent!, /HTTP 409/);
  assert.match(card().textContent!, /TS 插件 · 运行中/);
  for (const invalid of [
    { ...installed, grants: permissions, sessions: ['one'] },
    { ...installed, allSessions: true, grants: permissions.slice(0, -1) },
    { ...installed, allSessions: true, permissions: [] },
  ]) {
    await show(invalid);
    assert.ok(action('enable').disabled);
  }
  await show({ ...installed, source: 'local' });
  assert.equal(card().querySelector('input, button'), null);
  await show({ ...uninstalled, requiresRebind: true });
  assert.equal(
    card().querySelector('[data-action="grant"], [data-action="enable"]'),
    null,
  );
  const before = posts.length;
  action('rollback').click();
  assert.match(dialog(), /fixture-a/);
  instanceState.select({ ...instance, id: 'fixture-b' });
  await settle();
  assert.equal(document.querySelector('dialog'), null);
  assert.equal(
    posts.length,
    before,
    'a rollback must not follow an instance change',
  );
  dispose();
  console.log(
    'Sticker provider, consent, rollback and isolation checks passed.',
  );
} finally {
  dom.cleanup();
}
