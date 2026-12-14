import { instanceState } from '../instance-state';
import { controlPlaneFetch } from './control-auth';

export interface PluginResources {
  busy: boolean;
  calls: number;
  failures: number;
  timeouts: number;
  cancellations: number;
  quotaExceeded: number;
  lastDurationMicros: number;
  liveBytes: number;
  allocatedBytes: number;
  memoryLimitBytes: number;
  memoryLimitHits: number;
}

export interface Plugin {
  id: string;
  source: 'bundled' | 'local';
  version: string;
  permissions: string[];
  installed: boolean;
  enabled: boolean;
  active: boolean;
  // The provider selection survives a stopped or uninstalled TS plugin.
  stickerMode?: 'go' | 'plugin';
  requiresRebind: boolean;
  grants: string[];
  sessions: string[];
  allSessions: boolean;
  revision: string;
  count: number;
  resources?: PluginResources;
  audit: string[];
  error?: string;
}

export type PluginChange =
  | { action: 'install' }
  | { action: 'install' | 'upgrade'; artifact: string }
  | { action: 'install' | 'upgrade'; version: string }
  | { action: 'enable' | 'disable' | 'uninstall' }
  | { action: 'enable' | 'rollback' | 'purge' | 'reload'; confirm: true }
  | {
      action: 'grant';
      grants: string[];
      sessions: string[];
      allSessions: boolean;
      confirm: true;
    };

export class PluginRequestError extends Error {
  constructor(
    readonly status: number,
    message: string,
  ) {
    super(message);
  }
}

export function createPluginsAPI(lifecycle: AbortSignal) {
  const id = instanceState.selected?.id;
  const signal = AbortSignal.any([instanceState.signal, lifecycle]);

  async function request(
    body?: PluginChange & Pick<Plugin, 'id' | 'revision'>,
  ): Promise<Plugin[]> {
    if (!id) throw new Error('请先选择实例');
    signal.throwIfAborted();
    const response = await controlPlaneFetch(
      `/api/instances/${encodeURIComponent(id)}/plugins`,
      {
        signal,
        cache: 'no-store',
        method: body ? 'POST' : 'GET',
        headers: body ? { 'Content-Type': 'application/json' } : undefined,
        body: body ? JSON.stringify(body) : undefined,
      },
    );
    // A non-experimental host may return a plain 404 rather than JSON.
    const result = await response.json().catch(() => null);
    signal.throwIfAborted();
    if (!response.ok) {
      throw new PluginRequestError(
        response.status,
        body?.action === 'reload' && result?.state === 'reloaded'
          ? '热重载已完成，但宿主未能返回最新状态。请勿重复提交。'
          : result?.error || `HTTP ${response.status}`,
      );
    }
    if (!Array.isArray(result?.plugins)) throw new Error('无法读取插件列表');
    return result.plugins;
  }

  return {
    signal,
    list: () => request(),
    change: ({ id, revision }: Plugin, change: PluginChange) =>
      request({ id, revision, ...change }),
  };
}
