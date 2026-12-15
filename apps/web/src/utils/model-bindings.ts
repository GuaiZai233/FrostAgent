import { create } from '@bufbuild/protobuf';
import {
  ModelBindingMode,
  ModelBindingSchema,
  ModelWorkload,
  type ModelBinding,
  type ModelRouterConfiguration,
} from '@frostagent/proto';
import { escapeHtml } from './formatters';

export const workloads = [
  { value: ModelWorkload.DIALOGUE, label: '主对话' },
  { value: ModelWorkload.SUBAGENT, label: '子 Agent' },
  { value: ModelWorkload.VISION, label: '多模态（图片）' },
  { value: ModelWorkload.MEDIA, label: '多模态（全链路）' },
  { value: ModelWorkload.REFLECTION, label: '反思' },
  { value: ModelWorkload.MEMORY_EXTRACT, label: '记忆提取' },
  { value: ModelWorkload.GROUP_COMPACT, label: '上下文压缩' },
  { value: ModelWorkload.EMBEDDING, label: 'Embedding' },
] as const;

// Group overrides cannot carry the media workload: it is configured globally
// only, because group-level media bindings are never persisted.
export const groupWorkloads = workloads.filter((workload) => workload.value !== ModelWorkload.MEDIA);

export function bindingFor(bindings: ModelBinding[], workload: ModelWorkload): ModelBinding | undefined {
  return bindings.find((binding) => binding.workload === workload);
}

export function bindingOptions(
  configuration: ModelRouterConfiguration,
  binding: ModelBinding | undefined,
  allowInherit: boolean,
  inheritLabel = '继承实例默认',
  allowDisabled = true,
  allowFollowDialogue = false,
): string {
  const selectedMode = binding?.mode ?? (
    allowInherit
      ? ModelBindingMode.INHERIT
      : allowFollowDialogue && !allowDisabled
        ? ModelBindingMode.FOLLOW_DIALOGUE
        : ModelBindingMode.DISABLED
  );
  const selectedModel = binding?.modelId || '';
  const items: string[] = [];
  if (allowInherit) items.push(`<option value="inherit" ${selectedMode === ModelBindingMode.INHERIT ? 'selected' : ''}>${escapeHtml(inheritLabel)}</option>`);
  if (allowFollowDialogue) items.push(`<option value="follow-dialogue" ${selectedMode === ModelBindingMode.FOLLOW_DIALOGUE ? 'selected' : ''}>跟随主对话</option>`);
  if (allowDisabled) items.push(`<option value="disabled" ${selectedMode === ModelBindingMode.DISABLED ? 'selected' : ''}>Disabled</option>`);
  const providers = new Map(configuration.endpoints.map((endpoint) => [endpoint.id, endpoint.displayName]));
  const labelCounts = new Map<string, number>();
  const options = configuration.models.map((model) => {
    const provider = providers.get(model.endpointId) || '未知 Endpoint';
    // Keep the boundary visible even for a provider named e.g. "team/relay".
    const prefix = provider.includes('/') || provider.startsWith('"') ? JSON.stringify(provider) : provider;
    const name = `${prefix}/${model.displayName}`;
    const label = model.displayName === model.upstreamModel ? name : `${name} · ${model.upstreamModel}`;
    // Native option text collapses whitespace, and labels can contain our separators.
    const text = label.replace(/\s+/g, ' ').trim();
    labelCounts.set(text, (labelCounts.get(text) ?? 0) + 1);
    return { id: model.id, text };
  });
  for (const { id, text } of options) {
    let label = text;
    if ((labelCounts.get(text) ?? 0) > 1) {
      const qualified = `${text} [${id.replace(/\s+/g, ' ')}]`;
      label = qualified;
      for (let n = 2; labelCounts.has(label); n++) label = `${qualified} (${n})`;
      labelCounts.set(label, 1);
    }
    items.push(`<option value="model:${escapeHtml(id)}" ${selectedMode === ModelBindingMode.MODEL && selectedModel === id ? 'selected' : ''}>${escapeHtml(label)}</option>`);
  }
  return items.join('');
}

export function setBinding(bindings: ModelBinding[], workload: ModelWorkload, value: string, allowInherit: boolean) {
  const index = bindings.findIndex((binding) => binding.workload === workload);
  if (value === 'inherit' && allowInherit) {
    if (index >= 0) bindings.splice(index, 1);
    return;
  }
  const binding = create(ModelBindingSchema, {
    workload,
    mode: value === 'disabled'
      ? ModelBindingMode.DISABLED
      : value === 'follow-dialogue'
        ? ModelBindingMode.FOLLOW_DIALOGUE
        : ModelBindingMode.MODEL,
    modelId: value.startsWith('model:') ? value.slice(6) : '',
  });
  if (index >= 0) bindings[index] = binding;
  else bindings.push(binding);
}
