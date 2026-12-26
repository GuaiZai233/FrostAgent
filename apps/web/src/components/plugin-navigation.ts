import { createNativePluginsAPI, createPluginsAPI } from '../api/plugins';
import { instanceState } from '../instance-state';
import { router } from '../router';
import { icon } from './icons';

// Only expose the management entry after an authenticated, instance-scoped
// response. Native builtins exist in both default and plugin builds; the
// community path may legitimately return 404. Never keep the previous
// instance's entry while probing the next.
export function mountPluginNavigation(closeDrawer: () => void) {
  let probe: AbortController | undefined;
  async function update() {
    probe?.abort();
    document
      .querySelectorAll('.nav-item[data-path="/plugins"]')
      .forEach((item) => item.remove());
    if (!instanceState.selected) return;
    probe = new AbortController();
    const signal = probe.signal;
    try {
      await createNativePluginsAPI(signal).list();
    } catch {
      try {
        await createPluginsAPI(signal).list();
      } catch {
        // Unsupported builds and unauthorized sessions have no plugin entry.
        return;
      }
    }
    if (signal.aborted) return;
    document
      .querySelectorAll('.nav-item[data-path="/skills"]')
      .forEach((anchor) => {
        const link = document.createElement('a');
        link.href = '#/plugins';
        link.dataset.path = '/plugins';
        link.className = 'nav-item';
        link.classList.toggle('active', router.getCurrentPath() === '/plugins');
        link.innerHTML = `<span class="nav-icon">${icon('grid')}</span><span class="nav-label">插件管理</span>`;
        if (anchor.matches('.mobile-nav-link')) {
          link.classList.add('mobile-nav-link');
          link.addEventListener('click', closeDrawer);
        }
        anchor.after(link);
      });
  }
  window.addEventListener('instance-selected', update);
  window.addEventListener('control-credentials-changed', () => {
    void update();
    if (router.getCurrentPath() === '/plugins') router.refresh();
  });
  void update();
}
