import { icon } from '../components/icons';
import { mountInstanceRequired } from '../components/instance-required';
import { instanceState } from '../instance-state';
import { lazyMount } from '../lazy-page';
import type { PageMountFn } from '../router';
import { mountAccessCredentialsPage } from './access-credentials';
import { mountBackupRestorePage } from './backup-restore';
import { mountCommandSettingsPage } from './command-settings';
import {
  SETTINGS_TABS,
  getSettingsTabMeta,
  parseSettingsTabFromHash,
  resolveSettingsTabKey,
  settingsTabHash,
  type SettingsTabKey,
} from './settings-tabs';
import { mountStorageSettingsPage } from './storage-settings';

const mountBackendSettingsPage = lazyMount(() =>
  import('./backend-settings').then(
    ({ mountBackendSettingsPage }) => mountBackendSettingsPage,
  ),
);

const mountFrontendSettingsPage = lazyMount(() =>
  import('./frontend-settings').then(
    ({ mountFrontendSettingsPage }) => mountFrontendSettingsPage,
  ),
);

const tabMounts: Record<SettingsTabKey, PageMountFn> = {
  storage: mountStorageSettingsPage,
  backup: mountBackupRestorePage,
  backend: mountBackendSettingsPage,
  frontend: mountFrontendSettingsPage,
  credentials: mountAccessCredentialsPage,
  commands: mountCommandSettingsPage,
};

export function mountSettingsPage(container: HTMLElement): () => void {
  let unmounted = false;
  let activeTab = parseSettingsTabFromHash(window.location.hash);
  let subCleanup: (() => void) | null = null;

  container.innerHTML = `
    <div class="page-container settings-page fade-in">
      <header class="pb-1">
        <h1 class="page-title">系统设置</h1>
      </header>

      <div class="settings-shell">
        <nav class="settings-subnav" aria-label="系统设置导航">
          ${SETTINGS_TABS.map(
            (tab) => `
            <a
              href="${settingsTabHash(tab.key)}"
              class="settings-nav-item ${tab.key === activeTab ? 'active' : ''}"
              data-settings-tab="${tab.key}"
              ${tab.key === activeTab ? 'aria-current="page"' : ''}
            >
              <span class="settings-nav-icon">${icon(tab.iconName, 'w-4 h-4')}</span>
              <span class="settings-nav-label">${tab.label}</span>
            </a>
          `,
          ).join('')}
        </nav>

        <section class="settings-content" id="settings-tab-content"></section>
      </div>
    </div>
  `;

  const navEl = container.querySelector<HTMLElement>('.settings-subnav')!;
  const contentEl = container.querySelector<HTMLElement>('#settings-tab-content')!;

  const cleanupSubpage = () => {
    if (!subCleanup) return;
    const cleanup = subCleanup;
    subCleanup = null;
    try {
      cleanup();
    } catch (err) {
      console.error('Settings tab cleanup error:', err);
    }
  };

  const syncNavActive = (tabKey: SettingsTabKey) => {
    navEl.querySelectorAll<HTMLAnchorElement>('[data-settings-tab]').forEach((item) => {
      const isCurrent = item.dataset.settingsTab === tabKey;
      item.classList.toggle('active', isCurrent);
      if (isCurrent) {
        item.setAttribute('aria-current', 'page');
      } else {
        item.removeAttribute('aria-current');
      }
    });
  };

  const mountTab = (tabKey: SettingsTabKey) => {
    if (unmounted) return;
    cleanupSubpage();
    syncNavActive(tabKey);
    contentEl.innerHTML = '';

    const panel = document.createElement('div');
    contentEl.appendChild(panel);

    const meta = getSettingsTabMeta(tabKey);
    if (meta.requiresInstance && !instanceState.selected) {
      mountInstanceRequired(panel);
      return;
    }

    const cleanup = tabMounts[meta.key](panel);
    if (typeof cleanup === 'function') {
      subCleanup = cleanup;
    }
  };

  navEl.addEventListener('click', (event) => {
    const link = (event.target as Element | null)?.closest<HTMLAnchorElement>('[data-settings-tab]');
    if (!link) return;
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) {
      return;
    }
    event.preventDefault();
    const nextTab = resolveSettingsTabKey(link.dataset.settingsTab);
    const nextHash = settingsTabHash(nextTab);
    if (window.location.hash !== nextHash) {
      try {
        window.history.pushState(null, '', nextHash);
      } catch {
        window.location.hash = nextHash;
      }
    }
    if (nextTab !== activeTab) {
      activeTab = nextTab;
      mountTab(nextTab);
    }
  });

  const handlePopState = () => {
    if (unmounted) return;
    const hash = window.location.hash;
    if (hash !== '#/settings' && !hash.startsWith('#/settings?')) return;
    const nextTab = parseSettingsTabFromHash(hash);
    if (nextTab !== activeTab) {
      activeTab = nextTab;
      mountTab(nextTab);
    }
  };
  window.addEventListener('popstate', handlePopState);

  mountTab(activeTab);

  return () => {
    unmounted = true;
    window.removeEventListener('popstate', handlePopState);
    cleanupSubpage();
  };
}
