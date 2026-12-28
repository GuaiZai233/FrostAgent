import type { ExtensionCore } from './extension';

export type ModelWorkload =
  | 'dialogue' | 'subagent' | 'vision' | 'media' | 'reflection'
  | 'memory_extract' | 'group_compact' | 'embedding';

export interface ModelScope {
  platform?: string;
  group_id?: string;
}

export interface ModelChat {
  Messages: ReadonlyArray<{
    Role: string;
    Content: string | null | ReadonlyArray<Record<string, unknown>>;
    ToolCalls?: ReadonlyArray<Record<string, unknown>>;
    ToolCallID?: string;
  }>;
  Tools?: ReadonlyArray<Record<string, unknown>>;
  Route?: { Platform?: string; GroupID?: string };
  MaxTokens?: number;
  Temperature?: number;
  ToolChoice?: string;
  BoundedOutput?: boolean;
}

function result(value: unknown) {
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw Error();
  const data = value as Record<string, unknown>;
  if (data.error) throw data.error;
  return data;
}

/** One native snapshot per guest dispatch, including all stream reads. */
export function requireModel(core: Readonly<ExtensionCore>) {
  const service = core.require('model');
  type ChatWorkload = Exclude<ModelWorkload, 'embedding'>;
  return Object.freeze({
    snapshot: () => result(service.call('snapshot')),
    resolve: (workload: ModelWorkload, scope: ModelScope = {}) =>
      result(service.call('resolve', { workload, ...scope })),
    embed: (input: readonly string[], scope: ModelScope = {}) =>
      result(service.call('embed', { input, ...scope })),
    chat: (workload: ChatWorkload, request: ModelChat) =>
      result(service.call('chat', { workload, request })),
    stream(workload: ChatWorkload, request: ModelChat, emit: (delta: string) => void) {
      let part = result(service.call('stream', { workload, request }));
      while (typeof part.delta === 'string') {
        emit(part.delta);
        part = result(service.call('stream'));
      }
      return result(part.response);
    },
  });
}
