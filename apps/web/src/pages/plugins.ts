import {
  createPluginsAPI,
  PluginRequestError,
  type Plugin,
  type PluginChange,
} from '../api/plugins';
import { confirmDialog } from '../components/confirm';
import { instanceState } from '../instance-state';
import { router } from '../router';
import { escapeHtml } from '../utils/formatters';
import { prepareStickerChange, stickerControls } from './sticker-plugin';

function scope({
  grants,
  sessions,
  allSessions,
}: Pick<Plugin, 'grants' | 'sessions' | 'allSessions'>) {
  if (!grants.length) return '无';
  return allSessions
    ? '本实例的全部合法会话'
    : `仅限会话 ID：${JSON.stringify(sessions)}`;
}

function grantEditor(plugin: Plugin) {
  return `
    <details class="text-sm">
      <summary class="cursor-pointer font-medium">修改授权</summary>
      <div class="flex flex-col gap-3 mt-3">
        <p>只勾选需要授予的权限。取消所有勾选可撤销授权。提交后插件将停用。</p>
        ${plugin.permissions
          .map(
            (name) => `
          <label class="flex items-center gap-2">
            <input type="checkbox" name="permission" value="${escapeHtml(name)}" ${plugin.grants.includes(name) ? 'checked' : ''}>
            ${escapeHtml(name)}
          </label>`,
          )
          .join('')}
        <label class="flex items-center gap-2">
          <input type="checkbox" name="allSessions" ${plugin.allSessions ? 'checked' : ''}>
          允许本实例的全部合法会话
        </label>
        <label>会话 ID 白名单（每行一个，精确匹配）
          <textarea class="textarea mt-1 w-full" rows="3" name="sessions" ${plugin.allSessions ? 'disabled' : ''}>${escapeHtml(plugin.sessions.join('\n'))}</textarea>
        </label>
        <div><button class="btn btn-outline btn-sm" data-action="grant">核对授权</button></div>
      </div>
    </details>`;
}

function isActiveJSPlugin(plugin: Plugin) {
  if (
    !plugin.installed ||
    plugin.requiresRebind ||
    !plugin.enabled ||
    !plugin.active ||
    plugin.error ||
    !plugin.version ||
    !plugin.revision ||
    !plugin.permissions.length ||
    plugin.grants.length !== plugin.permissions.length ||
    !plugin.permissions.every((name) => plugin.grants.includes(name)) ||
    plugin.allSessions !== (plugin.sessions.length === 0)
  )
    return false;
  if (plugin.id === 'sticker')
    return (
      plugin.source === 'bundled' &&
      plugin.stickerMode === 'plugin' &&
      plugin.allSessions
    );
  return (
    (plugin.id === 'builtin' && plugin.source === 'bundled') ||
    (plugin.id === 'localdemo' && plugin.source === 'local')
  );
}

function resourceDetails(r: Plugin['resources']) {
  // Treat an incomplete or malformed snapshot like a response from an older host.
  if (
    !r ||
    typeof r.busy !== 'boolean' ||
    ![
      r.calls,
      r.failures,
      r.timeouts,
      r.cancellations,
      r.quotaExceeded,
      r.lastDurationMicros,
      r.liveBytes,
      r.allocatedBytes,
      r.memoryLimitBytes,
      r.memoryLimitHits,
    ].every((value) => Number.isSafeInteger(value) && value >= 0) ||
    !r.memoryLimitBytes ||
    r.failures > r.calls ||
    r.timeouts + r.cancellations + r.quotaExceeded > r.failures
  )
    return '';

  const bytes = (n: number) =>
    n < 1048576 ? `${n} B` : `${Number((n / 1048576).toFixed(2))} MiB`;
  const duration = r.calls ? `${r.lastDurationMicros} 微秒` : '暂无';
  return `
    <details>
      <summary class="cursor-pointer">当前运行代资源 · ${r.busy ? '执行中' : '空闲'} · 已完成 ${r.calls} 次调用</summary>
      <div class="mt-2 flex flex-col gap-1">
        <p>失败 ${r.failures} 次（其中超时 ${r.timeouts}、取消 ${r.cancellations}、超额 ${r.quotaExceeded}）</p>
        <p>上次调用耗时：${duration}（含同步桥接，非 CPU 时间）</p>
        <p>引擎最近测得的存活内存：${r.liveBytes ? bytes(r.liveBytes) : '未测量'} · 存活额度：${bytes(r.memoryLimitBytes)} · 引擎命中 ${r.memoryLimitHits} 次</p>
        <p>累计分配：${bytes(r.allocatedBytes)}（含初始化和已释放的内存）</p>
        <p class="text-muted">仅统计本代 JS 调用，不代表业务提交或消息送达。热重载后重置，点击「刷新」查看最新状态。</p>
      </div>
    </details>`;
}

function pluginCard(plugin: Plugin, index: number) {
  const local = plugin.source === 'local';
  const bound = plugin.installed && !plugin.requiresRebind;
  const sticker = plugin.id === 'sticker';
  const activeJS = isActiveJSPlugin(plugin);
  const reload = activeJS
    ? '<button class="btn btn-outline btn-sm" data-action="reload">热重载</button>'
    : '';
  const state = plugin.requiresRebind
    ? '待重新验包'
    : !bound
      ? '未安装'
      : plugin.active
        ? '运行中'
        : plugin.enabled
          ? '已启用，尚未运行'
          : '已停用';
  const compatibility = plugin.error
    ? '请检查下方错误'
    : bound
      ? '安装时已通过校验'
      : '待验包';
  return `
    <article class="card p-4 flex flex-col gap-3 text-sm break-words" data-index="${index}" data-plugin="${escapeHtml(plugin.id)}">
      <header class="flex items-center flex-wrap gap-2">
        <h2 class="font-semibold break-all">${sticker ? '表情包 · TS 插件' : escapeHtml(plugin.id)}</h2>
        <span class="badge badge-outline">${local ? '本地独立安装' : '随程序分发'}</span>
        <span class="badge badge-outline">${state}</span>
      </header>
      <div class="flex flex-col gap-1">
        <p>版本：${escapeHtml(plugin.version) || '未安装'} · SDK / API 兼容性：${compatibility}</p>
        <p>声明权限：${escapeHtml(plugin.permissions.join('、')) || '无'}</p>
        <p>已授权：${escapeHtml(plugin.grants.join('、')) || '无'} · 会话范围：${escapeHtml(scope(plugin))}</p>
        ${sticker ? '' : `<p>业务计数：${escapeHtml(String(plugin.count))}</p>`}
        ${plugin.error ? `<p role="alert" class="text-destructive">${escapeHtml(plugin.error)}</p>` : ''}
        ${plugin.requiresRebind ? '<p>恢复后需重新验包、授权并启用，原授权不再有效。</p>' : ''}
      </div>
      ${activeJS ? resourceDetails(plugin.resources) : ''}
      ${sticker ? stickerControls(plugin, bound, reload) : pluginControls(plugin, bound, reload)}
      <details><summary class="cursor-pointer">审计记录（${plugin.audit.length}）</summary>
        <ul class="text-muted mt-2">${plugin.audit.map((event) => `<li>${escapeHtml(event)}</li>`).join('')}</ul>
      </details>
    </article>`;
}

function pluginControls(plugin: Plugin, bound: boolean, reload: string) {
  const local = plugin.source === 'local';
  const fullGrant = plugin.permissions.every((name) =>
    plugin.grants.includes(name),
  );
  const action = bound ? 'upgrade' : 'install';
  const label = plugin.requiresRebind
    ? '重新验包并安装'
    : bound
      ? '升级'
      : '安装';
  return `
      ${bound ? grantEditor(plugin) : ''}
      ${bound && !plugin.enabled && !fullGrant ? '<p class="text-muted">启用前请先授予全部声明权限。</p>' : ''}
      ${
        local
          ? `
        <label class="flex flex-col gap-1">${label}用的受信仓库制品（最大 1 MiB）
          <input type="file" name="artifact" class="input w-full">
        </label>`
          : ''
      }
      <div class="flex flex-wrap gap-2">
        ${!bound || local ? `<button class="btn btn-outline btn-sm" data-action="${action}">${label}</button>` : ''}
        ${
          bound
            ? `
          ${
            plugin.enabled
              ? '<button class="btn btn-outline btn-sm" data-action="disable">停用</button>'
              : `<button class="btn btn-primary btn-sm" data-action="enable" ${fullGrant ? '' : 'disabled'}>启用</button>`
          }
          ${reload}
          <button class="btn btn-outline btn-sm" data-action="uninstall">${local ? '卸载' : '解除绑定'}</button>`
            : `
          <button class="btn btn-destructive btn-sm" data-action="purge">删除业务数据</button>`
        }
      </div>`;
}

async function prepareChange(
  card: HTMLElement,
  plugin: Plugin,
  button: HTMLButtonElement,
  signal: AbortSignal,
): Promise<PluginChange | undefined> {
  const target = `实例 ${instanceState.selected!.id} 的 ${plugin.id === 'sticker' ? '表情包' : plugin.id}`;
  const action = button.dataset.action;
  if (action === 'reload') {
    if (
      isActiveJSPlugin(plugin) &&
      (await confirmDialog({
        title: '确认热重载',
        confirmLabel: '热重载',
        message: `热重载${target}（${plugin.version}）将重置插件内存状态，中断尚未提交的调用。保留当前版本、授权和持久数据。`,
        signal,
      }))
    )
      return { action, confirm: true };
    return;
  }
  if (plugin.id === 'sticker')
    return prepareStickerChange(plugin, button, target, signal);
  switch (action) {
    case 'grant': {
      const grants = Array.from(
        card.querySelectorAll<HTMLInputElement>('[name="permission"]:checked'),
        (item) => item.value,
      );
      const allSessions =
        grants.length > 0 &&
        card.querySelector<HTMLInputElement>('[name="allSessions"]')!.checked;
      const sessions =
        allSessions || !grants.length
          ? []
          : card
              .querySelector<HTMLTextAreaElement>('textarea')!
              .value.split('\n')
              .map((line) => line.trim())
              .filter(Boolean);
      if (grants.length && !allSessions && !sessions.length) {
        throw new Error('请填写至少一个会话 ID，或明确选择允许全部合法会话。');
      }
      const selection = { grants, sessions, allSessions };
      const message = grants.length
        ? `将 ${target} 的授权替换为 ${grants.join('、')}。范围：${scope(selection)}。插件将停用。`
        : `撤销 ${target} 的所有授权并停用插件。`;
      if (await confirmDialog({ title: '确认授权变更', message, signal })) {
        return { action, ...selection, confirm: true };
      }
      break;
    }
    case 'enable':
    case 'disable':
      return { action };
    case 'install':
    case 'upgrade': {
      if (action === 'install' && plugin.source === 'bundled')
        return { action };
      const file =
        card.querySelector<HTMLInputElement>('[name="artifact"]')!.files?.[0];
      if (!file?.size) throw new Error('请选择非空的仓库制品文件。');
      if (file.size > 1024 * 1024) throw new Error('制品不能超过 1 MiB。');
      if (
        action === 'upgrade' &&
        !(await confirmDialog({
          title: '确认升级',
          message: `升级 ${target} 后插件将停用，原授权将清除。`,
          signal,
        }))
      )
        return;
      // Preserve line endings and a possible BOM for the Host's digest check.
      const artifact = new TextDecoder('utf-8', {
        fatal: true,
        ignoreBOM: true,
      }).decode(await file.arrayBuffer());
      return { action, artifact };
    }
    case 'uninstall':
      if (
        await confirmDialog({
          title: plugin.source === 'bundled' ? '确认解除绑定' : '确认卸载',
          message: `卸载 ${target} 将撤销授权并停止任务。业务数据和审计记录将保留。`,
          destructive: true,
          signal,
        })
      )
        return { action };
      break;
    case 'purge':
      if (
        await confirmDialog({
          title: '永久删除业务数据',
          confirmLabel: '删除业务数据',
          message: `永久删除 ${target} 的业务数据（计数 ${plugin.count}）？此操作不可撤销，审计记录将保留。`,
          destructive: true,
          signal,
        })
      )
        return { action, confirm: true };
  }
}

export function mountPluginsPage(container: HTMLElement): () => void {
  const lifecycle = new AbortController();
  const api = createPluginsAPI(lifecycle.signal);
  const { signal } = api;
  let plugins: Plugin[] = [];
  container.innerHTML = `
    <div class="page-container fade-in">
      <header class="flex items-center justify-between gap-2 flex-wrap">
        <h1 class="page-title">插件管理</h1>
        <button class="btn btn-outline btn-sm" id="plugins-refresh">刷新</button>
      </header>
      <p class="text-sm text-muted">实验功能 · 仅接受宿主预置信任摘要的仓库制品。安装或升级后默认停用，需重新授权。卸载保留业务数据和审计记录。</p>
      <p role="status" class="text-sm break-words"></p>
      <p role="alert" class="text-sm text-destructive break-words" tabindex="-1" hidden></p>
      <fieldset class="flex flex-col gap-4 min-w-0" aria-live="polite">加载中…</fieldset>
    </div>`;
  const list = container.querySelector('fieldset')!;
  const notice = container.querySelector<HTMLElement>('[role="status"]')!;
  const error = container.querySelector<HTMLElement>('[role="alert"]')!;
  const refresh =
    container.querySelector<HTMLButtonElement>('#plugins-refresh')!;

  function render(items: Plugin[]) {
    if (signal.aborted) return;
    plugins = items;
    list.innerHTML = items.map(pluginCard).join('') || '<p>暂无受信插件。</p>';
  }

  async function perform(button?: HTMLButtonElement) {
    if (signal.aborted || list.disabled) return;
    refresh.disabled = list.disabled = true;
    error.hidden = true;
    notice.textContent = '';
    let reconcile = false;
    try {
      if (!button) {
        render(await api.list());
        return;
      }
      const card = button.closest<HTMLElement>('article')!;
      const plugin = plugins[Number(card.dataset.index)];
      const change = await prepareChange(card, plugin, button, signal);
      if (!change || signal.aborted) return;
      const reload = change.action === 'reload';
      reconcile = reload || plugin.id === 'sticker';
      const items = await api.change(plugin, change);
      if (signal.aborted) return;
      if (reload && !items.some((item) => item.id === plugin.id))
        throw new Error('热重载响应不完整，无法确认操作结果。');
      render(items);
      if (reload)
        notice.textContent = `${plugin.id}（${plugin.version}）已热重载。`;
    } catch (reason) {
      if (signal.aborted) return;
      if (
        !button &&
        reason instanceof PluginRequestError &&
        reason.status === 404
      ) {
        router.navigate('/overview');
        return;
      }
      error.hidden = false;
      error.textContent =
        reason instanceof Error ? reason.message : String(reason);
      if (button) error.focus();
      else list.replaceChildren();
      // The host may already have switched providers or generations.
      // Read current state without retrying the mutation or inferring success.
      if (
        reconcile ||
        (button &&
          reason instanceof PluginRequestError &&
          reason.status === 409)
      ) {
        list.replaceChildren();
        try {
          render(await api.list());
        } catch {
          if (!signal.aborted)
            error.textContent +=
              button?.dataset.action === 'reload'
                ? ' 无法重新获取状态，请手动刷新列表。'
                : ' 无法重新获取状态，请刷新后重试。';
        }
      }
    } finally {
      refresh.disabled = list.disabled = false;
    }
  }

  signal.addEventListener('abort', () => list.replaceChildren(), {
    once: true,
  });
  refresh.addEventListener('click', () => void perform(), { signal });
  list.addEventListener(
    'change',
    (event) => {
      const input = event.target as HTMLInputElement;
      if (input.name === 'allSessions')
        input.closest('article')!.querySelector('textarea')!.disabled =
          input.checked;
    },
    { signal },
  );
  list.addEventListener(
    'click',
    (event) => {
      const button = (event.target as HTMLElement).closest<HTMLButtonElement>(
        'button[data-action]',
      );
      if (button && !button.disabled) void perform(button);
    },
    { signal },
  );
  void perform();
  return () => lifecycle.abort();
}
