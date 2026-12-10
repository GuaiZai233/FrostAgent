import { controlPlaneFetch } from './control-auth';
import { instanceState } from '../instance-state';

export interface ScheduledTaskDraft {
  name: string;
  enabled: boolean;
  kind: 'message' | 'agent';
  cron?: string;
  run_at?: string;
  timezone: string;
  platform: string;
  adapter_id?: string;
  message_type: 'group' | 'private';
  target_id: string;
  content: string;
  tools?: string[];
}

export interface ScheduledTaskUpdate extends ScheduledTaskDraft {
  revision: number;
}

export interface ScheduledTask extends ScheduledTaskUpdate {
  id: string;
  next_run_at?: string;
  created_at?: string;
  updated_at?: string;
  last_run_status?: ScheduledTaskRun['status'];
  last_scheduled_at?: string;
  consecutive_failures?: number;
}

export interface ScheduledTaskRun {
  id: string;
  scheduled_at: string;
  started_at?: string;
  finished_at?: string;
  status:
    | 'running'
    | 'sending'
    | 'delivered'
    | 'silent'
    | 'failed'
    | 'missed'
    | 'unknown'
    | 'canceled';
  output?: string;
  error?: string;
  model?: string;
  usage?: number;
}

export interface ScheduledTaskTool {
  id: string;
  label: string;
}

export interface ScheduledTaskPreview {
  output: string;
  silent: boolean;
  usage?: number;
}

export class StaleScheduledTaskError extends Error {
  constructor() {
    super('任务已变化，请刷新任务列表并核对最新配置后再修改。');
    this.name = 'StaleScheduledTaskError';
  }
}

export function createScheduledTasksAPI() {
  const instanceID = instanceState.selected?.id;
  const selectionSignal = instanceState.signal;

  async function request<T>(
    path: string,
    method: string,
    signal?: AbortSignal,
    draft?: ScheduledTaskDraft,
  ): Promise<T> {
    if (!instanceID) throw new Error('请先选择实例');
    const requestSignal = signal
      ? AbortSignal.any([signal, selectionSignal])
      : selectionSignal;
    requestSignal.throwIfAborted();
    const headers = new Headers({ Accept: 'application/json' });
    if (draft) headers.set('Content-Type', 'application/json');
    const response = await controlPlaneFetch(
      `/instances/${encodeURIComponent(instanceID)}/api/v1/scheduled-tasks${path}`,
      {
        method,
        headers,
        signal: requestSignal,
        body: draft ? JSON.stringify(draft) : undefined,
      },
    );
    if (!response.ok) {
      const problem = await response.json().catch(() => null);
      if (
        response.status === 409 &&
        problem?.code === 'task_conflict' &&
        (method === 'PUT' || method === 'DELETE')
      )
        throw new StaleScheduledTaskError();
      const message = typeof problem?.error === 'string' ? problem.error : '';
      throw new Error(message || `HTTP ${response.status}`);
    }
    return (method === 'DELETE' ? undefined : await response.json()) as T;
  }

  const item = (id: string) => `/${encodeURIComponent(id)}`;
  return {
    list: (signal?: AbortSignal) => request<ScheduledTask[]>('', 'GET', signal),
    create: (draft: ScheduledTaskDraft, signal?: AbortSignal) =>
      request<ScheduledTask>('', 'POST', signal, draft),
    update: (id: string, draft: ScheduledTaskUpdate, signal?: AbortSignal) =>
      request<ScheduledTask>(item(id), 'PUT', signal, draft),
    delete: (id: string, revision: number, signal?: AbortSignal) =>
      request<void>(
        `${item(id)}?${new URLSearchParams({ revision: String(revision) })}`,
        'DELETE',
        signal,
      ),
    runs: (id: string, signal?: AbortSignal, before?: string) =>
      request<ScheduledTaskRun[]>(
        `${item(id)}/runs${before ? `?${new URLSearchParams({ before })}` : ''}`,
        'GET',
        signal,
      ),
    preview: (id: string, signal?: AbortSignal) =>
      request<ScheduledTaskPreview>(`${item(id)}/preview`, 'POST', signal),
    tools: (signal?: AbortSignal) =>
      request<ScheduledTaskTool[]>('/tools', 'GET', signal),
    times: (cron: string, timezone: string, signal?: AbortSignal) =>
      request<string[]>(
        `/times?${new URLSearchParams({ cron, timezone })}`,
        'GET',
        signal,
      ),
    resend: (id: string, runID: string, signal?: AbortSignal) =>
      request<ScheduledTaskRun>(
        `${item(id)}/runs${item(runID)}/resend`,
        'POST',
        signal,
      ),
  };
}

export type ScheduledTasksAPI = ReturnType<typeof createScheduledTasksAPI>;
