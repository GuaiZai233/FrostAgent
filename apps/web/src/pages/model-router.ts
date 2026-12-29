import { create, toJsonString } from '@bufbuild/protobuf';
import {
  GroupModelOverrideSchema,
  ModelAPIKeyStorage,
  ModelBindingMode,
  ModelEndpointSchema,
  ModelRouterConfigurationSchema,
  ModelTargetSchema,
  ModelWorkload,
  type ModelEndpoint,
  type ModelRouterConfiguration,
  type ModelTarget,
} from '@frostagent/proto';
import { createModelRouterEditorAPI, ModelRouterEditorError } from '../api/model-router-editor';
import { confirmDialog } from '../components/confirm';
import { openDialog } from '../components/dialog';
import { icon } from '../components/icons';
import { toast } from '../components/toast';
import { randomUUID } from '../utils/random-id';
import { escapeHtml } from '../utils/formatters';
import { shouldApplyInferredCapabilities } from './model-capability-policy';
import { bindingFor, bindingOptions, groupWorkloads, setBinding, workloads } from '../utils/model-bindings';

const apiKeyStorageUnspecified = ModelAPIKeyStorage.MODEL_API_KEY_STORAGE_UNSPECIFIED;
const apiKeyStorageManual = ModelAPIKeyStorage.MODEL_API_KEY_STORAGE_MANUAL;
const apiKeyStorageSecretFile = ModelAPIKeyStorage.MODEL_API_KEY_STORAGE_SECRET_FILE;
const apiKeyStorageWindowsCredentialManager = ModelAPIKeyStorage.MODEL_API_KEY_STORAGE_WINDOWS_CREDENTIAL_MANAGER;

// Capability boxes stay locked this long while models.dev metadata is requested.
const capabilityLockMs = 2000;

const dialogueWorkloads = new Set<ModelWorkload>([
  ModelWorkload.DIALOGUE, ModelWorkload.SUBAGENT, ModelWorkload.VISION, ModelWorkload.MEDIA,
]);
const abilitySections = [
  { title: '对话与多模态', items: workloads.filter(({ value }) => dialogueWorkloads.has(value)) },
  { title: '后台处理与检索', items: workloads.filter(({ value }) => !dialogueWorkloads.has(value)) },
];

function newId(prefix: string): string {
  return `${prefix}_${randomUUID().replaceAll('-', '').slice(0, 16)}`;
}

function cloneConfiguration(config: ModelRouterConfiguration): ModelRouterConfiguration {
  return structuredClone(config);
}

function configurationFingerprint(config: ModelRouterConfiguration): string {
  return toJsonString(ModelRouterConfigurationSchema, config);
}

const endpointFormats = [
  ['anthropic_messages', 'Anthropic Messages（原生）', '/v1/messages'],
  ['openai_chat_completions', 'OpenAI Chat Completions', '/v1/chat/completions'],
  ['openai_responses', 'OpenAI Responses API', '/v1/responses'],
  ['gemini_generate_content', 'Gemini Native generateContent', '/v1beta/models/{model}:generateContent'],
  ['custom', '自定义（完整 URL）', ''],
];

function endpointFormatHint(format: string): string {
  if (format === 'custom') return '按完整 URL 原样请求，不追加路径；请求和响应使用 OpenAI Chat Completions 格式。不支持自动获取模型名称。';
  if (!format) return '兼容已有配置：追加 /chat/completions；如需 /v1，请在 Base URL 中填写。';
  const suffix = endpointFormats.find(([value]) => value === format)?.[2] ?? '';
  return `只需填写 Base URL，例如 https://relay.example.com，自动追加 ${suffix}；已包含版本路径时不会重复追加。`;
}

function endpointAPIKeyStorage(endpoint: ModelEndpoint): ModelAPIKeyStorage {
  return endpoint.apiKeySource === apiKeyStorageUnspecified
    ? apiKeyStorageManual
    : endpoint.apiKeySource;
}

function endpointCredentialText(endpoint: ModelEndpoint): string {
  const status = endpoint.apiKeyConfigured ? '已配置' : '未配置';
  switch (endpointAPIKeyStorage(endpoint)) {
    case apiKeyStorageSecretFile:
      return `secret_file：${endpoint.apiKeyRef} · ${status}`;
    case apiKeyStorageWindowsCredentialManager:
      return `Windows Credential Manager · ${status}`;
    case apiKeyStorageManual:
    default:
      return `手动存储 · ${status}`;
  }
}

function endpointUsesAPIKeyInput(storage: ModelAPIKeyStorage): boolean {
  return storage === apiKeyStorageManual || storage === apiKeyStorageWindowsCredentialManager;
}

function disableDialogControls(dialog: HTMLElement): () => void {
  const controls = Array.from(dialog.querySelectorAll<HTMLInputElement | HTMLSelectElement | HTMLButtonElement>('input, select, button'))
    .map((control) => ({ control, disabled: control.disabled }));
  controls.forEach(({ control }) => { control.disabled = true; });
  return () => controls.forEach(({ control, disabled }) => { control.disabled = disabled; });
}

function globalBindingStatus(config: ModelRouterConfiguration, workload: ModelWorkload): 'disabled' | 'unavailable' | 'configured' {
  let binding = bindingFor(config.globalBindings, workload);
  if (
    workload !== ModelWorkload.DIALOGUE
    && (
      binding?.mode === ModelBindingMode.FOLLOW_DIALOGUE
      || (workload === ModelWorkload.REFLECTION && (!binding || binding.mode === ModelBindingMode.INHERIT))
    )
  ) {
    binding = bindingFor(config.globalBindings, ModelWorkload.DIALOGUE);
  }
  if (binding?.mode !== ModelBindingMode.MODEL) return 'disabled';
  const model = config.models.find(({ id }) => id === binding.modelId);
  return model?.enabled && config.endpoints.some(({ id, enabled }) => id === model.endpointId && enabled)
    ? 'configured' : 'unavailable';
}

export function mountModelRouterPage(container: HTMLElement, api = createModelRouterEditorAPI()): () => void {
  let unmounted = false;
  let loading = true;
  let busy = false;
  let tab: 'catalog' | 'global' | 'groups' = 'catalog';
  let activeConfiguration = create(ModelRouterConfigurationSchema, { version: 1 });
  let draft = cloneConfiguration(activeConfiguration);
  let loadError = '';
  let testingModelId = '';
  let hasDraftSecretChanges = false;
  const lifecycle = new AbortController();

  async function load() {
    loading = true;
    render();
    try {
      const state = await api.getModelRouterState();
      if (unmounted) return;
      const published = state.active ?? state.draft ?? create(ModelRouterConfigurationSchema, { version: 1 });
      activeConfiguration = cloneConfiguration(published);
      draft = cloneConfiguration(state.draft ?? published);
      loadError = state.loadError;
      hasDraftSecretChanges = state.hasDraftSecretChanges;
      loading = false;
      render();
      if (api.hasInstance) openRequestedGroup();
    } catch (err) {
      if (unmounted) return;
      loading = false;
      toast.error('加载模型路由配置失败: ' + errorText(err));
      render();
    }
  }

  async function saveDraft(updatePage = true, configuration = draft): Promise<boolean> {
    if (updatePage) {
      busy = true;
      render();
    }
    try {
      const response = await api.saveModelRouterDraft(configuration, !updatePage);
      if (!response.success || !response.draft) {
        toast.error(response.error || '同步配置失败');
        return false;
      }
      draft = cloneConfiguration(response.draft);
      return true;
    } catch (err) {
      toast.error('同步配置失败: ' + errorText(err));
      if (!updatePage && api.hasCatalogDraftToReconcile) render();
      return false;
    } finally {
      if (updatePage) {
        busy = false;
        render();
      }
    }
  }

  async function publish() {
    if (busy || !(await saveDraft())) return;
    busy = true;
    render();
    try {
      const response = await api.publishModelRouter();
      if (!response.success || !response.active) {
        toast.error(response.error || '发布配置失败');
        return;
      }
      activeConfiguration = cloneConfiguration(response.active);
      draft = cloneConfiguration(response.active);
      hasDraftSecretChanges = false;
      toast.success('模型路由配置已发布');
    } catch (err) {
      applyPartialResult(err);
      toast.error('发布配置失败: ' + errorText(err));
    } finally {
      busy = false;
      render();
    }
  }

  async function discardChanges() {
    if (busy || unmounted) return;
    busy = true;
    render();
    try {
      if (!await confirmDialog({
        title: '放弃改动',
        message: '这会丢弃所有页面尚未发布的共享供应商、模型与密钥修改，以及当前实例尚未发布的路由修改，恢复为已发布配置。确定继续吗？',
        confirmLabel: '放弃改动',
        destructive: true,
        signal: lifecycle.signal,
      }) || unmounted) return;
      const discarded = await api.discardChanges(draft);
      if (unmounted) return;
      activeConfiguration = cloneConfiguration(discarded);
      draft = cloneConfiguration(discarded);
      hasDraftSecretChanges = false;
      loadError = '';
      toast.info('未发布的改动已放弃');
    } catch (err) {
      if (unmounted) return;
      applyPartialResult(err);
      toast.error('放弃改动失败: ' + errorText(err));
    } finally {
      busy = false;
      render();
    }
  }

  function applyPartialResult(error: unknown) {
    if (!(error instanceof ModelRouterEditorError)) return;
    activeConfiguration = cloneConfiguration(error.active);
    draft = cloneConfiguration(error.draft);
    hasDraftSecretChanges = error.hasDraftSecretChanges;
  }

  function render() {
    if (unmounted) return;
    if (loading) {
      container.innerHTML = `<div class="page-container"><div class="card p-6 text-center text-muted"><span class="spinner"></span> 正在加载模型路由器...</div></div>`;
      return;
    }

    const dirty = hasDraftSecretChanges || api.hasCatalogDraftToReconcile
      || configurationFingerprint(draft) !== configurationFingerprint(activeConfiguration);

    container.innerHTML = `
      <div class="page-container fade-in">
        <header class="page-header">
          <div>
            <h1 class="page-title">模型路由器</h1>
            ${api.hasInstance ? '' : '<p class="text-xs text-muted">可编辑并发布共享目录。配置路由需先选择实例；获取上游模型和测试模型还需启用该实例的官方模型路由器。</p>'}
          </div>
          <div class="flex items-center gap-2 flex-wrap">
            <button class="btn btn-outline btn-sm" id="router-discard" ${busy ? 'disabled' : ''}>放弃改动</button>
            <button class="btn btn-primary btn-sm" id="router-publish" ${busy ? 'disabled' : ''}>${icon('play', 'w-3.5 h-3.5')} 发布配置</button>
          </div>
        </header>

        ${
          loadError
            ? `<div class="card p-3 badge-destructive"><strong>模型配置暂不可编辑：</strong>${escapeHtml(loadError)}</div>`
            : ''
        }

        ${
          dirty
            ? `<div class="card router-unsaved-warning p-3 text-xs flex items-center gap-2">${icon('circle_alert', 'w-4 h-4')}<span>当前配置尚未发布，请点击“发布配置”以应用。</span></div>`
            : ''
        }

        <div class="tabs" role="tablist">
          ${tabButton('catalog', 'Endpoints/Models')}
          ${tabButton('global', '模型能力')}
          ${tabButton('groups', '群级配置')}
        </div>

        <section id="router-tab-content">${renderTab()}</section>
      </div>
    `;

    attachPageEvents();
  }

  function tabButton(value: typeof tab, label: string): string {
    const disabled = !api.hasInstance && (value === 'global' || value === 'groups');
    return `<button class="tab-item ${tab === value ? 'active' : ''}" data-router-tab="${value}" ${disabled ? 'disabled title="请先选择实例"' : ''}>${label}</button>`;
  }

  function renderTab(): string {
    switch (tab) {
      case 'global':
        return renderGlobalBindings();
      case 'groups':
        return renderGroups();
      case 'catalog':
        return renderCatalog();
    }
  }

  function renderCatalog(): string {
    const modelsByEndpoint = new Map<string, ModelTarget[]>(draft.endpoints.map(({ id }) => [id, []]));
    const unassigned: ModelTarget[] = [];
    for (const model of draft.models) {
      (modelsByEndpoint.get(model.endpointId) ?? unassigned).push(model);
    }

    return `
      <div class="flex items-center justify-between flex-wrap gap-3 mb-3">
        <p class="text-xs text-muted">上游与模型由所有实例共享</p>
        <button class="btn btn-primary btn-sm" id="add-endpoint" ${busy ? 'disabled' : ''}>${icon('plus', 'w-3.5 h-3.5')} 新增 Endpoint</button>
      </div>
      <div class="card router-catalog">
        ${draft.endpoints.map((endpoint) => renderEndpointGroup(endpoint, modelsByEndpoint.get(endpoint.id) ?? [])).join('')}
        ${unassigned.length ? renderEndpointGroup(undefined, unassigned) : ''}
        ${draft.endpoints.length || unassigned.length ? '' : '<p class="text-sm text-muted text-center p-8">新增上游后即可添加模型。</p>'}
      </div>`;
  }

  function renderEndpointGroup(endpoint: ModelEndpoint | undefined, models: ModelTarget[]): string {
    const name = escapeHtml(endpoint?.displayName || (endpoint ? '未命名上游' : '缺失的 Endpoint'));
    const disabled = busy ? 'disabled' : '';
    const id = escapeHtml(endpoint?.id ?? '');
    return `
      <article class="router-endpoint-group">
        <div class="router-endpoint-details">
          <div class="flex items-center justify-between gap-2">
            <div class="min-w-0">
              <p class="text-xs text-muted">上游名称</p>
              <h2 class="router-endpoint-name font-semibold">${name}</h2>
            </div>
            ${endpoint ? `<div class="flex items-center gap-1 shrink-0">
              <button class="btn btn-ghost btn-icon-sm" data-action="edit-endpoint" data-id="${id}" title="编辑上游" aria-label="编辑上游 ${name}" ${disabled}>${icon('edit')}</button>
              <button class="btn btn-ghost btn-icon-sm text-destructive" data-action="delete-endpoint" data-id="${id}" title="删除上游" aria-label="删除上游 ${name}" ${disabled}>${icon('trash')}</button>
              <label class="toggle-switch ml-1" title="启用上游"><input type="checkbox" role="switch" data-endpoint-toggle="${id}" aria-label="启用上游 ${name}" ${endpoint.enabled ? 'checked' : ''} ${busy || loadError ? 'disabled' : ''}><span aria-hidden="true"></span></label>
            </div>` : ''}
          </div>
          ${endpoint ? `
            <dl>
              <dt class="text-xs text-muted">${endpoint.apiFormat === 'custom' ? '完整 URL' : 'Base URL'}</dt>
              <dd class="router-endpoint-url font-mono text-sm" title="${escapeHtml(endpoint.baseUrl)}">${escapeHtml(endpoint.baseUrl)}</dd>
            </dl>
            <p class="text-xs text-muted break-all">API Key · ${escapeHtml(endpointCredentialText(endpoint))}</p>
            <div><button class="btn btn-outline btn-sm" data-action="add-model" data-id="${id}" aria-label="为 ${name} 新增模型" ${disabled}>${icon('plus', 'w-3.5 h-3.5')} 新增模型</button></div>
          ` : '<p class="text-xs text-muted">请编辑模型并重新选择上游。</p>'}
        </div>
        ${renderEndpointModels(name, models)}
      </article>`;
  }

  function renderEndpointModels(name: string, models: ModelTarget[]): string {
    if (!models.length) return '<p class="self-center p-4 text-sm text-muted">该上游还没有模型。</p>';

    return `<div class="table-container"><table class="table router-endpoint-models" aria-label="${name} 的模型">
      <thead><tr><th scope="col">显示名称</th><th scope="col">上游模型名称</th><th scope="col">能力标签</th><th scope="col">操作</th></tr></thead>
      <tbody>${models.map((model) => {
        const testing = testingModelId === model.id;
        const id = escapeHtml(model.id);
        const name = escapeHtml(model.displayName);
        return `<tr>
          <td class="font-medium">${name}</td>
          <td class="font-mono text-xs">${escapeHtml(model.upstreamModel)}</td>
          <td><div class="flex flex-wrap gap-1">${model.capabilities.length ? model.capabilities.map((cap) => `<span class="badge badge-outline">${escapeHtml(cap)}</span>`).join('') : '<span class="text-muted text-xs">未标记</span>'}</div></td>
          <td><div class="flex flex-wrap justify-end gap-1">
            <button class="btn btn-ghost btn-sm" data-action="test-model" data-id="${id}" ${!api.hasInstance || busy || testingModelId ? 'disabled' : ''} aria-busy="${testing}">${modelTestButtonContent(testing)}</button>
            <button class="btn btn-ghost btn-icon-sm" data-action="edit-model" data-id="${id}" title="编辑模型" aria-label="编辑模型 ${name}" ${busy ? 'disabled' : ''}>${icon('edit')}</button>
            <button class="btn btn-ghost btn-icon-sm text-destructive" data-action="delete-model" data-id="${id}" title="删除模型" aria-label="删除模型 ${name}" ${busy ? 'disabled' : ''}>${icon('trash')}</button>
          </div></td>
        </tr>`;
      }).join('')}</tbody>
    </table></div>`;
  }

  function modelTestButtonContent(testing: boolean): string {
    return testing
      ? '<span class="spinner inline-block" style="width:0.875rem;height:0.875rem"></span> 测试中...'
      : `${icon('play', 'w-3.5 h-3.5')} 测试`;
  }

  function renderGlobalBindings(): string {
    const badges = {
      disabled: '<span class="badge badge-outline">已禁用</span>',
      unavailable: '<span class="badge badge-destructive">模型不可用</span>',
      configured: '<span class="badge badge-success">已配置</span>',
    };
    return `
      <div class="flex flex-col gap-5">
        <p class="text-xs text-muted">配置当前实例各项能力默认使用的模型。</p>
        ${abilitySections.map(({ title, items }, index) => `<section aria-labelledby="router-ability-heading-${index}">
          <h2 class="text-sm font-semibold mb-2" id="router-ability-heading-${index}">${title}</h2>
          <div class="router-ability-grid">
            ${items.map((workload) => {
              const binding = bindingFor(draft.globalBindings, workload.value);
              const status = globalBindingStatus(draft, workload.value);
              return `<div class="card p-4">
                <div class="flex items-center justify-between gap-2 mb-3">
                  <strong class="text-sm" id="router-workload-${workload.value}">${workload.label}</strong>
                  ${badges[status]}
                </div>
                <select class="select" aria-labelledby="router-workload-${workload.value}" data-global-workload="${workload.value}" ${busy ? 'disabled' : ''}>${bindingOptions(draft, binding, false, '继承实例默认', workload.value !== ModelWorkload.REFLECTION, workload.value !== ModelWorkload.DIALOGUE && workload.value !== ModelWorkload.EMBEDDING)}</select>
                ${workloadHint(workload.value)}
              </div>`;
            }).join('')}
          </div>
        </section>`).join('')}
      </div>`;
  }

  function workloadHint(workload: ModelWorkload): string {
    if (workload === ModelWorkload.VISION) {
      return '<p class="text-xs text-muted mt-2">跟随主对话模型时，图片作为原生内容随主对话请求发送，要求主模型支持识图。指定模型时，主对话接收该模型的转述文本。禁用或未配置时仅提供占位符和不可用提示，图片识别工具也会停用。</p>';
    }
    if (workload === ModelWorkload.MEDIA) {
      return '<p class="text-xs text-muted mt-2">跟随主对话模型时，音视频作为原生内容随主对话请求发送，要求主模型和接口格式支持对应类型。指定模型时，主对话接收该模型的转述文本。禁用或未配置时仅提供占位符和不可用提示。</p>';
    }
    return '';
  }

  function renderGroups(): string {
    const disabled = busy ? 'disabled' : '';
    return `
      <div class="flex items-center justify-end gap-3 mb-3">
        <button class="btn btn-primary btn-sm" id="add-group" ${disabled}>${icon('plus', 'w-3.5 h-3.5')} 手动添加</button>
      </div>
      <div class="card table-card overflow-hidden"><div class="table-container"><table class="table">
        <thead><tr><th>平台</th><th>群 ID</th><th>覆盖槽位</th><th style="text-align:right">操作</th></tr></thead>
        <tbody>${
          draft.groupOverrides.length
            ? draft.groupOverrides.map((group) => `<tr>
                <td><span class="badge badge-outline">${escapeHtml(group.platform)}</span></td>
                <td class="font-mono text-xs">${escapeHtml(group.groupId)}</td>
                <td>${group.bindings.length} 个 diff</td>
                <td style="text-align:right"><div class="flex justify-end gap-1">
                  <button class="btn btn-ghost btn-sm" data-action="edit-group" data-platform="${escapeHtml(group.platform)}" data-group-id="${escapeHtml(group.groupId)}" ${disabled}>${icon('sliders', 'w-3.5 h-3.5')} 配置</button>
                  <button class="btn btn-ghost btn-icon-sm text-destructive" data-action="delete-group" data-platform="${escapeHtml(group.platform)}" data-group-id="${escapeHtml(group.groupId)}" ${disabled}>${icon('trash')}</button>
                </div></td>
              </tr>`).join('')
            : `<tr><td colspan="4" class="text-center text-muted" style="padding:2.5rem">尚无群级覆盖。</td></tr>`
        }</tbody>
      </table></div></div>`;
  }

  function attachPageEvents() {
    container.querySelectorAll<HTMLButtonElement>('[data-router-tab]').forEach((button) => {
      button.addEventListener('click', () => {
        tab = button.dataset.routerTab as typeof tab;
        render();
      });
    });
    container.querySelector('#router-publish')?.addEventListener('click', () => void publish());
    container.querySelector('#router-discard')?.addEventListener('click', () => void discardChanges());
    container.querySelector('#add-endpoint')?.addEventListener('click', () => editEndpoint());
    container.querySelector('#add-group')?.addEventListener('click', () => editGroup());

    const toggleSelector = '[data-endpoint-toggle]';
    container.querySelectorAll<HTMLInputElement>(toggleSelector).forEach((input, index) => {
      input.addEventListener('change', () => {
        const endpoint = draft.endpoints.find(({ id }) => id === input.dataset.endpointToggle);
        if (busy || loadError || !endpoint) return;
        const hadFocus = input === document.activeElement;
        endpoint.enabled = input.checked;
        render();
        if (hadFocus) container.querySelectorAll<HTMLInputElement>(toggleSelector)[index]?.focus();
      });
    });

    container.querySelectorAll<HTMLSelectElement>('[data-global-workload]').forEach((select) => {
      select.addEventListener('change', () => {
        const workload = Number(select.dataset.globalWorkload) as ModelWorkload;
        setBinding(draft.globalBindings, workload, select.value, false);
        render();
      });
    });

    container.querySelectorAll<HTMLElement>('[data-action]').forEach((element) => {
      element.addEventListener('click', () => handleAction(element));
    });
  }

  function handleAction(element: HTMLElement) {
    if (busy) return;
    const action = element.dataset.action;
    const id = element.dataset.id || '';
    if (action === 'add-model') {
      editModel('', id);
    } else if (action === 'edit-endpoint') {
      editEndpoint(id);
    } else if (action === 'delete-endpoint') {
      if (draft.models.some((model) => model.endpointId === id)) {
        toast.error('该 Endpoint 仍被 Model 引用，请先删除或改绑 Model。');
        return;
      }
      draft.endpoints = draft.endpoints.filter((endpoint) => endpoint.id !== id);
      render();
    } else if (action === 'edit-model') {
      editModel(id);
    } else if (action === 'delete-model') {
      if (modelIsReferenced(id)) {
        toast.error('该 Model 仍被路由绑定引用，请先解除引用。');
        return;
      }
      draft.models = draft.models.filter((model) => model.id !== id);
      render();
    } else if (action === 'test-model') {
      void testModel(id);
    } else if (action === 'edit-group') {
      editGroup(element.dataset.platform, element.dataset.groupId);
    } else if (action === 'delete-group') {
      const platform = element.dataset.platform || '';
      const groupId = element.dataset.groupId || '';
      draft.groupOverrides = draft.groupOverrides.filter((group) => group.platform !== platform || group.groupId !== groupId);
      render();
    }
  }

  function editEndpoint(id = '') {
    const existing = draft.endpoints.find((item) => item.id === id);
    const endpoint = existing
      ? structuredClone(existing)
      : create(ModelEndpointSchema, {
          id: newId('endpoint'),
          enabled: true,
          apiKeySource: apiKeyStorageManual,
 apiFormat: 'openai_chat_completions',
        });
    let keyStorage = endpointAPIKeyStorage(endpoint);
    let secretInput = '';
    let clearSecret = false;
    let savingEndpoint = false;
    let secretFile = keyStorage === apiKeyStorageSecretFile ? endpoint.apiKeyRef : '';
    const secretInputField = () => `<div style="position:relative"><input type="password" autocomplete="new-password" class="input font-mono" id="endpoint-key" value="" placeholder="留空则保留现有 Secret" style="padding-right:2.5rem"><button type="button" class="btn btn-ghost btn-icon-sm text-muted" id="endpoint-key-reveal" title="短暂显示 API Key" aria-label="短暂显示 API Key" aria-pressed="false" style="position:absolute;right:0.125rem;top:50%;transform:translateY(-50%);width:2rem;height:2rem">${icon('eye', 'w-3.5 h-3.5')}</button></div>`;
    const secretAction = () => endpoint.apiKeyConfigured && keyStorage === endpointAPIKeyStorage(endpoint)
      ? `<button type="button" class="btn btn-outline btn-sm text-destructive mt-2" id="endpoint-clear-secret">${clearSecret ? '取消清除 API Key' : '清除已保存的 API Key'}</button>${clearSecret ? '<p class="form-hint text-destructive">发布配置后将明确删除现有 Secret。</p>' : ''}`
      : '';
    const keyStorageDetails = () => {
      switch (keyStorage) {
        case apiKeyStorageSecretFile:
          return `<p class="form-hint">推荐 Docker 用户使用，路径类似 /run/secrets/openai；填写绝对路径。</p><div class="form-group mt-2"><label class="form-label">Secret 文件路径</label><input class="input font-mono" id="endpoint-secret-file" value="${escapeHtml(secretFile)}"></div>`;
        case apiKeyStorageWindowsCredentialManager:
          return `<p class="form-hint font-mono">Target: guaitech.frostagent/endpoint/${escapeHtml(endpoint.id)}</p><div class="form-group mt-2"><label class="form-label">API Key（允许为空）</label>${secretInputField()}</div>${secretAction()}`;
        case apiKeyStorageManual:
        default:
          return `<p class="form-hint">手动填写的密钥保存在数据库中，导出备份时会置空。</p><div class="form-group mt-2"><label class="form-label">API Key（允许为空）</label>${secretInputField()}</div>${secretAction()}`;
      }
    };
    void openDialog({
      title: existing ? '编辑 Endpoint' : '新增 Endpoint',
      maxWidth: '34rem',
      canDismiss: () => !savingEndpoint,
      bodyHtml: `
        <div class="form-group"><label class="form-label">显示名称</label><input class="input" id="endpoint-name" value="${escapeHtml(endpoint.displayName)}"></div>
        <div class="form-group"><label class="form-label" for="endpoint-api-format">API 格式</label><select class="select" id="endpoint-api-format">${!endpoint.apiFormat ? '<option value="" selected>旧版 OpenAI（保留已有路径行为）</option>' : ''}${endpointFormats.map(([value, label]) => `<option value="${value}" ${endpoint.apiFormat === value ? 'selected' : ''}>${label}</option>`).join('')}</select></div>
        <div class="form-group"><label class="form-label" for="endpoint-url" id="endpoint-url-label">${endpoint.apiFormat === 'custom' ? '完整 URL' : 'Base URL'}</label><input class="input font-mono" id="endpoint-url" value="${escapeHtml(endpoint.baseUrl)}" placeholder="https://relay.example.com"><p class="form-hint" id="endpoint-url-hint">${escapeHtml(endpointFormatHint(endpoint.apiFormat))}</p></div>
        <div class="form-group"><label class="form-label">API Key 存储格式（必选）</label><select class="select" id="endpoint-key-storage" required><option value="${apiKeyStorageManual}" ${keyStorage === apiKeyStorageManual ? 'selected' : ''}>手动填写</option><option value="${apiKeyStorageWindowsCredentialManager}" ${keyStorage === apiKeyStorageWindowsCredentialManager ? 'selected' : ''}>写入 Windows Credential Manager</option><option value="${apiKeyStorageSecretFile}" ${keyStorage === apiKeyStorageSecretFile ? 'selected' : ''}>secret_file</option></select><div id="endpoint-key-storage-details">${keyStorageDetails()}</div></div>
        <label class="flex items-center gap-2 text-sm"><input type="checkbox" class="checkbox" id="endpoint-enabled" ${endpoint.enabled ? 'checked' : ''}>启用 Endpoint</label>`,
      footerHtml: `<button class="btn btn-outline btn-sm dialog-close-btn">取消</button><button class="btn btn-primary btn-sm" id="endpoint-confirm">保存</button>`,
      onMount: (dialog, close) => {
        const urlInput = dialog.querySelector<HTMLInputElement>('#endpoint-url')!;
        const formatSelect = dialog.querySelector<HTMLSelectElement>('#endpoint-api-format')!;
        const storageSelect = dialog.querySelector<HTMLSelectElement>('#endpoint-key-storage')!;
        const storageDetails = dialog.querySelector<HTMLElement>('#endpoint-key-storage-details')!;
        const captureStorageValue = () => {
          if (endpointUsesAPIKeyInput(keyStorage)) {
            secretInput = dialog.querySelector<HTMLInputElement>('#endpoint-key')?.value ?? secretInput;
          } else if (keyStorage === apiKeyStorageSecretFile) {
            secretFile = dialog.querySelector<HTMLInputElement>('#endpoint-secret-file')?.value ?? secretFile;
          }
        };
        const renderStorageDetails = () => {
          storageDetails.innerHTML = keyStorageDetails();
          const secretInputElement = dialog.querySelector<HTMLInputElement>('#endpoint-key');
          const revealButton = dialog.querySelector<HTMLButtonElement>('#endpoint-key-reveal');
          if (secretInputElement && revealButton) {
            let hideTimer: number | undefined;
            const hideSecret = () => {
              if (hideTimer !== undefined) window.clearTimeout(hideTimer);
              hideTimer = undefined;
              secretInputElement.type = 'password';
              revealButton.title = '短暂显示 API Key';
              revealButton.setAttribute('aria-label', '短暂显示 API Key');
              revealButton.setAttribute('aria-pressed', 'false');
              revealButton.innerHTML = icon('eye', 'w-3.5 h-3.5');
            };
            revealButton.addEventListener('click', () => {
              if (secretInputElement.type === 'text') {
                hideSecret();
                return;
              }
              secretInputElement.type = 'text';
              revealButton.title = '隐藏 API Key';
              revealButton.setAttribute('aria-label', '隐藏 API Key');
              revealButton.setAttribute('aria-pressed', 'true');
              revealButton.innerHTML = icon('eye_off', 'w-3.5 h-3.5');
              hideTimer = window.setTimeout(hideSecret, 3000);
            });
            revealButton.addEventListener('blur', hideSecret);
          }
          dialog.querySelector('#endpoint-clear-secret')?.addEventListener('click', () => {
            captureStorageValue();
            clearSecret = !clearSecret;
            if (clearSecret) secretInput = '';
            renderStorageDetails();
          });
        };
        formatSelect.addEventListener('change', () => {
          dialog.querySelector('#endpoint-url-label')!.textContent = formatSelect.value === 'custom' ? '完整 URL' : 'Base URL';
          dialog.querySelector('#endpoint-url-hint')!.textContent = endpointFormatHint(formatSelect.value);
          urlInput.placeholder = formatSelect.value === 'custom' ? 'https://relay.example.com/custom/chat' : 'https://relay.example.com';
        });
        storageSelect.addEventListener('change', () => {
          captureStorageValue();
          keyStorage = Number(storageSelect.value) as ModelAPIKeyStorage;
          secretInput = '';
          clearSecret = false;
          renderStorageDetails();
        });
        renderStorageDetails();
        dialog.querySelector('#endpoint-confirm')?.addEventListener('click', async (event) => {
          if (savingEndpoint) return;
          captureStorageValue();
          if (keyStorage === apiKeyStorageSecretFile && !secretFile.trim()) {
            toast.error('请填写 Secret 文件路径');
            return;
          }
          const confirmButton = event.currentTarget as HTMLButtonElement;
          const submittedSecret = secretInput;
          const submittedClearSecret = clearSecret;
          const restoreControls = disableDialogControls(dialog);
          savingEndpoint = true;
          confirmButton.setAttribute('aria-busy', 'true');
          confirmButton.innerHTML = '<span class="spinner inline-block" style="width:0.875rem;height:0.875rem"></span> 保存中...';
          try {
            endpoint.displayName = dialog.querySelector<HTMLInputElement>('#endpoint-name')!.value;
            endpoint.baseUrl = urlInput.value;
            endpoint.apiFormat = formatSelect.value;
            endpoint.apiKeySource = keyStorage;
            endpoint.apiKeyRef = keyStorage === apiKeyStorageSecretFile
              ? secretFile.trim()
              : keyStorage === apiKeyStorageWindowsCredentialManager
                  ? `guaitech.frostagent/endpoint/${endpoint.id}`
                  : `endpoint/${endpoint.id}`;
            endpoint.enabled = dialog.querySelector<HTMLInputElement>('#endpoint-enabled')!.checked;
            const configuration = cloneConfiguration(draft);
            const index = configuration.endpoints.findIndex((item) => item.id === endpoint.id);
            if (index >= 0) configuration.endpoints[index] = endpoint;
            else configuration.endpoints.push(endpoint);
            if (!(await saveDraft(false, configuration))) return;
            let secretResponse: { success: boolean; error: string; configured: boolean } | undefined;
            if (submittedClearSecret) {
              secretResponse = await api.clearDraftEndpointSecret(endpoint.id);
            } else if (submittedSecret !== '') {
              secretResponse = await api.setDraftEndpointSecret(endpoint.id, submittedSecret);
            }
            if (secretResponse && !secretResponse.success) {
              toast.error(secretResponse.error || '保存 API Key 失败');
              return;
            }
            if (secretResponse) {
              const savedEndpoint = draft.endpoints.find((item) => item.id === endpoint.id);
              if (savedEndpoint) savedEndpoint.apiKeyConfigured = secretResponse.configured;
              hasDraftSecretChanges = true;
            }
            close();
            render();
          } catch (err) {
            toast.error('保存 API Key 失败: ' + errorText(err));
          } finally {
            savingEndpoint = false;
            restoreControls();
            confirmButton.removeAttribute('aria-busy');
            confirmButton.textContent = '保存';
          }
        });
      },
    });
  }

  function editModel(id = '', endpointId = '') {
    const existing = draft.models.find((item) => item.id === id);
    const model = existing
      ? structuredClone(existing)
      : create(ModelTargetSchema, { id: newId('model'), enabled: true, endpointId });
    let savingModel = false;
    let syncingModelList = false;
    let fetchingModels = false;
    const pickerEvents = new window.AbortController();
    void openDialog({
      title: existing ? '编辑 Model' : '新增 Model',
      maxWidth: '36rem',
      canDismiss: () => !savingModel && !syncingModelList,
      onClose: () => pickerEvents.abort(),
      bodyHtml: `
        <div class="form-group"><label class="form-label">Endpoint</label><select class="select" id="model-endpoint">${draft.endpoints.map((endpoint) => `<option value="${escapeHtml(endpoint.id)}" ${endpoint.id === model.endpointId ? 'selected' : ''}>${escapeHtml(endpoint.displayName)}</option>`).join('')}</select></div>
        <div class="form-group"><label class="form-label">Endpoint 模型名称</label><div class="flex gap-2"><input class="input font-mono" id="model-upstream" value="${escapeHtml(model.upstreamModel)}" style="min-width:0;flex:1"><button type="button" class="btn btn-outline btn-icon-sm" id="upstream-model-picker" style="display:none" title="选择获取到的模型" aria-label="选择获取到的模型" aria-haspopup="listbox" aria-expanded="false">${icon('chevron_down', 'w-3.5 h-3.5')}</button><div class="router-model-options" id="upstream-model-options" popover="auto" role="listbox" aria-label="获取到的模型"></div><button type="button" class="btn btn-outline btn-sm" id="fetch-models">获取名称</button></div></div>
        <div class="form-group"><label class="form-label" for="model-name">显示名称</label><input class="input" id="model-name" value="${escapeHtml(model.displayName)}" placeholder="可从上游获取，或手动填写"></div>
        <div class="form-group"><label class="form-label" for="model-max-input">最大输入 Tokens（可选）</label><input class="input" id="model-max-input" type="number" min="0" step="1" value="${model.maxInputTokens || ''}" placeholder="未配置时，超限输入将跳过处理"></div>
        <div class="form-group"><label class="form-label">能力标签</label><div class="flex gap-4 flex-wrap">${['text', 'tools', 'vision', 'audio', 'video', 'embedding', 'stream'].map((capability) => `<label class="flex items-center gap-2 text-sm"><input type="checkbox" class="checkbox model-cap" value="${capability}" ${model.capabilities.some((value) => value.trim().toLowerCase() === capability) ? 'checked' : ''} ${model.upstreamModel.trim() ? 'disabled' : ''}>${capability}</label>`).join('')}</div><p class="form-hint text-muted" id="model-capability-status" style="display:${model.upstreamModel.trim() ? 'block' : 'none'}">正在获取元数据...</p></div>
        <p class="form-hint" id="model-capability-hint" style="display:none">根据 models.dev 的列表自动获取并勾选了元数据，可能存在偏差，请以实际表现为准。</p>
        <label class="flex items-center gap-2 text-sm"><input type="checkbox" class="checkbox" id="model-enabled" ${model.enabled ? 'checked' : ''}>启用 Model</label>`,
      footerHtml: `<button class="btn btn-outline btn-sm dialog-close-btn">取消</button><button class="btn btn-primary btn-sm" id="model-confirm">保存</button>`,
      onMount: (dialog, close) => {
        const endpointSelect = dialog.querySelector<HTMLSelectElement>('#model-endpoint')!;
        const upstreamInput = dialog.querySelector<HTMLInputElement>('#model-upstream')!;
        const upstreamPicker = dialog.querySelector<HTMLButtonElement>('#upstream-model-picker')!;
        const upstreamOptions = dialog.querySelector<HTMLElement>('#upstream-model-options')!;
        const dialogBody = dialog.querySelector<HTMLElement>('.dialog-body')!;
        const fetchButton = dialog.querySelector<HTMLButtonElement>('#fetch-models')!;
        let fetchedModels: { id: string; displayName: string }[] = [];
        const updateFetchAvailability = () => {
          const custom = draft.endpoints.find((endpoint) => endpoint.id === endpointSelect.value)?.apiFormat === 'custom';
          fetchButton.disabled = !api.hasInstance || custom || fetchingModels;
          fetchButton.title = custom ? '自定义端点请手动填写模型名称'
            : !api.hasInstance ? '请选择已启用官方模型路由器的实例，或手动填写模型名称' : '';
        };
        updateFetchAvailability();
        const displayInput = dialog.querySelector<HTMLInputElement>('#model-name')!;
        const capabilityHint = dialog.querySelector<HTMLElement>('#model-capability-hint')!;
        const capabilityStatus = dialog.querySelector<HTMLElement>('#model-capability-status')!;
        // An upstream suggestion may be updated, but a saved or typed label may not.
        let autoDisplayName = '';
        displayInput.addEventListener('input', () => { autoDisplayName = ''; });
        let inferSeq = 0;
        let capabilityPending = false;
        const syncDisplayName = (upstreamLabel?: string) => {
          const current = displayInput.value.trim();
          if (current !== '' && current !== autoDisplayName) return;
          const id = upstreamInput.value.trim();
          autoDisplayName = upstreamLabel ?? fetchedModels.find((model) => model.id === id)?.displayName ?? '';
          displayInput.value = autoDisplayName;
        };
        // While a lookup is pending the capability boxes stay locked and the
        // status line shows. After capabilityLockMs the boxes unlock no matter
        // what; a response that arrives later is discarded so the user's manual
        // choice is never overwritten.
        const setCapabilityPending = (pending: boolean) => {
          capabilityPending = pending;
          capabilityStatus.style.display = pending ? 'block' : 'none';
          dialog.querySelectorAll<HTMLInputElement>('.model-cap').forEach((input) => {
            input.disabled = pending || savingModel;
          });
        };
        const inferCapabilities = async () => {
          const name = upstreamInput.value.trim();
          const seq = ++inferSeq;
          capabilityHint.style.display = 'none';
          if (!name) {
            setCapabilityPending(false);
            return;
          }
          setCapabilityPending(true);
          let settled = false;
          const timer = window.setTimeout(() => {
            if (settled || seq !== inferSeq) return;
            settled = true;
            setCapabilityPending(false);
          }, capabilityLockMs);
          try {
            const response = await api.inferModelCapabilities(name);
            if (settled || seq !== inferSeq) return;
            settled = true;
            window.clearTimeout(timer);
            setCapabilityPending(false);
            // Lookups never overwrite the saved tags of an unchanged existing model.
            const apply = shouldApplyInferredCapabilities({
              isNewModel: !existing,
              openedUpstream: model.upstreamModel,
              upstream: name,
            });
            capabilityHint.style.display = response.found && apply ? 'block' : 'none';
            if (!response.found || !apply) return;
            // models.dev only describes text/tools/vision; other tags such as
            // embedding keep whatever the user chose.
            dialog.querySelectorAll<HTMLInputElement>('.model-cap').forEach((input) => {
              if (!['text', 'tools', 'vision'].includes(input.value)) return;
              input.checked = response.capabilities.includes(input.value);
            });
          } catch {
            if (settled || seq !== inferSeq) return;
            settled = true;
            window.clearTimeout(timer);
            setCapabilityPending(false);
            capabilityHint.style.display = 'none';
          }
        };
        const commitUpstream = (upstreamLabel?: string) => {
          syncDisplayName(upstreamLabel);
          void inferCapabilities();
        };
        const closeUpstreamOptions = () => {
          if (upstreamOptions.matches(':popover-open')) upstreamOptions.hidePopover();
        };
        const visiblePickerRect = () => {
          const pickerRect = upstreamPicker.getBoundingClientRect();
          const bodyRect = dialogBody.getBoundingClientRect();
          return pickerRect.bottom > Math.max(0, bodyRect.top) &&
            pickerRect.top < Math.min(window.innerHeight, bodyRect.bottom) ? pickerRect : null;
        };
        const positionUpstreamOptions = (pickerRect: DOMRect) => {
          const inputRect = upstreamInput.getBoundingClientRect();
          const viewportPadding = 8;
          const gap = 4;
          const maxHeight = 320;
          const desiredHeight = Math.min(maxHeight, fetchedModels.length * 34 + 8);
          const spaceBelow = window.innerHeight - pickerRect.bottom - gap - viewportPadding;
          const spaceAbove = pickerRect.top - gap - viewportPadding;
          const openBelow = spaceBelow >= Math.min(desiredHeight, 192) || spaceBelow >= spaceAbove;
          const menuHeight = Math.max(0, Math.min(maxHeight, openBelow ? spaceBelow : spaceAbove));
          const menuWidth = Math.min(
            Math.max(240, pickerRect.right - inputRect.left),
            window.innerWidth - viewportPadding * 2,
          );
          const left = Math.min(
            Math.max(viewportPadding, inputRect.left),
            window.innerWidth - menuWidth - viewportPadding,
          );
          // The rectangles are in viewport pixels, while the fixed popover's CSS lengths are zoomed.
          const zoom = Number(window.getComputedStyle(document.documentElement).zoom) || 1;
          upstreamOptions.style.left = `${left / zoom}px`;
          upstreamOptions.style.top = openBelow ? `${(pickerRect.bottom + gap) / zoom}px` : 'auto';
          upstreamOptions.style.bottom = openBelow ? 'auto' : `${(window.innerHeight - pickerRect.top + gap) / zoom}px`;
          upstreamOptions.style.width = `${menuWidth / zoom}px`;
          upstreamOptions.style.maxHeight = `${menuHeight / zoom}px`;
        };
        upstreamPicker.addEventListener('click', () => {
          if (upstreamOptions.matches(':popover-open')) {
            closeUpstreamOptions();
            return;
          }
          const pickerRect = visiblePickerRect();
          if (!pickerRect) return;
          positionUpstreamOptions(pickerRect);
          upstreamOptions.showPopover();
        });
        const repositionUpstreamOptions = () => {
          if (!upstreamOptions.matches(':popover-open')) return;
          const pickerRect = visiblePickerRect();
          if (!pickerRect) {
            closeUpstreamOptions();
            return;
          }
          positionUpstreamOptions(pickerRect);
        };
        window.addEventListener('resize', repositionUpstreamOptions, { signal: pickerEvents.signal });
        dialogBody.addEventListener('scroll', repositionUpstreamOptions);
        upstreamOptions.addEventListener('toggle', () => {
          upstreamPicker.setAttribute('aria-expanded', String(upstreamOptions.matches(':popover-open')));
        });
        endpointSelect.addEventListener('change', () => {
          updateFetchAvailability();
          fetchedModels = [];
          syncDisplayName();
          closeUpstreamOptions();
          upstreamPicker.style.display = 'none';
          upstreamOptions.innerHTML = '';
        });
        upstreamOptions.addEventListener('click', (event) => {
          const option = (event.target as HTMLElement).closest<HTMLElement>('[data-model-index]');
          if (!option) return;
          const selected = fetchedModels[Number(option.dataset.modelIndex)];
          if (selected !== undefined) {
            upstreamInput.value = selected.id;
            commitUpstream(selected.displayName);
          }
          closeUpstreamOptions();
        });
        upstreamInput.addEventListener('change', () => commitUpstream());
        // Opening an existing model looks up its metadata within the same lock window.
        if (upstreamInput.value.trim()) void inferCapabilities();
        fetchButton.addEventListener('click', async () => {
          if (fetchButton.disabled || savingModel) return;
          fetchingModels = true;
          syncingModelList = true;
          const endpointId = endpointSelect.value;
          const confirmButton = dialog.querySelector<HTMLButtonElement>('#model-confirm')!;
          confirmButton.disabled = true;
          fetchButton.disabled = true;
          fetchButton.setAttribute('aria-busy', 'true');
          fetchButton.innerHTML = '<span class="spinner inline-block" style="width:0.875rem;height:0.875rem"></span> 获取中...';
          try {
            if (!(await saveDraft(false)) || unmounted) return;
            syncingModelList = false;
            const response = await api.listUpstreamModels(endpointId);
            if (!dialog.isConnected || endpointId !== endpointSelect.value || unmounted) return;
            if (response.error) {
              toast.error(response.error);
              return;
            }
            fetchedModels = response.modelDetails?.length
              ? response.modelDetails
              : response.models.map((id) => ({ id, displayName: '' }));
            upstreamOptions.innerHTML = fetchedModels.map(({ id, displayName }, index) => {
              const label = displayName ? `${displayName} (${id})` : id;
              return `<button type="button" class="dropdown-item font-mono" role="option" data-model-index="${index}">${escapeHtml(label)}</button>`;
            }).join('');
            syncDisplayName();
            closeUpstreamOptions();
            upstreamPicker.style.display = fetchedModels.length ? 'inline-flex' : 'none';
            toast.success(`已获取 ${fetchedModels.length} 个模型`);
          } catch (err) {
            if (dialog.isConnected && !unmounted) toast.error('获取模型列表失败: ' + errorText(err));
          } finally {
            syncingModelList = false;
            fetchingModels = false;
            updateFetchAvailability();
            confirmButton.disabled = false;
            fetchButton.removeAttribute('aria-busy');
            fetchButton.textContent = '获取名称';
          }
        });
        dialog.querySelector('#model-confirm')?.addEventListener('click', async (event) => {
          if (savingModel || fetchingModels) return;
          const upstreamModel = upstreamInput.value.trim();
          if (!upstreamModel) {
            toast.error('请填写 Endpoint 模型名称');
            return;
          }
          const displayName = displayInput.value.trim();
          if (!displayName) {
            toast.error('请填写显示名称');
            displayInput.focus();
            return;
          }
          model.displayName = displayName;
          model.endpointId = endpointSelect.value;
          model.upstreamModel = upstreamModel;
          model.enabled = dialog.querySelector<HTMLInputElement>('#model-enabled')!.checked;
          const maximumInput=dialog.querySelector<HTMLInputElement>("#model-max-input")!.value;
          const maxInputTokens=maximumInput===""?0:Number(maximumInput);
          if(!Number.isInteger(maxInputTokens)||maxInputTokens<0||maxInputTokens>2147483647){toast.error("最大输入 Tokens 必须是非负整数");return;}
          model.maxInputTokens=maxInputTokens;
          model.capabilities = Array.from(dialog.querySelectorAll<HTMLInputElement>('.model-cap:checked')).map((item) => item.value);
          const configuration = cloneConfiguration(draft);
          const index = configuration.models.findIndex((item) => item.id === model.id);
          if (index >= 0) configuration.models[index] = model;
          else configuration.models.push(model);
          const confirmButton = event.currentTarget as HTMLButtonElement;
          const restoreControls = disableDialogControls(dialog);
          savingModel = true;
          confirmButton.setAttribute('aria-busy', 'true');
          confirmButton.textContent = '保存中...';
          try {
            if (!(await saveDraft(false, configuration))) return;
            close();
            render();
          } finally {
            savingModel = false;
            restoreControls();
            setCapabilityPending(capabilityPending);
            confirmButton.removeAttribute('aria-busy');
            confirmButton.textContent = '保存';
          }
        });
      },
    });
  }

  function editGroup(platform = '', groupId = '') {
    const existing = draft.groupOverrides.find((item) => item.platform === platform && item.groupId === groupId);
    const group = existing
      ? structuredClone(existing)
      : create(GroupModelOverrideSchema, { platform: platform || 'onebot', groupId, bindings: [] });
    void openDialog({
      title: '群级模型配置',
      description: '仅保存相对于实例默认配置的差异。',
      maxWidth: '38rem',
      bodyHtml: `
        <div style="display:grid;grid-template-columns:1fr 1fr;gap:.75rem"><div class="form-group"><label class="form-label">平台</label><input class="input" id="group-platform" value="${escapeHtml(group.platform)}"></div><div class="form-group"><label class="form-label">群 ID</label><input class="input font-mono" id="group-id" value="${escapeHtml(group.groupId)}"></div></div>
        ${groupWorkloads.map((workload) => `<div class="card router-group-card p-3"><div class="flex items-center justify-between gap-2 mb-2"><strong class="text-sm">${workload.label}</strong></div><select class="select group-binding" data-workload="${workload.value}">${bindingOptions(draft, bindingFor(group.bindings, workload.value), true, '继承实例默认', workload.value !== ModelWorkload.REFLECTION && workload.value !== ModelWorkload.EMBEDDING, workload.value !== ModelWorkload.DIALOGUE && workload.value !== ModelWorkload.EMBEDDING)}</select>${workloadHint(workload.value)}</div>`).join('')}`,
      footerHtml: `<button class="btn btn-outline btn-sm dialog-close-btn">取消</button><button class="btn btn-primary btn-sm" id="group-confirm">保存</button>`,
      onMount: (dialog, close) => {
        dialog.querySelector('#group-confirm')?.addEventListener('click', () => {
          const oldPlatform = group.platform;
          const oldGroupId = group.groupId;
          group.platform = dialog.querySelector<HTMLInputElement>('#group-platform')!.value.trim().toLowerCase();
          group.groupId = dialog.querySelector<HTMLInputElement>('#group-id')!.value.trim();
          group.bindings = [];
          dialog.querySelectorAll<HTMLSelectElement>('.group-binding').forEach((select) => {
            setBinding(group.bindings, Number(select.dataset.workload) as ModelWorkload, select.value, true);
          });
          const index = draft.groupOverrides.findIndex((item) => item.platform === oldPlatform && item.groupId === oldGroupId);
          if (index >= 0) draft.groupOverrides[index] = group;
          else draft.groupOverrides.push(group);
          close();
          render();
        });
      },
    });
  }

  function modelIsReferenced(modelId: string): boolean {
    return [...draft.globalBindings, ...draft.groupOverrides.flatMap((group) => group.bindings)]
      .some((binding) => binding.modelId === modelId);
  }

  async function testModel(modelId: string) {
    if (!api.hasInstance || busy || testingModelId) return;
    testingModelId = modelId;
    busy = true;
    render();
    const saved = await saveDraft(false);
    busy = false;
    if (!saved || unmounted) {
      testingModelId = '';
      render();
      return;
    }
    render();
    try {
      const response = await api.testModel(modelId);
      if (unmounted) return;
      if (!response.success) {
        toast.error(response.error || '测试失败');
        return;
      }
      void openDialog({
        title: '模型测试成功',
        description: `耗时 ${response.durationMs} ms · 提示词：Introduce yourself in one sentence.`,
        bodyHtml: `<div class="card p-3 whitespace-pre-wrap select-text">${escapeHtml(response.content)}</div>`,
        footerHtml: `<button class="btn btn-primary btn-sm dialog-close-btn">关闭</button>`,
      });
    } catch (err) {
      toast.error('测试失败: ' + errorText(err));
    } finally {
      testingModelId = '';
      updateModelTestButtons();
    }
  }

  function updateModelTestButtons() {
    container.querySelectorAll<HTMLButtonElement>('[data-action="test-model"]').forEach((button) => {
      const testing = testingModelId === button.dataset.id;
      button.disabled = !api.hasInstance || busy || testingModelId !== '';
      button.setAttribute('aria-busy', String(testing));
      button.innerHTML = modelTestButtonContent(testing);
    });
  }

  function openRequestedGroup() {
    const query = window.location.hash.split('?')[1] || '';
    const params = new URLSearchParams(query);
    const platform = params.get('platform') || '';
    const groupId = params.get('group_id') || '';
    if (!platform || !groupId) return;
    tab = 'groups';
    render();
    editGroup(platform.toLowerCase(), groupId);
  }

  function errorText(error: unknown): string {
    return error instanceof Error ? error.message : String(error);
  }

  void load();
  return () => {
    unmounted = true;
    lifecycle.abort();
  };
}
