import type { Plugin, PluginChange } from '../api/plugins';
import { confirmCheckboxDialog, confirmDialog } from '../components/confirm';

const strategies = [
  { version: '1.0.0', label: '加权选图' },
  { version: '1.1.0', label: '倒序首匹配' },
];
const sharing =
  '启用后，本实例全部合法会话共享原有图片库。插件会自动收集群表情包，跨会话选图，并请求宿主调用视觉模型总结图片。临时会话也支持发送和管理员收集，不新增工具归档。';
const noFallback = '切换后停用、撤权、故障或卸载均不会自动恢复旧版 Go。';

function hasFullAccess(plugin: Plugin) {
  return (
    plugin.allSessions &&
    !plugin.sessions.length &&
    plugin.permissions.length > 0 &&
    plugin.permissions.length === plugin.grants.length &&
    plugin.permissions.every((name) => plugin.grants.includes(name))
  );
}

export function stickerControls(
  plugin: Plugin,
  bound: boolean,
  reload: string,
) {
  if (
    plugin.source !== 'bundled' ||
    (plugin.stickerMode !== 'go' && plugin.stickerMode !== 'plugin')
  ) {
    return '<p role="alert">无法确认表情包来源或提供方，请刷新后重试。</p>';
  }
  const go = plugin.stickerMode === 'go';
  const strategy = strategies.find((item) => item.version === plugin.version);
  const authorized = hasFullAccess(plugin);
  const canGrant = strategy && plugin.permissions.length > 0;
  const versions = strategies
    .filter((item) => !bound || item !== strategy)
    .map(
      ({ version, label }) => `
      <button class="btn btn-outline btn-sm" data-action="${bound ? 'upgrade' : 'install'}" data-version="${version}">
        ${bound ? '换为' : '安装'} ${version} · ${label}
      </button>`,
    )
    .join('');
  return `
    <div class="flex flex-col gap-1">
      <p class="font-medium">表情包提供方：${go ? '旧版 Go' : plugin.active ? 'TS 插件 · 运行中' : 'TS 插件 · 未运行，表情包功能不可用'}</p>
      ${!go && plugin.enabled && !plugin.active && plugin.error ? '<p>请检查依赖，停用后重新启用，或手动恢复旧版 Go。</p>' : ''}
      <p>${sharing}</p>
      <p>依赖实例图片库、宿主视觉模型和平台发图能力。messages.send 只能向当前已授权会话发送库内图片。STICKER_ACTIVITY=0 只关闭发送，不停止采集。</p>
      <p>${noFallback} 停用、换版和回滚保留图片与设置，图片仍在「表情包摘取」中管理。</p>
    </div>
    <div class="flex flex-col gap-2">
      <p class="font-medium">预置选图策略${bound && strategy ? `：${strategy.label}` : ''}</p>
      <div class="flex flex-wrap gap-2">${versions}</div>
    </div>
    ${bound && !authorized ? '<p>启用前，管理员须明确授权全部声明权限和本实例全部合法会话。</p>' : ''}
    <div class="flex flex-wrap gap-2">
      ${
        bound
          ? `
        ${!authorized && canGrant ? '<button class="btn btn-outline btn-sm" data-action="grant">授权全部会话</button>' : ''}
        ${plugin.grants.length ? '<button class="btn btn-outline btn-sm" data-action="revoke">撤销授权</button>' : ''}
        ${
          plugin.enabled
            ? '<button class="btn btn-outline btn-sm" data-action="disable">停用 TS 插件</button>'
            : `<button class="btn btn-primary btn-sm" data-action="enable" ${authorized && strategy ? '' : 'disabled'}>${go ? '切换到 TS 插件' : '启用 TS 插件'}</button>`
        }
        ${strategy ? reload : ''}
        <button class="btn btn-outline btn-sm" data-action="uninstall">解除绑定</button>`
          : ''
      }
      ${go ? '' : '<button class="btn btn-outline btn-sm" data-action="rollback">恢复旧版 Go</button>'}
    </div>`;
}

export async function prepareStickerChange(
  plugin: Plugin,
  button: HTMLButtonElement,
  target: string,
  signal: AbortSignal,
): Promise<PluginChange | undefined> {
  const { action, version } = button.dataset;
  const go = plugin.stickerMode === 'go';
  const stopped = go
    ? '旧版 Go 继续提供表情包功能。'
    : '停用期间表情包工具、提示与自动收集均不可用，不会自动恢复旧版 Go。';
  async function confirm(title: string, message: string, change: PluginChange) {
    if (await confirmDialog({ title, message, confirmLabel: title, signal }))
      return change;
  }
  switch (action) {
    case 'install':
    case 'upgrade': {
      const strategy = strategies.find((item) => item.version === version);
      if (!strategy || (action === 'upgrade' && version === plugin.version))
        throw new Error('请选择其他预置版本。');
      const install = action === 'install';
      const title = install ? '安装 TS 插件' : '更换选图策略';
      const effect = install
        ? '安装后仍需授权并启用。'
        : '插件将停用并清除原授权，需重新授权并启用。';
      return confirm(
        title,
        `${target} 将${install ? '安装' : `从 ${plugin.version} 换为`} ${strategy.version}（${strategy.label}）。${effect}${stopped}原有图片和设置将保留。`,
        { action, version: strategy.version },
      );
    }
    case 'grant':
      return confirm(
        '授权全部会话',
        `向 ${target} ${plugin.version} 授予 ${plugin.permissions.join('、')}。${sharing}只能向当前已授权会话发送库内图片。授权后仍需手动启用。`,
        {
          action,
          grants: plugin.permissions,
          sessions: [],
          allSessions: true,
          confirm: true,
        },
      );
    case 'revoke':
      return confirm(
        '撤销授权',
        `撤销 ${target} 的全部授权并停用插件。${stopped}原有图片将保留。`,
        {
          action: 'grant',
          grants: [],
          sessions: [],
          allSessions: false,
          confirm: true,
        },
      );
    case 'enable':
      return confirm(
        go ? '切换到 TS 插件' : '启用 TS 插件',
        `${target} 将${go ? '停止旧版 Go 并' : ''}启用 TS ${plugin.version}，接管 send_sticker、steal_sticker、提示和自动收集。${noFallback}`,
        { action, confirm: true },
      );
    case 'disable':
      return confirm(
        '停用 TS 插件',
        `${target} 将停用，保留授权。${stopped}原有图片、设置与审计记录将保留。`,
        { action },
      );
    case 'uninstall': {
      const outcome = await confirmCheckboxDialog({
        title: '解除绑定',
        confirmLabel: '解除绑定',
        message: `${target} 将解除绑定并撤销授权。${stopped}原有图片、设置与审计记录默认保留。`,
        checkboxLabel: '同时删除该插件的全部数据（不可恢复）',
        destructive: true,
        signal,
      });
      if (outcome.confirmed)
        return outcome.checked
          ? { action: 'uninstall' as const, deleteData: true }
          : { action: 'uninstall' as const };
      break;
    }
    case 'rollback':
      return confirm(
        '恢复旧版 Go',
        `${target} 将停止 TS 插件并清除其授权，由旧版 Go 接管表情包工具、提示和收集。保留安装状态、图片和设置。`,
        { action, confirm: true },
      );
  }
}
