import assert from 'node:assert/strict';
import { createTestDOM, query, settle } from './dom-fixture';
import { setControlToken } from '../src/api/control-auth';
import type { Plugin, PluginDataOverview } from '../src/api/plugins';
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
  let plugin: Plugin = {
    id: 'test-local',
    source: 'local',
    version: '1.0.0',
    permissions: ['test.read'],
    installed: true,
    enabled: false,
    active: false,
    requiresRebind: false,
    grants: [],
    sessions: [],
    allSessions: false,
    revision: 'opaque:1',
    count: 0,
    audit: [],
  };
  const overview: PluginDataOverview = {
    instanceId: instance.id,
    usage: {
      instanceId: instance.id,
      instanceBytes: 1024,
      instanceLimitBytes: 0,
      assetPhysicalBytes: 512,
      plugins: [],
    },
    limits: { instanceBytes: 0, pluginBytes: {} },
    owners: [
      {
        pluginId: 'residual-owner',
        storageVersion: 2,
        usage: {
          pluginId: 'residual-owner',
          databaseBytes: 300,
          kvBytes: 200,
          fileBytes: 100,
          assetBytes: 424,
          totalBytes: 1024,
          limitBytes: 0,
        },
        limitBytes: 0,
        native: false,
      },
      {
        pluginId: 'files',
        storageVersion: 0,
        usage: {
          pluginId: 'files',
          databaseBytes: 0,
          kvBytes: 0,
          fileBytes: 0,
          assetBytes: 0,
          totalBytes: 0,
          limitBytes: 0,
        },
        limitBytes: 0,
        native: true,
      },
      {
        pluginId: 'installed-disabled',
        storageVersion: 1,
        usage: {
          pluginId: 'installed-disabled',
          databaseBytes: 64,
          kvBytes: 0,
          fileBytes: 0,
          assetBytes: 0,
          totalBytes: 64,
          limitBytes: 0,
        },
        limitBytes: 0,
        native: false,
        installed: true,
      },
    ],
    nativeBuiltins: ['files'],
  };
  const calls: { url: string; body?: unknown }[] = [];
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    const body =
      init?.method === 'POST' && init.body
        ? JSON.parse(String(init.body))
        : undefined;
    calls.push({ url, body });
    if (url.endsWith('/plugins/data')) return Response.json(overview);
    if (url.endsWith('/plugins/quota')) {
      if (body.instanceBytes !== undefined)
        overview.limits.instanceBytes = body.instanceBytes;
      if (body.pluginId !== undefined) {
        overview.limits.pluginBytes[body.pluginId] = body.limitBytes;
        const owner = overview.owners.find(
          (item) => item.pluginId === body.pluginId,
        );
        if (owner) owner.limitBytes = body.limitBytes;
      }
      return Response.json(overview);
    }
    if (url.endsWith('/plugins/purge')) {
      overview.owners = overview.owners.filter(
        (item) => item.pluginId !== body.id,
      );
      return Response.json(overview);
    }
    if (url.endsWith('/plugins') && init?.method === 'POST') {
      if (body.action === 'uninstall') {
        plugin = { ...plugin, installed: false, enabled: false, grants: [] };
      }
      return Response.json({ plugins: [plugin] });
    }
    return Response.json({ plugins: [plugin] });
  };
  setControlToken('synthetic-token');
  instanceState.select(instance);
  const root = dom.root();
  const dispose = mountPluginsPage(root);
  await settle();
  assert.match(root.textContent!, /residual-owner/);
  assert.match(root.textContent!, /数据版本/);
  assert.match(root.textContent!, /实例总配额/);
  assert.equal(
    query<HTMLButtonElement>(root, '[data-overview-action="purge-owner"]')
      .disabled,
    false,
  );
  const rows = root.querySelectorAll('tr[data-owner]');
  assert.equal(rows.length, 3);
  const filesRow = Array.from(rows).find(
    (row) => (row as HTMLElement).dataset.owner === 'files',
  )!;
  assert.equal(
    (
      filesRow.querySelector(
        '[data-overview-action="purge-owner"]',
      ) as HTMLButtonElement
    ).disabled,
    true,
  );
  const installedRow = Array.from(rows).find(
    (row) => (row as HTMLElement).dataset.owner === 'installed-disabled',
  )!;
  assert.equal(
    (
      installedRow.querySelector(
        '[data-overview-action="purge-owner"]',
      ) as HTMLButtonElement
    ).disabled,
    true,
    'disabled but installed owners must not offer residual purge',
  );
  assert.match(installedRow.textContent!, /已安装/);

  const instanceQuota = query<HTMLInputElement>(root, '#plugin-instance-quota');
  instanceQuota.value = '2048';
  query<HTMLButtonElement>(
    root,
    '[data-overview-action="save-instance-quota"]',
  ).click();
  await settle();
  assert.deepEqual(
    calls.filter((call) => call.url.endsWith('/plugins/quota')).at(-1)!.body,
    {
      instanceBytes: 2048,
    },
  );
  const ownerRow = root.querySelector('tr[data-owner="residual-owner"]')!;
  query<HTMLInputElement>(ownerRow, '[name="plugin-limit"]').value = '512';
  query<HTMLButtonElement>(
    ownerRow,
    '[data-overview-action="save-plugin-quota"]',
  ).click();
  await settle();
  assert.deepEqual(
    calls.filter((call) => call.url.endsWith('/plugins/quota')).at(-1)!.body,
    {
      pluginId: 'residual-owner',
      limitBytes: 512,
    },
  );
  query<HTMLButtonElement>(
    root,
    '[data-overview-action="purge-owner"]',
  ).click();
  assert.match(query(document, 'dialog').textContent!, /永久删除/);
  query<HTMLButtonElement>(document, '#confirm-ok-btn').click();
  await settle();
  assert.deepEqual(
    calls.filter((call) => call.url.endsWith('/plugins/purge')).at(-1)!.body,
    {
      id: 'residual-owner',
      confirm: true,
    },
  );
  assert.equal(root.querySelector('tr[data-owner="residual-owner"]'), null);
  assert.match(root.textContent!, /业务数据已清理/);

  query<HTMLButtonElement>(root, '[data-action="uninstall"]').click();
  const checkbox = query<HTMLInputElement>(document, '#confirm-checkbox-input');
  assert.equal(
    checkbox.checked,
    false,
    'destructive uninstall data checkbox must default unchecked',
  );
  assert.match(
    query(document, 'dialog').textContent!,
    /业务数据和审计记录将保留/,
  );
  assert.match(
    query(document, 'dialog').textContent!,
    /同时删除该插件的全部数据（不可恢复）/,
  );
  checkbox.click();
  query<HTMLButtonElement>(document, '#confirm-ok-btn').click();
  await settle();
  assert.deepEqual(
    calls.filter((call) => call.url.endsWith('/plugins') && call.body).at(-1)!
      .body,
    {
      action: 'uninstall',
      id: 'test-local',
      revision: 'opaque:1',
      deleteData: true,
    },
  );

  plugin = {
    ...plugin,
    installed: true,
    requiresReauthorization: true,
    enabledIntent: true,
  };
  query<HTMLButtonElement>(root, '#plugins-refresh').click();
  await settle();
  assert.match(root.textContent!, /备份恢复后原授权已撤销/);
  assert.match(root.textContent!, /需重新授权/);
  dispose();
  console.log('Plugin data, quota, purge and uninstall opt-in checks passed.');
} finally {
  dom.cleanup();
}
