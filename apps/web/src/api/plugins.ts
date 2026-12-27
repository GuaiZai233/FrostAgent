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

export interface NativePlugin {
  id: string;
  source: 'native';
  version: string;
  installed: boolean;
  enabled: boolean;
  active: boolean;
  state: 'disabled' | 'waiting' | 'starting' | 'active' | 'failed';
  error?: string;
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
  enabledIntent?: boolean;
  requiresReauthorization?: boolean;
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
  | { action: 'enable' | 'disable' }
  | { action: 'uninstall'; deleteData?: boolean }
  | { action: 'enable' | 'rollback' | 'purge' | 'reload'; confirm: true }
  | {
      action: 'grant';
      grants: string[];
      sessions: string[];
      allSessions: boolean;
      confirm: true;
    };

export interface PluginUsage {
  pluginId: string;
  databaseBytes: number;
  kvBytes: number;
  fileBytes: number;
  assetBytes: number;
  totalBytes: number;
  limitBytes: number;
}

export interface PluginDataOverview {
  instanceId: string;
  usage: {
    instanceId: string;
    instanceBytes: number;
    instanceLimitBytes: number;
    assetPhysicalBytes: number;
    plugins: PluginUsage[];
  };
  limits: {
    instanceBytes: number;
    pluginBytes: Record<string, number>;
  };
  owners: Array<{
    pluginId: string;
    storageVersion: number;
    usage: PluginUsage;
    limitBytes: number;
    native: boolean;
    installed?: boolean;
  }>;
  nativeBuiltins: string[];
}

export interface PluginRestorePreview {
  id: string;
  version?: string;
  source?: string;
  storageVersion: number;
  targetStorageVersion: number;
  downgrade: boolean;
  installed: boolean;
  enabledIntent: boolean;
  hasStorage: boolean;
  fileCount: number;
  assetRefCount: number;
  mergeSupported: boolean;
  mergeSupportedVersion?: number;
  defaultAction: string;
  recordAudit?: string[];
}

export interface PluginRestoreResult {
  applied: string[];
  skipped: string[];
}

export class PluginRequestError extends Error {
  constructor(
    readonly status: number,
    message: string,
  ) {
    super(message);
  }
}

function selectedInstanceId(): string {
  const id = instanceState.selected?.id;
  if (!id) throw new Error('请先选择实例');
  return id;
}

function pluginList<T>(result: unknown): T[] {
  const plugins = (result as { plugins?: unknown } | null)?.plugins;
  if (!Array.isArray(plugins)) throw new Error('无法读取插件列表');
  return plugins as T[];
}

function listInit(body?: unknown): RequestInit {
  if (!body) return {};
  return {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  };
}

async function pluginRequest<T>(
  signal: AbortSignal,
  path: string,
  init: RequestInit = {},
  action?: string,
): Promise<T> {
  signal.throwIfAborted();
  const id = selectedInstanceId();
  const response = await controlPlaneFetch(
    `/api/instances/${encodeURIComponent(id)}${path}`,
    {
      ...init,
      signal,
      cache: 'no-store',
    },
  );
  const result = await response.json().catch(() => null);
  signal.throwIfAborted();
  if (!response.ok) {
    const message =
      action === 'reload' && result?.state === 'reloaded'
        ? '热重载已完成，但宿主未能返回最新状态。请勿重复提交。'
        : result?.error || `HTTP ${response.status}`;
    throw new PluginRequestError(response.status, message);
  }
  return result as T;
}

export function createNativePluginsAPI(lifecycle: AbortSignal) {
  const signal = AbortSignal.any([instanceState.signal, lifecycle]);
  async function request(body?: {
    id: string;
    action: 'enable' | 'disable';
  }): Promise<NativePlugin[]> {
    return pluginList<NativePlugin>(
      await pluginRequest<unknown>(signal, '/plugins/native', listInit(body)),
    );
  }
  return {
    signal,
    list: () => request(),
    change: (id: string, action: 'enable' | 'disable') =>
      request({ id, action }),
  };
}

export function createPluginsAPI(lifecycle: AbortSignal) {
  const signal = AbortSignal.any([instanceState.signal, lifecycle]);

  async function request(
    body?: PluginChange & Pick<Plugin, 'id' | 'revision'>,
  ): Promise<Plugin[]> {
    return pluginList<Plugin>(
      await pluginRequest<unknown>(
        signal,
        '/plugins',
        listInit(body),
        body?.action,
      ),
    );
  }

  return {
    signal,
    list: () => request(),
    change: ({ id, revision }: Plugin, change: PluginChange) =>
      request({ id, revision, ...change }),
    overview: () => pluginRequest<PluginDataOverview>(signal, '/plugins/data'),
    saveQuota: (change: {
      instanceBytes?: number;
      pluginId?: string;
      limitBytes?: number;
    }) =>
      pluginRequest<PluginDataOverview>(signal, '/plugins/quota', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(change),
      }),
    purge: (pluginId: string) =>
      pluginRequest<PluginDataOverview>(signal, '/plugins/purge', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ id: pluginId, confirm: true }),
      }),
    previewRestore: (file: Blob) =>
      pluginRequest<{ plugins: PluginRestorePreview[] }>(
        signal,
        '/plugins/restore?dry_run=true',
        { method: 'POST', body: file },
      ),
    restore: (
      file: Blob,
      choices: Record<string, 'overwrite' | 'skip' | 'merge'>,
    ) => {
      const query = new URLSearchParams();
      for (const [id, choice] of Object.entries(choices))
        query.append('choice', `${id}=${choice}`);
      const suffix = query.toString() ? `?${query.toString()}` : '';
      return pluginRequest<PluginRestoreResult>(
        signal,
        `/plugins/restore${suffix}`,
        { method: 'POST', body: file },
      );
    },
  };
}
