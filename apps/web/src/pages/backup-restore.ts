import {
  instanceState,
  instanceRequest,
  restoreInstanceZIP,
} from '../instance-state';
import { globalSettingsAPI } from '../api/client';
import {
  downloadControlPlaneFile,
  saveDownloadedBlob,
} from '../api/control-auth';
import {
  createPluginsAPI,
  type PluginDataOverview,
  type PluginRestorePreview,
} from '../api/plugins';
import { icon } from '../components/icons';
import { openQuickConfig } from '../components/instances';
import { toast } from '../components/toast';
import { escapeHtml } from '../utils/formatters';

export function mountBackupRestorePage(container: HTMLElement): () => void {
  const selected = instanceState.selected;
  const id = selected?.id ?? '';
  const base = id ? `/api/instances/${id}/backup` : '';
  const lifecycle = new AbortController();
  container.innerHTML = `
    <div class="page-container backup-page fade-in">
      <header class="backup-page-header">
        <div class="min-w-0">
          <h2 class="settings-subpage-title">备份与还原</h2>
          <p class="text-sm text-muted mt-1">为实例保存一份存档，或从已有备份继续。</p>
        </div>
        ${
          selected
            ? `<span class="badge badge-outline backup-instance">${icon('bot', 'w-3.5 h-3.5')} ${escapeHtml(selected.name)}</span>`
            : '<span class="badge badge-outline backup-instance">未选择实例</span>'
        }
      </header>

      <article class="card backup-feature">
        <div class="backup-feature-copy">
          <div class="backup-icon">${icon('download', 'w-5 h-5')}</div>
          <div class="min-w-0">
            <h3 class="text-base font-semibold">一键全量备份</h3>
            <p class="text-sm text-muted mt-1">${selected ? '一次保存设置、记忆、档案、摘要和贴图，并包含插件数据库/KV、持久私有文件、资产引用与去重内容、可信插件制品及配置意图（不含授权、缓存或临时文件）。' : '请先创建或选择实例后再导出实例全量备份。'}</p>
          </div>
        </div>
        <button type="button" ${selected ? `data-control-download="${base}" data-download-filename="frostagent-${id}.zip"` : 'disabled title="请先创建或选择实例"'} class="btn btn-primary">${icon('download', 'w-4 h-4')} 下载全量 ZIP</button>
      </article>
      <article class="card backup-feature" id="plugin-selective-backup">
        <div class="backup-feature-copy">
          <div class="backup-icon">${icon('grid', 'w-5 h-5')}</div>
          <div class="min-w-0">
            <h3 class="text-base font-semibold">筛选插件后备份实例 ZIP</h3>
            <p class="text-sm text-muted mt-1">仍为完整实例 ZIP（含私有实例数据）；只筛选插件所有者部分（plugins.json 与对应插件文件/资产），不会移除其他实例数据。</p>
            <p id="plugin-selective-backup-warning" role="note" class="text-sm text-destructive mt-1">注意：下载的仍是实例 ZIP，包含私聊/群聊记录、记忆、设置、会话状态、贴图等私有数据；仅插件部分按勾选过滤，不会移除其他实例数据。</p>
          </div>
        </div>
        <div class="flex flex-col gap-2">
          <div id="plugin-backup-options" class="flex flex-wrap gap-3 text-sm">加载中…</div>
          <button id="plugin-selective-download" class="btn btn-outline" disabled>下载筛选插件后的实例 ZIP</button>
        </div>
      </article>
      <p class="backup-note">${icon('info', 'w-4 h-4')}<span>全量与筛选插件后的备份均为实例 ZIP；下载到浏览器，密钥与凭据来源置空；只包含当前实例引用的共享供应商与模型。插件部分不包含缓存/临时文件、原生二进制或有效社区授权。</span></p>

      <article class="card backup-feature backup-quick-config">
        <div class="backup-feature-copy">
          <div class="backup-icon">${icon('copy', 'w-5 h-5')}</div>
          <div class="min-w-0">
            <h3 class="text-base font-semibold">快速配置</h3>
            <p class="text-sm text-muted mt-1">${selected ? '从其他实例复用配置，密钥及凭据来源不会复制' : '请先创建或选择实例'}</p>
          </div>
        </div>
        <button type="button" id="settings-quick-config" class="btn btn-outline" ${selected ? '' : 'disabled title="请先创建或选择实例"'}>${icon('copy', 'w-4 h-4')} 快速配置</button>
      </article>

      <section class="backup-section" aria-labelledby="backup-parts-title">
        <div class="backup-section-heading"><h3 id="backup-parts-title">分项备份</h3><span>${selected ? '只带走需要的部分' : '请先创建或选择实例'}</span></div>
        <div class="backup-download-grid">
          ${[
            {
              path: 'settings',
              file: 'setting.json',
              title: '实例设置',
              detail: '模型路由、MCP 与示例对话',
              format: 'JSON',
              symbol: 'sliders',
            },
            {
              path: 'memories',
              file: 'memory.json',
              title: '记忆与档案',
              detail: '私聊及群聊记忆、归档',
              format: 'JSON',
              symbol: 'brain',
            },
            {
              path: 'stickers',
              file: 'stickers.zip',
              title: '贴图',
              detail: '贴图信息与原始图片',
              format: 'ZIP',
              symbol: 'image',
            },
            {
              path: 'summaries',
              file: 'group_summaries.json',
              title: '群摘要',
              detail: '群聊的运行摘要',
              format: 'JSON',
              symbol: 'file_text',
            },
          ]
            .map(
              (part) => `
            <button type="button" ${selected ? `data-control-download="${base}/${part.path}" data-download-filename="${part.file}"` : 'disabled title="请先创建或选择实例"'} class="card backup-download text-left">
              <div class="backup-download-top">${icon(part.symbol, 'w-5 h-5')}<span class="badge badge-outline">${part.format}</span></div>
              <div><h4 class="text-sm font-semibold">${part.title}</h4><p class="text-xs text-muted mt-1">${part.detail}</p></div>
              <span class="backup-download-action">下载 ${part.format} ${icon('arrow_down', 'w-3.5 h-3.5')}</span>
            </button>`,
            )
            .join('')}
        </div>
      </section>

      <section class="backup-section" aria-labelledby="backup-import-title">
        <div class="backup-section-heading"><h3 id="backup-import-title">导入与还原</h3><span>${selected ? '选择备份文件后执行' : '请先创建或选择实例'}</span></div>
        <div class="backup-import-grid">
          <article class="card backup-panel">
            <div class="backup-panel-heading">${icon('upload', 'w-4 h-4')}<h4>全量还原为新实例</h4></div>
            <p class="backup-description">从全量 ZIP 创建一个新实例。新实例默认停用，检查供应商凭据与适配器后再启用。</p>
            <div class="backup-form">
              <label for="restore-instance-file">全量备份 ZIP</label>
              <input id="restore-instance-file" class="input" type="file" accept=".zip,application/zip" ${selected ? '' : 'disabled title="请先创建或选择实例"'} />
              <button id="restore-instance-button" class="btn btn-outline" disabled${selected ? '' : ' title="请先创建或选择实例"'}>还原为新实例</button>
            </div>
          </article>
          <article class="card backup-panel">
            <div class="backup-panel-heading">${icon('sliders', 'w-4 h-4')}<h4>导入实例设置</h4></div>
            <p class="backup-description">替换当前实例的非密钥设置、模型路由、MCP 和示例对话。文件中的密钥会被忽略。</p>
            <details class="backup-details"><summary>${icon('chevron_right', 'w-3.5 h-3.5')}共享供应商如何处理</summary><p>匹配的供应商复用已有凭据；定义冲突时新增供应商并置空密钥，其他实例使用的配置保持不变。</p></details>
            <div class="backup-form">
              <label for="settings-import-file">设置文件 setting.json</label>
              <input id="settings-import-file" class="input" type="file" accept=".json,application/json" ${selected ? '' : 'disabled title="请先创建或选择实例"'} />
              <button id="settings-import-button" class="btn btn-outline" disabled${selected ? '' : ' title="请先创建或选择实例"'}>导入设置</button>
            </div>
          </article>
          <article class="card backup-panel" id="plugin-restore-panel">
            <div class="backup-panel-heading">${icon('grid', 'w-4 h-4')}<h4>按插件还原到当前实例</h4></div>
            <p class="backup-description">选择实例备份 ZIP 后读取其中的插件，逐插件选择「覆盖为快照」「跳过保留当前」或插件已实现的自定义合并。未选中的所有者与资产引用保持不变；恢复社区插件会撤销其全部授权并保持停用，需重新授权后才能运行。</p>
            <div class="backup-form">
              <label for="plugin-restore-file">实例备份 ZIP</label>
              <input id="plugin-restore-file" class="input" type="file" accept=".zip,application/zip" ${selected ? '' : 'disabled title="请先创建或选择实例"'} />
              <button id="plugin-restore-preview" class="btn btn-outline" disabled>读取插件列表</button>
              <div id="plugin-restore-choices" class="flex flex-col gap-2"></div>
              <p id="plugin-restore-error" role="alert" class="text-sm text-destructive" hidden></p>
              <button id="plugin-restore-apply" class="btn btn-primary" disabled>还原所选插件</button>
            </div>
          </article>
          <article class="card backup-panel">
            <div class="backup-panel-heading">${icon('brain', 'w-4 h-4')}<h4>合并导入记忆</h4></div>
            <p class="backup-description">按 ID 合并记忆和归档，同 ID 跳过，现有群档案优先。不同 ID 可能包含重复内容，请在记忆管理中人工查重。</p>
            <div class="backup-form">
              <label for="memory-import-file">记忆文件 memory.json</label>
              <input id="memory-import-file" class="input" type="file" accept=".json,application/json" ${selected ? '' : 'disabled title="请先创建或选择实例"'} />
              <button id="memory-import-button" class="btn btn-outline" disabled${selected ? '' : ' title="请先创建或选择实例"'}>合并导入记忆</button>
            </div>
          </article>
        </div>
      </section>

      <section class="backup-section" aria-labelledby="backup-global-title">
        <div class="backup-section-heading"><h3 id="backup-global-title">全局数据</h3><span>${selected ? '作用于所有实例，单独备份与导入' : '请先创建或选择实例'}</span></div>
        <div class="backup-global-grid">
          <article class="card backup-panel">
            <div class="backup-panel-heading">${icon('settings', 'w-4 h-4')}<h4>全局设置</h4></div>
            <p class="backup-description">常规设置的密钥与凭据来源会置空；额外 env 注入项会以明文包含在文件中。请妥善保管，导入后重启 FrostAgent 才会应用注入项。</p>
            <button id="global-download-button" type="button" class="btn btn-outline" ${selected ? '' : 'disabled title="请先创建或选择实例"'}>${icon('download', 'w-4 h-4')} 下载全局设置 JSON</button>
            <div class="backup-form backup-form-separated">
              <label for="global-import-file">全局设置文件</label>
              <input id="global-import-file" class="input" type="file" accept=".json,application/json" ${selected ? '' : 'disabled title="请先创建或选择实例"'} />
              <button id="global-import-button" class="btn btn-outline" disabled${selected ? '' : ' title="请先创建或选择实例"'}>导入全局设置</button>
            </div>
          </article>
          <article class="card backup-panel">
            <div class="backup-panel-heading">${icon('lock', 'w-4 h-4')}<h4>全局访问锁与审计</h4></div>
            <p class="backup-description">包含全局访问状态和安全审计记录。导入会替换当前记录。</p>
            <button id="global-security-download-button" type="button" ${selected ? 'data-control-download="/api/instances/global/backup/security" data-download-filename="global-security.json"' : 'disabled title="请先创建或选择实例"'} class="btn btn-outline">${icon('download', 'w-4 h-4')} 下载访问与审计 JSON</button>
            <div class="backup-form backup-form-separated">
              <label for="security-import-file">访问与审计文件</label>
              <input id="security-import-file" class="input" type="file" accept=".json,application/json" ${selected ? '' : 'disabled title="请先创建或选择实例"'} />
              <button id="security-import-button" class="btn btn-outline" disabled${selected ? '' : ' title="请先创建或选择实例"'}>导入访问与审计</button>
            </div>
          </article>
        </div>
      </section>
    </div>`;
  container
    .querySelector('#settings-quick-config')
    ?.addEventListener('click', () => {
      if (!instanceState.selected) return;
      void openQuickConfig();
    });
  const fileInput = container.querySelector<HTMLInputElement>(
    '#settings-import-file',
  )!;
  const globalDownloadButton = container.querySelector<HTMLButtonElement>(
    '#global-download-button',
  )!;
  globalDownloadButton.onclick = () => {
    if (!selected) return;
    void (async () => {
      globalDownloadButton.disabled = true;
      try {
        const blob = await globalSettingsAPI.download();
        saveDownloadedBlob(blob, 'global-setting.json');
      } catch (error) {
        toast.error('下载全局设置失败: ' + String(error));
      } finally {
        globalDownloadButton.disabled = false;
      }
    })();
  };
  const globalFile = container.querySelector<HTMLInputElement>(
    '#global-import-file',
  )!;
  const globalButton = container.querySelector<HTMLButtonElement>(
    '#global-import-button',
  )!;
  globalFile.onchange = () => {
    globalButton.disabled = !selected || !globalFile.files?.length;
  };
  globalButton.onclick = () => {
    if (!selected) return;
    void (async () => {
      const file = globalFile.files?.[0];
      if (!file) return;
      globalButton.disabled = true;
      try {
        await globalSettingsAPI.import(JSON.parse(await file.text()));
        toast.success('全局设置已导入；额外 env 注入项重启 FrostAgent 后生效');
      } catch (error) {
        toast.error('导入全局设置失败: ' + String(error));
      } finally {
        globalButton.disabled = false;
      }
    })();
  };
  const securityFile = container.querySelector<HTMLInputElement>(
    '#security-import-file',
  )!;
  const securityButton = container.querySelector<HTMLButtonElement>(
    '#security-import-button',
  )!;
  securityFile.onchange = () => {
    securityButton.disabled = !selected || !securityFile.files?.length;
  };
  securityButton.onclick = () => {
    if (!selected) return;
    void (async () => {
      const file = securityFile.files?.[0];
      if (!file) return;
      securityButton.disabled = true;
      try {
        await instanceRequest(
          '/global/import/security',
          JSON.parse(await file.text()),
        );
        toast.success('全局访问与审计记录已导入');
      } catch (error) {
        toast.error('导入全局访问与审计失败: ' + String(error));
      } finally {
        securityButton.disabled = false;
      }
    })();
  };
  const importButton = container.querySelector<HTMLButtonElement>(
    '#settings-import-button',
  )!;
  fileInput.onchange = () => {
    importButton.disabled = !selected || !fileInput.files?.length;
  };
  importButton.onclick = () => {
    if (!selected) return;
    void (async () => {
      const file = fileInput.files?.[0];
      if (!file) return;
      importButton.disabled = true;
      try {
        const contents = JSON.parse(await file.text());
        await instanceRequest(`/${id}/import/settings`, contents);
        toast.success('设置已导入；请检查新增供应商的密钥');
      } catch (error) {
        toast.error('导入设置失败: ' + String(error));
      } finally {
        importButton.disabled = false;
      }
    })();
  };
  const memoryFile = container.querySelector<HTMLInputElement>(
    '#memory-import-file',
  )!;
  const memoryButton = container.querySelector<HTMLButtonElement>(
    '#memory-import-button',
  )!;
  memoryFile.onchange = () => {
    memoryButton.disabled = !selected || !memoryFile.files?.length;
  };
  memoryButton.onclick = () => {
    if (!selected) return;
    void (async () => {
      const file = memoryFile.files?.[0];
      if (!file) return;
      memoryButton.disabled = true;
      try {
        const contents = JSON.parse(await file.text());
        const result = await instanceRequest<{
          imported: number;
          skipped: number;
        }>(`/${id}/import/memories`, contents);
        toast.success(
          `导入 ${result.imported} 条，跳过 ${result.skipped} 条；请检查不同 ID 的重复内容`,
        );
      } catch (error) {
        toast.error('导入记忆失败: ' + String(error));
      } finally {
        memoryButton.disabled = false;
      }
    })();
  };
  const restoreFile = container.querySelector<HTMLInputElement>(
    '#restore-instance-file',
  )!;
  const restoreButton = container.querySelector<HTMLButtonElement>(
    '#restore-instance-button',
  )!;
  restoreFile.onchange = () => {
    restoreButton.disabled = !selected || !restoreFile.files?.length;
  };
  restoreButton.onclick = () => {
    if (!selected) return;
    void (async () => {
      const file = restoreFile.files?.[0];
      if (!file) return;
      restoreButton.disabled = true;
      try {
        const result = await restoreInstanceZIP(file);
        await instanceState.refresh();
        instanceState.select(result);
        toast.success('已创建停用的新实例；请检查供应商凭据和适配器');
      } catch (error) {
        toast.error('全量还原失败: ' + String(error));
      } finally {
        restoreButton.disabled = false;
      }
    })();
  };
  const pluginAPI = createPluginsAPI(lifecycle.signal);
  const backupOptions = container.querySelector<HTMLElement>(
    '#plugin-backup-options',
  )!;
  const selectiveDownload = container.querySelector<HTMLButtonElement>(
    '#plugin-selective-download',
  )!;
  const renderPluginBackupOptions = (data: PluginDataOverview) => {
    if (lifecycle.signal.aborted) return;
    const owners = data.owners.filter(
      (owner) => !owner.native || owner.usage.totalBytes > 0,
    );
    backupOptions.innerHTML = owners.length
      ? owners
          .map(
            (owner) => `
            <label class="flex items-center gap-2">
              <input type="checkbox" name="plugin-backup-owner" value="${escapeHtml(owner.pluginId)}">
              <span>${escapeHtml(owner.pluginId)} <span class="text-muted">(${owner.usage.totalBytes} B)</span></span>
            </label>`,
          )
          .join('')
      : '<span class="text-muted">当前实例暂无插件数据；可使用上方全量备份。</span>';
    selectiveDownload.disabled =
      !owners.length ||
      !container.querySelectorAll('[name="plugin-backup-owner"]:checked')
        .length;
  };
  backupOptions.addEventListener('change', () => {
    selectiveDownload.disabled = !container.querySelectorAll<HTMLInputElement>(
      '[name="plugin-backup-owner"]:checked',
    ).length;
  });
  selectiveDownload.addEventListener('click', () => {
    const ids = Array.from(
      container.querySelectorAll<HTMLInputElement>(
        '[name="plugin-backup-owner"]:checked',
      ),
      (input) => input.value,
    );
    if (!ids.length) {
      toast.error('请先勾选至少一个插件。');
      return;
    }
    selectiveDownload.disabled = true;
    const query = new URLSearchParams({ plugins: ids.join(',') });
    void downloadControlPlaneFile(
      `/api/instances/${id}/backup?${query.toString()}`,
      `frostagent-${id}-instance-plugins-filtered.zip`,
    )
      .then(() => toast.success('已下载筛选插件后的实例 ZIP（仍含私有数据）'))
      .catch((reason) =>
        toast.error('下载筛选插件后的实例 ZIP 失败: ' + String(reason)),
      )
      .finally(() => {
        if (!lifecycle.signal.aborted)
          selectiveDownload.disabled =
            !container.querySelectorAll<HTMLInputElement>(
              '[name="plugin-backup-owner"]:checked',
            ).length;
      });
  });
  void pluginAPI
    .overview()
    .then(renderPluginBackupOptions)
    .catch(() => {
      if (lifecycle.signal.aborted) return;
      backupOptions.innerHTML =
        '<span class="text-muted">当前宿主未启用插件管理或插件数据接口。</span>';
      selectiveDownload.disabled = true;
      const panel = container.querySelector<HTMLElement>(
        '#plugin-restore-panel',
      );
      if (panel) panel.hidden = true;
    });

  const pluginRestoreFile = container.querySelector<HTMLInputElement>(
    '#plugin-restore-file',
  )!;
  const pluginRestorePreviewButton = container.querySelector<HTMLButtonElement>(
    '#plugin-restore-preview',
  )!;
  const pluginRestoreChoices = container.querySelector<HTMLElement>(
    '#plugin-restore-choices',
  )!;
  const pluginRestoreApply = container.querySelector<HTMLButtonElement>(
    '#plugin-restore-apply',
  )!;
  const pluginRestoreError = container.querySelector<HTMLElement>(
    '#plugin-restore-error',
  )!;
  let pluginRestoreBlob: File | null = null;
  let previewed: PluginRestorePreview[] = [];
  let previewedFile: File | null = null;
  let pluginRestoreGeneration = 0;
  let pluginRestoreInFlight = false;
  const pluginRestoreAborted = () => pluginAPI.signal.aborted;
  const showPluginRestoreError = (message: string) => {
    pluginRestoreError.hidden = !message;
    pluginRestoreError.textContent = message;
  };
  const pluginRestoreChoicesForPreview = (
    plugins: PluginRestorePreview[],
  ): Record<string, 'overwrite' | 'skip' | 'merge'> | null => {
    if (!plugins.length) return null;
    const expected = new Set(plugins.map((plugin) => plugin.id));
    const selects = Array.from(
      pluginRestoreChoices.querySelectorAll<HTMLSelectElement>(
        '[data-plugin-choice]',
      ),
    );
    if (selects.length !== expected.size) return null;
    const choices = Object.create(null) as Record<
      string,
      'overwrite' | 'skip' | 'merge'
    >;
    const seen = new Set<string>();
    for (const select of selects) {
      const pluginId = select.dataset.pluginChoice;
      if (!pluginId || !expected.has(pluginId) || seen.has(pluginId))
        return null;
      const plugin = plugins.find((item) => item.id === pluginId);
      const value = select.value;
      if (
        !plugin ||
        (value !== 'overwrite' && value !== 'skip' && value !== 'merge') ||
        (value === 'merge' && !plugin.mergeSupported)
      )
        return null;
      seen.add(pluginId);
      choices[pluginId] = value;
    }
    return seen.size === expected.size ? choices : null;
  };
  const renderPluginRestoreChoices = (plugins: PluginRestorePreview[]) => {
    pluginRestoreChoices.innerHTML = plugins
      .map(
        (plugin) => `
        <div class="flex flex-col gap-1 border rounded p-2">
          <div class="flex items-center gap-2 flex-wrap">
            <strong class="break-all">${escapeHtml(plugin.id)}</strong>
            <span class="badge badge-outline">${escapeHtml(plugin.version || '未知版本')}</span>
            <span class="text-muted">来源：${escapeHtml(plugin.source || '未知')} · 数据版本：${plugin.storageVersion}（当前 ${plugin.targetStorageVersion}）</span>
            ${plugin.installed ? '<span class="badge badge-outline">含可信制品</span>' : ''}
            ${plugin.enabledIntent ? '<span class="badge badge-outline">曾计划启用</span>' : ''}
          </div>
          ${plugin.downgrade ? '<p class="text-destructive">目标数据版本更高，覆盖为快照会被拒绝（不支持降级）。</p>' : ''}
          <label>还原方式
            <select class="select" data-plugin-choice="${escapeHtml(plugin.id)}">
              <option value="overwrite" ${plugin.defaultAction === 'overwrite' ? 'selected' : ''}>覆盖为快照</option>
              <option value="skip" ${plugin.defaultAction === 'skip' ? 'selected' : ''}>跳过，保留当前</option>
              ${
                plugin.mergeSupported
                  ? `<option value="merge" ${plugin.defaultAction === 'merge' ? 'selected' : ''}>插件自定义合并${
                      plugin.mergeSupportedVersion
                        ? `（数据版本 ≤ ${plugin.mergeSupportedVersion}）`
                        : ''
                    }</option>`
                  : ''
              }
            </select>
          </label>
        </div>`,
      )
      .join('');
    if (plugins.some((plugin) => plugin.installed)) {
      pluginRestoreChoices.innerHTML +=
        '<p class="text-destructive">注意：恢复的可信社区插件会撤销全部授权并保持停用，必须重新授权并手动启用；原生内置插件保持默认授权。</p>';
    }
    if (!plugins.length)
      pluginRestoreChoices.innerHTML =
        '<p class="text-muted">备份中不包含插件数据。</p>';
  };
  pluginRestoreFile.addEventListener('change', () => {
    pluginRestoreGeneration += 1;
    pluginRestoreBlob = pluginRestoreFile.files?.[0] ?? null;
    previewed = [];
    previewedFile = null;
    pluginRestoreChoices.innerHTML = '';
    pluginRestoreApply.disabled = true;
    pluginRestorePreviewButton.disabled =
      !selected || !pluginRestoreBlob || pluginRestoreInFlight;
    showPluginRestoreError('');
  });
  pluginRestorePreviewButton.addEventListener('click', () => {
    const file = pluginRestoreBlob;
    if (!file || pluginRestoreInFlight || pluginRestoreAborted()) return;
    const generation = ++pluginRestoreGeneration;
    previewed = [];
    previewedFile = null;
    pluginRestoreChoices.innerHTML = '';
    pluginRestoreApply.disabled = true;
    pluginRestorePreviewButton.disabled = true;
    showPluginRestoreError('');
    void pluginAPI
      .previewRestore(file)
      .then((result) => {
        if (
          generation !== pluginRestoreGeneration ||
          pluginRestoreBlob !== file ||
          pluginRestoreAborted()
        )
          return;
        previewed = result.plugins;
        previewedFile = file;
        renderPluginRestoreChoices(result.plugins);
        pluginRestoreApply.disabled = !result.plugins.length;
      })
      .catch((reason) => {
        if (
          generation !== pluginRestoreGeneration ||
          pluginRestoreBlob !== file ||
          pluginRestoreAborted()
        )
          return;
        showPluginRestoreError(
          String(reason instanceof Error ? reason.message : reason),
        );
      })
      .finally(() => {
        if (generation !== pluginRestoreGeneration || pluginRestoreAborted())
          return;
        pluginRestorePreviewButton.disabled =
          !selected || !pluginRestoreBlob || pluginRestoreInFlight;
      });
  });
  pluginRestoreApply.addEventListener('click', () => {
    const file = pluginRestoreBlob;
    if (
      !file ||
      !previewed.length ||
      previewedFile !== file ||
      pluginRestoreInFlight ||
      pluginRestoreAborted()
    )
      return;
    const choices = pluginRestoreChoicesForPreview(previewed);
    if (!choices) {
      showPluginRestoreError(
        '还原选项与预览不一致，请重新读取插件列表后再还原。',
      );
      pluginRestoreApply.disabled = true;
      return;
    }
    const generation = ++pluginRestoreGeneration;
    pluginRestoreInFlight = true;
    pluginRestoreApply.disabled = true;
    pluginRestorePreviewButton.disabled = true;
    showPluginRestoreError('');
    void pluginAPI
      .restore(file, choices)
      .then((result) => {
        if (
          generation !== pluginRestoreGeneration ||
          pluginRestoreBlob !== file ||
          pluginRestoreAborted()
        )
          return;
        previewed = [];
        previewedFile = null;
        toast.success(
          `已还原 ${result.applied.length} 个插件，跳过 ${result.skipped.length} 个；社区插件需重新授权并启用`,
        );
        pluginRestoreChoices.innerHTML =
          '<p class="text-muted">还原完成。社区插件授权已撤销，请到「插件管理」重新授权并启用。</p>';
        pluginRestoreApply.disabled = true;
      })
      .catch((reason) => {
        if (
          generation !== pluginRestoreGeneration ||
          pluginRestoreBlob !== file ||
          pluginRestoreAborted()
        )
          return;
        const message = String(
          reason instanceof Error ? reason.message : reason,
        );
        showPluginRestoreError(message);
        toast.error('按插件还原失败: ' + message);
      })
      .finally(() => {
        pluginRestoreInFlight = false;
        if (pluginRestoreAborted()) return;
        pluginRestorePreviewButton.disabled = !selected || !pluginRestoreBlob;
        if (
          generation === pluginRestoreGeneration &&
          pluginRestoreBlob === file
        )
          pluginRestoreApply.disabled =
            !previewed.length || previewedFile !== pluginRestoreBlob;
      });
  });
  return () => lifecycle.abort();
}
