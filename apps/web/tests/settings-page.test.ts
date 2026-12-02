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

let storageFetches = 0;
let globalSettingsDownloads = 0;
let restoreCalls = 0;
let resolveStorageFetch: ((response: Response) => void) | undefined;
globalThis.fetch = async (input) => {
  const path = new URL(
    input instanceof Request ? input.url : String(input),
    dom.window.location.origin,
  ).pathname;
  if (path === '/api/storage') {
    storageFetches++;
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
  if (path === '/api/instances/global/backup/settings') {
    globalSettingsDownloads++;
    return new Response(new Blob(['{}'], { type: 'application/json' }), {
      headers: { 'Content-Type': 'application/json' },
    });
  }
  if (path === '/api/instances/restore') {
    restoreCalls++;
    return Response.json({ id: 'fixture-c', name: 'Gamma', enabled: false, created_at: '' });
  }
  return Response.json({});
};

const root = dom.root();
let cleanup: (() => void) | undefined;

const nextHashChange = () =>
  new Promise<void>((resolve) =>
    dom.window.addEventListener('hashchange', () => resolve(), { once: true }),
  );

function mockFileSelection(input: HTMLInputElement, name: string, content = '{}'): void {
  const file = new dom.window.File([content], name, { type: 'application/json' });
  Object.defineProperty(input, 'files', {
    configurable: true,
    value: {
      length: 1,
      0: file,
      item: (index: number) => (index === 0 ? file : null),
    },
  });
  input.dispatchEvent(new dom.window.Event('change', { bubbles: true }));
}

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

  // 2b. Option A: Without a selected instance, backup-restore is browsable and quick config is visible,
  //     but ALL backup/restore operations (instance & global) are disabled and fire no requests.
  assert.equal(
    query<HTMLButtonElement>(root, '#settings-quick-config').disabled,
    true,
    'quick config button must be disabled in backup-restore when no instance is selected',
  );
  assert.match(root.textContent || '', /请先创建或选择实例/);
  assert.equal(root.querySelectorAll('[data-control-download]').length, 0);
  for (const selector of [
    '#settings-quick-config',
    '#restore-instance-file',
    '#restore-instance-button',
    '#settings-import-file',
    '#settings-import-button',
    '#memory-import-file',
    '#memory-import-button',
    '#global-download-button',
    '#global-import-file',
    '#global-import-button',
    '#global-security-download-button',
    '#security-import-file',
    '#security-import-button',
  ]) {
    assert.equal(
      query<HTMLButtonElement | HTMLInputElement>(root, selector).disabled,
      true,
      `${selector} must be disabled when no instance is selected`,
    );
  }
  const partButtons = Array.from(root.querySelectorAll<HTMLButtonElement>('.backup-download'));
  assert.equal(partButtons.length, 4);
  for (const button of partButtons) {
    assert.equal(button.disabled, true);
  }
  mockFileSelection(query<HTMLInputElement>(root, '#restore-instance-file'), 'backup.zip', 'zip');
  assert.equal(query<HTMLButtonElement>(root, '#restore-instance-button').disabled, true);
  query<HTMLButtonElement>(root, '#restore-instance-button').click();
  query<HTMLButtonElement>(root, '#global-download-button').click();
  await settle();
  assert.equal(restoreCalls, 0);
  assert.equal(globalSettingsDownloads, 0);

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

  // 4b. Selecting an instance re-enables backup/restore controls and quick config opens openQuickConfig.
  instanceState.select({ id: 'fixture-a', name: 'Alpha', enabled: true, created_at: '' });
  emit(query(root, '[data-settings-tab="backup"]'), 'click');
  for (const selector of [
    '#settings-quick-config',
    '#restore-instance-file',
    '#settings-import-file',
    '#memory-import-file',
    '#global-download-button',
    '#global-import-file',
    '#global-security-download-button',
    '#security-import-file',
  ]) {
    assert.equal(
      query<HTMLButtonElement | HTMLInputElement>(root, selector).disabled,
      false,
      `${selector} must be enabled when an instance is selected`,
    );
  }
  assert.ok(
    query<HTMLButtonElement>(root, '#global-security-download-button').dataset.controlDownload,
  );
  assert.equal(root.querySelectorAll('[data-control-download]').length, 6);
  mockFileSelection(query<HTMLInputElement>(root, '#restore-instance-file'), 'backup.zip', 'zip');
  assert.equal(query<HTMLButtonElement>(root, '#restore-instance-button').disabled, false);
  mockFileSelection(query<HTMLInputElement>(root, '#global-import-file'), 'global.json', '{}');
  assert.equal(query<HTMLButtonElement>(root, '#global-import-button').disabled, false);
  query<HTMLButtonElement>(root, '#global-download-button').click();
  await settle();
  assert.equal(globalSettingsDownloads, 1);

  const quickBtn = query<HTMLButtonElement>(root, '#settings-quick-config');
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

  // 5. Router legacy redirects + global sidebar active path continuity + prototype-key safety.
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

  const waitBackup = nextHashChange();
  dom.window.location.hash = '#/settings/backup';
  await waitBackup;
  await settle();
  assert.equal(dom.window.location.hash, '#/settings?tab=backup');
  assert.equal(navigatedPaths.at(-1), '/settings');
  assert.equal(routerRoot.querySelector('h2')?.textContent, '备份与还原');

  for (const protoTab of ['constructor', '__proto__', 'toString']) {
    const waitProto = nextHashChange();
    dom.window.location.hash = `#/settings?tab=${protoTab}`;
    await waitProto;
    await settle();
    const storageNav = query(routerRoot, '[data-settings-tab="storage"]');
    assert.equal(storageNav.classList.contains('active'), true, `${protoTab} must highlight fallback tab`);
    assert.equal(storageNav.getAttribute('aria-current'), 'page');
    assert.equal(routerRoot.querySelector('h2')?.textContent, '数据库设置');
  }

  // 6. Clicking already-selected tab on bare #/settings replaces URL without pushing duplicate history.
  const waitOverview = nextHashChange();
  dom.window.location.hash = '#/overview';
  await waitOverview;
  await settle();

  const waitBareSettings = nextHashChange();
  dom.window.location.hash = '#/settings';
  await waitBareSettings;
  await settle();

  const historyLenBeforeClick = dom.window.history.length;
  const fetchesBeforeActiveClick = storageFetches;
  emit(query(routerRoot, '[data-settings-tab="storage"]'), 'click');
  assert.equal(dom.window.location.hash, '#/settings?tab=storage');
  assert.equal(
    dom.window.history.length,
    historyLenBeforeClick,
    'clicking already-active storage tab must replaceState rather than pushState',
  );
  assert.equal(storageFetches, fetchesBeforeActiveClick);

  const waitBackToOverview = nextHashChange();
  dom.window.history.back();
  await waitBackToOverview;
  await settle();
  assert.equal(
    dom.window.location.hash,
    '#/overview',
    'Back after clicking active tab on bare #/settings must leave settings instead of repeating storage',
  );

  // 7. Switching storage -> backup then Back/Forward mounts the target subpage ONCE (no popstate+hashchange double fetch).
  const waitStorage = nextHashChange();
  dom.window.location.hash = '#/settings?tab=storage';
  await waitStorage;
  await settle();
  const fetchesAtStorage = storageFetches;

  emit(query(routerRoot, '[data-settings-tab="backup"]'), 'click');
  await settle();
  assert.equal(dom.window.location.hash, '#/settings?tab=backup');
  assert.equal(storageFetches, fetchesAtStorage);

  const waitBackToStorage = nextHashChange();
  dom.window.history.back();
  await waitBackToStorage;
  await settle();
  assert.equal(dom.window.location.hash, '#/settings?tab=storage');
  assert.equal(routerRoot.querySelector('h2')?.textContent, '数据库设置');
  assert.equal(
    storageFetches,
    fetchesAtStorage + 1,
    'Back navigation to storage must mount and fetch GET /api/storage exactly once',
  );

  const waitForwardToBackup = nextHashChange();
  dom.window.history.forward();
  await waitForwardToBackup;
  await settle();
  assert.equal(dom.window.location.hash, '#/settings?tab=backup');
  assert.equal(routerRoot.querySelector('h2')?.textContent, '备份与还原');
  assert.equal(
    query(routerRoot, '[data-settings-tab="backup"]').classList.contains('active'),
    true,
  );
  assert.equal(storageFetches, fetchesAtStorage + 1);

  // 8. Narrow-viewport (375px) direct deep-link & history navigation scroll active tab into horizontal sub-nav without scrolling window.
  const proto = dom.window.HTMLElement.prototype;
  const origClientWidth = Object.getOwnPropertyDescriptor(proto, 'clientWidth');
  const origScrollWidth = Object.getOwnPropertyDescriptor(proto, 'scrollWidth');
  const origGetBoundingClientRect = proto.getBoundingClientRect;
  const origScrollTo = dom.window.scrollTo;
  let windowScrollCalls = 0;
  dom.window.scrollTo = () => {
    windowScrollCalls++;
  };
  Object.defineProperties(proto, {
    clientWidth: {
      configurable: true,
      get() {
        if ((this as HTMLElement).classList?.contains('settings-subnav')) return 341;
        return origClientWidth?.get ? origClientWidth.get.call(this) : 0;
      },
    },
    scrollWidth: {
      configurable: true,
      get() {
        if ((this as HTMLElement).classList?.contains('settings-subnav')) return 850;
        return origScrollWidth?.get ? origScrollWidth.get.call(this) : 0;
      },
    },
  });
  proto.getBoundingClientRect = function () {
    const el = this as HTMLElement;
    if (el.classList?.contains('settings-subnav')) {
      return { left: 17, right: 358, top: 72, bottom: 120, width: 341, height: 48, x: 17, y: 72, toJSON() {} } as DOMRect;
    }
    const tab = el.dataset?.settingsTab;
    if (tab) {
      const index = SETTINGS_TABS.findIndex((item) => item.key === tab);
      const nav = el.closest<HTMLElement>('.settings-subnav');
      const scrollLeft = nav?.scrollLeft ?? 0;
      const baseLeft = 24 + index * 140 - scrollLeft;
      return { left: baseLeft, right: baseLeft + 116, top: 78, bottom: 114, width: 116, height: 36, x: baseLeft, y: 78, toJSON() {} } as DOMRect;
    }
    return origGetBoundingClientRect.call(this);
  };

  try {
    const waitCommands = nextHashChange();
    dom.window.location.hash = '#/settings?tab=commands';
    await waitCommands;
    await settle();

    const subnav = query<HTMLElement>(routerRoot, '.settings-subnav');
    const commandsTab = query<HTMLAnchorElement>(routerRoot, '[data-settings-tab="commands"]');
    const cmdRect = commandsTab.getBoundingClientRect();
    assert.ok(subnav.scrollLeft > 0, 'opening commands on narrow viewport must scroll subnav horizontally');
    assert.ok(cmdRect.left >= 17 && cmdRect.right <= 358, `active commands tab (${cmdRect.left}..${cmdRect.right}) must be inside visible strip (17..358)`);
    assert.equal(windowScrollCalls, 0, 'horizontal tab alignment must not scroll the whole page');

    // Back to backup -> active backup tab must stay visible inside strip
    const waitBackBackup = nextHashChange();
    dom.window.history.back();
    await waitBackBackup;
    await settle();
    const backupRect = query(routerRoot, '[data-settings-tab="backup"]').getBoundingClientRect();
    assert.ok(backupRect.left >= 17 && backupRect.right <= 358, 'Back navigation must keep active backup tab inside visible strip');

    // Forward to commands -> active commands tab scrolls back into visible strip
    const waitFwdCommands = nextHashChange();
    dom.window.history.forward();
    await waitFwdCommands;
    await settle();
    const cmdFwdRect = query(routerRoot, '[data-settings-tab="commands"]').getBoundingClientRect();
    assert.ok(cmdFwdRect.left >= 17 && cmdFwdRect.right <= 358, 'Forward navigation must scroll active commands tab back into visible strip');
    assert.equal(windowScrollCalls, 0);
  } finally {
    if (origClientWidth) Object.defineProperty(proto, 'clientWidth', origClientWidth);
    else Reflect.deleteProperty(proto, 'clientWidth');
    if (origScrollWidth) Object.defineProperty(proto, 'scrollWidth', origScrollWidth);
    else Reflect.deleteProperty(proto, 'scrollWidth');
    proto.getBoundingClientRect = origGetBoundingClientRect;
    dom.window.scrollTo = origScrollTo;
  }

  offNavigate();

  // 9. CSS layout & heading selector contracts.
  const componentsCss = readFileSync('src/styles/components.css', 'utf8');
  assert.match(componentsCss, /\.backup-section-heading\s+h3\s*\{/);
  assert.match(componentsCss, /\.backup-panel-heading\s+h4\s*\{/);
  assert.doesNotMatch(componentsCss, /\.backup-section-heading\s+h2\s*\{/);
  assert.doesNotMatch(componentsCss, /\.backup-panel-heading\s+h3\s*\{/);
  assert.match(componentsCss, /\.page-container\.settings-page\s*\{[^}]*max-width:/);
  assert.match(componentsCss, /\.settings-nav-item\.active::before\s*\{/);
  const mobileMediaMatch = componentsCss.match(
    /@media\s*\(max-width:\s*900px\)\s*\{\s*\.settings-shell[\s\S]*?\.settings-subnav\s*\{([^}]*)\}/,
  );
  assert.ok(mobileMediaMatch, 'mobile @media rule for .settings-subnav must exist');
  const mobileSubnavRule = mobileMediaMatch[1];
  assert.match(mobileSubnavRule, /position:\s*relative;/);
  assert.match(mobileSubnavRule, /top:\s*auto;/);
  assert.match(mobileSubnavRule, /overflow-x:\s*auto;/);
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

console.log('PASS: settings sub-nav layout, Option A backup guards, single-path history traversal, prototype safety, and narrow scroll alignment');
