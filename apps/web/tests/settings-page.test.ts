import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createTestDOM, emit, query, settle } from './dom-fixture';
import { instanceState } from '../src/instance-state';
import { router } from '../src/router';
import { mountSettingsPage } from '../src/pages/settings';
import { SETTINGS_TABS, resolveSettingsRedirect } from '../src/pages/settings-tabs';

const dom = createTestDOM('https://panel.example/#/settings');
const globals = ['Element', 'MutationObserver'] as const;
const previousGlobals = globals.map((key) =>
  Object.getOwnPropertyDescriptor(globalThis, key),
);
for (const key of globals) {
  Object.defineProperty(globalThis, key, {
    configurable: true,
    value: dom.window[key],
  });
}
dom.window.matchMedia = () =>
  ({ matches: false, addEventListener() {} }) as unknown as MediaQueryList;

let resolveStorageFetch: ((response: Response) => void) | undefined;
globalThis.fetch = async (input) => {
  const path = new URL(
    input instanceof Request ? input.url : String(input),
    dom.window.location.origin,
  ).pathname;
  if (path === '/api/storage') {
    if (resolveStorageFetch) {
      return new Promise<Response>((resolve) => {
        resolveStorageFetch = resolve;
      });
    }
    return Response.json({ backend: 'sqlite', dsn: '' });
  }
  if (path === '/api/instances') {
    return Response.json({
      instances: [
        { id: 'fixture-a', name: 'Alpha', enabled: true, created_at: '' },
        { id: 'fixture-b', name: 'Beta', enabled: false, created_at: '' },
      ],
      next_name: 'Gamma',
    });
  }
  return Response.json({});
};

const root = dom.root();
let cleanup: (() => void) | undefined;

try {
  // 1. Default tab falls back to the first sub-nav item ('storage') and renders all 6 tabs.
  instanceState.select(null);
  cleanup = mountSettingsPage(root);
  await settle();

  assert.equal(root.querySelector('h1')?.textContent, '系统设置');
  const navLinks = Array.from(
    root.querySelectorAll<HTMLAnchorElement>('.settings-subnav .settings-nav-item'),
  );
  assert.deepEqual(
    navLinks.map((link) => link.dataset.settingsTab),
    SETTINGS_TABS.map((tab) => tab.key),
  );
  assert.equal(navLinks[0].classList.contains('active'), true);
  assert.equal(navLinks[0].getAttribute('aria-current'), 'page');
  assert.equal(root.querySelector('h2')?.textContent, '数据库设置');

  // 2. Switching to credentials, editing an unsaved input, then switching away invokes cleanup.
  emit(query(root, '[data-settings-tab="credentials"]'), 'click');
  assert.equal(dom.window.location.hash, '#/settings?tab=credentials');
  assert.equal(
    query(root, '[data-settings-tab="credentials"]').classList.contains('active'),
    true,
  );
  assert.equal(
    query(root, '[data-settings-tab="storage"]').classList.contains('active'),
    false,
  );
  const tokenInput = query<HTMLInputElement>(root, '#control-token-input');
  tokenInput.value = 'synthetic-secret-draft';

  emit(query(root, '[data-settings-tab="backup"]'), 'click');
  assert.equal(dom.window.location.hash, '#/settings?tab=backup');
  assert.equal(
    tokenInput.value,
    '',
    'switching tabs must invoke the outgoing subpage cleanup function',
  );
  assert.equal(root.querySelector('h2')?.textContent, '备份与还原');
  assert.equal(
    query<HTMLButtonElement>(root, '#settings-quick-config').disabled,
    true,
    'quick config button must be disabled in backup-restore when no instance is selected',
  );
  assert.match(root.textContent || '', /请先创建或选择实例/);
  assert.equal(
    query<HTMLInputElement>(root, '#restore-instance-file').disabled,
    false,
    'global instance restore remains usable without a selected instance',
  );
  assert.equal(
    query<HTMLButtonElement>(root, '#global-download-button').disabled,
    false,
    'global settings download remains usable without a selected instance',
  );

  // 3. Instance-guarded tabs show mountInstanceRequired inside the content panel while keeping sub-nav alive.
  emit(query(root, '[data-settings-tab="commands"]'), 'click');
  assert.equal(dom.window.location.hash, '#/settings?tab=commands');
  assert.match(root.querySelector('#settings-tab-content')?.textContent || '', /请选择实例/);
  assert.equal(
    root.querySelectorAll('.settings-subnav .settings-nav-item').length,
    SETTINGS_TABS.length,
  );

  // 4. Lazy subpage ('frontend') mounts inside the right content panel without errors.
  emit(query(root, '[data-settings-tab="frontend"]'), 'click');
  await settle();
  assert.equal(dom.window.location.hash, '#/settings?tab=frontend');
  assert.equal(root.querySelector('h2')?.textContent, '网页端外观设置');

  // 4b. Selecting an instance enables quick config inside backup-restore and opens openQuickConfig.
  instanceState.select({ id: 'fixture-a', name: 'Alpha', enabled: true, created_at: '' });
  emit(query(root, '[data-settings-tab="backup"]'), 'click');
  const quickBtn = query<HTMLButtonElement>(root, '#settings-quick-config');
  assert.equal(quickBtn.disabled, false);
  quickBtn.click();
  await settle();
  const quickSelect = query<HTMLSelectElement>(document, '#instance-copy-source');
  assert.deepEqual(
    Array.from(quickSelect.options, (option) => option.value),
    ['', 'fixture-b'],
  );
  query<HTMLButtonElement>(document, 'dialog .dialog-close-btn').click();
  instanceState.select(null);

  cleanup();
  cleanup = undefined;

  // 5. Router legacy redirects + global sidebar active path continuity.
  const navigatedPaths: string[] = [];
  const offNavigate = router.onNavigate((path) => navigatedPaths.push(path));
  router.register('/overview', '概览', (el) => {
    el.textContent = 'overview';
  });
  router.register('/settings', '系统设置', mountSettingsPage);
  router.registerRedirect(resolveSettingsRedirect);

  const routerRoot = dom.root();
  dom.window.location.hash = '#/settings/behavior';
  router.init(routerRoot);
  await settle();
  assert.equal(dom.window.location.hash, '#/settings?tab=backend');
  assert.equal(navigatedPaths.at(-1), '/settings');
  assert.equal(
    query(routerRoot, '[data-settings-tab="backend"]').classList.contains('active'),
    true,
  );
  assert.match(routerRoot.querySelector('#settings-tab-content')?.textContent || '', /请选择实例/);

  const nextHash = () =>
    new Promise<void>((resolve) =>
      dom.window.addEventListener('hashchange', () => resolve(), { once: true }),
    );
  const waitBackup = nextHash();
  dom.window.location.hash = '#/settings/backup';
  await waitBackup;
  await settle();
  assert.equal(dom.window.location.hash, '#/settings?tab=backup');
  assert.equal(navigatedPaths.at(-1), '/settings');
  assert.equal(routerRoot.querySelector('h2')?.textContent, '备份与还原');

  offNavigate();

  // 6. CSS layout contracts: narrowed centered settings shell + mobile horizontal fallback.
  const componentsCss = readFileSync('src/styles/components.css', 'utf8');
  assert.match(componentsCss, /\.page-container\.settings-page\s*\{[^}]*max-width:/);
  assert.match(componentsCss, /\.settings-nav-item\.active::before\s*\{/);
  assert.match(componentsCss, /@media\s*\(max-width:\s*900px\)\s*\{[\s\S]*?\.settings-subnav\s*\{[\s\S]*?overflow-x:\s*auto/);
} finally {
  cleanup?.();
  instanceState.select(null);
  dom.cleanup();
  globals.forEach((key, index) => {
    const descriptor = previousGlobals[index];
    if (descriptor) Object.defineProperty(globalThis, key, descriptor);
    else Reflect.deleteProperty(globalThis, key);
  });
}

console.log('PASS: settings sub-nav layout, query-tab routing, cleanup lifecycle, instance guards, and legacy redirects');
