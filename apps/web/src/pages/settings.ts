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
  let scrollFrameId: number | null = null;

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

  const ensureActiveTabVisible = (activeItem: HTMLAnchorElement | null) => {
    if (!activeItem || navEl.scrollWidth <= navEl.clientWidth) return;
    const padding = 8;
    if (activeItem.offsetParent === navEl) {
      const itemLeft = activeItem.offsetLeft;
      const itemRight = itemLeft + activeItem.offsetWidth;
      const viewLeft = navEl.scrollLeft;
      const viewRight = viewLeft + navEl.clientWidth;
      if (itemLeft < viewLeft) {
        navEl.scrollLeft = Math.max(0, itemLeft - padding);
      } else if (itemRight > viewRight) {
        const maxScrollLeft = Math.max(0, navEl.scrollWidth - navEl.clientWidth);
        navEl.scrollLeft = Math.min(maxScrollLeft, itemRight - navEl.clientWidth + padding);
      }
      return;
    }

    const navRect = navEl.getBoundingClientRect();
    const itemRect = activeItem.getBoundingClientRect();
    const visibleLeft = navRect.left + navEl.clientLeft;
    const visibleRight = visibleLeft + navEl.clientWidth;
    if (visibleRight <= visibleLeft) return;
    if (itemRect.left < visibleLeft) {
      navEl.scrollLeft = Math.max(0, navEl.scrollLeft - (visibleLeft - itemRect.left) - padding);
    } else if (itemRect.right > visibleRight) {
      const maxScrollLeft = Math.max(0, navEl.scrollWidth - navEl.clientWidth);
      navEl.scrollLeft = Math.min(
        maxScrollLeft,
        navEl.scrollLeft + (itemRect.right - visibleRight) + padding,
      );
    }
  };

  const scheduleActiveTabScroll = (activeItem: HTMLAnchorElement | null) => {
    ensureActiveTabVisible(activeItem);
    if (typeof window.requestAnimationFrame !== 'function') return;
    if (scrollFrameId !== null && typeof window.cancelAnimationFrame === 'function') {
      window.cancelAnimationFrame(scrollFrameId);
    }
    scrollFrameId = window.requestAnimationFrame(() => {
      scrollFrameId = null;
      if (!unmounted) {
        ensureActiveTabVisible(activeItem);
      }
    });
  };

  const syncNavActive = (tabKey: SettingsTabKey) => {
    let activeItem: HTMLAnchorElement | null = null;
    navEl.querySelectorAll<HTMLAnchorElement>('[data-settings-tab]').forEach((item) => {
      const isCurrent = item.dataset.settingsTab === tabKey;
      item.classList.toggle('active', isCurrent);
      if (isCurrent) {
        item.setAttribute('aria-current', 'page');
        activeItem = item;
      } else {
        item.removeAttribute('aria-current');
      }
    });
    scheduleActiveTabScroll(activeItem);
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
    if (nextTab === activeTab) {
      if (window.location.hash !== nextHash) {
        try {
          window.history.replaceState(null, '', nextHash);
        } catch {
          // Ignore environments where replaceState is restricted.
        }
      }
      return;
    }
    if (window.location.hash !== nextHash) {
      try {
        window.history.pushState(null, '', nextHash);
      } catch {
        window.location.hash = nextHash;
        return;
      }
    }
    activeTab = nextTab;
    mountTab(nextTab);
  });

  mountTab(activeTab);

  return () => {
    unmounted = true;
    if (scrollFrameId !== null && typeof window.cancelAnimationFrame === 'function') {
      window.cancelAnimationFrame(scrollFrameId);
      scrollFrameId = null;
    }
    cleanupSubpage();
  };
}
