import {
  createScheduledTasksAPI,
  StaleScheduledTaskError,
  type ScheduledTask,
} from '../api/scheduled-tasks';
import { confirmDialog } from '../components/confirm';
import { icon } from '../components/icons';
import { mountInstanceRequired } from '../components/instance-required';
import { toast } from '../components/toast';
import { instanceState } from '../instance-state';
import { escapeHtml } from '../utils/formatters';
import { formatScheduledTime } from '../utils/scheduled-time';
import {
  openScheduledTaskEditor,
  openScheduledTaskPreview,
  openScheduledTaskRuns,
  scheduledRunBadge,
  scheduledTaskDraftOf,
  taskError,
} from './scheduled-task-dialogs';

const text = escapeHtml;

function renderTask(task: ScheduledTask): string {
  const agent = task.kind === 'agent';
  const recurring = Boolean(task.cron);
  const timestamp = (value: string) =>
    `<time datetime="${text(value)}">${text(formatScheduledTime(value, task.timezone))}</time>`;
  const target = `${['qq', 'onebot'].includes(task.platform) ? 'QQ' : task.platform} · ${task.message_type === 'group' ? '群聊' : '私聊'} ${task.target_id}`;
  return `<article class="card p-4 sm:p-5 grid gap-3">
    <div class="flex items-start justify-between gap-3 flex-wrap">
      <div class="flex items-start gap-3 min-w-0">
        <div class="flex size-9 shrink-0 items-center justify-center rounded-md bg-muted text-primary" aria-hidden="true">
          ${icon(agent ? 'bot' : 'message_square', 'size-4')}
        </div>
        <div class="min-w-0">
          <h2 class="font-semibold wrap-anywhere">${text(task.name)}</h2>
          <div class="mt-1 flex items-center gap-1.5 flex-wrap">
            <span class="badge badge-outline">${agent ? '独立 Agent' : '固定消息'}</span>
            <span class="badge ${task.enabled ? 'badge-success' : 'badge-outline'}">${task.enabled ? '已启用' : '已停用'}</span>
          </div>
        </div>
      </div>
      <div class="flex flex-wrap items-center gap-1">
        <button type="button" class="btn btn-ghost btn-sm" data-action="runs">执行记录</button>
        ${agent ? '<button type="button" class="btn btn-ghost btn-sm" data-action="preview">预览 Agent</button>' : ''}
        <button type="button" class="btn btn-outline btn-sm" data-action="edit">编辑</button>
        <button type="button" class="btn btn-ghost btn-icon-sm text-destructive" data-action="delete" title="删除任务" aria-label="删除 ${text(task.name)}">${icon('delete', 'size-4')}</button>
      </div>
    </div>
    <dl class="grid gap-3 border-t border-border pt-3 text-sm sm:grid-cols-3">
      <div class="min-w-0">
        <dt class="mb-1 text-xs text-muted">执行计划 · ${recurring ? 'Cron 周期' : '单次'}</dt>
        <dd class="font-mono wrap-anywhere">${recurring ? text(task.cron!) : task.run_at ? timestamp(task.run_at) : '—'}</dd>
        <dd class="mt-0.5 text-xs text-muted wrap-anywhere">${text(task.timezone)}</dd>
      </div>
      <div class="min-w-0">
        <dt class="mb-1 text-xs text-muted">投递目标</dt>
        <dd class="wrap-anywhere">${text(target)}</dd>
        ${task.adapter_id ? `<dd class="mt-0.5 text-xs text-muted wrap-anywhere">适配器：${text(task.adapter_id)}</dd>` : ''}
      </div>
      <div class="min-w-0">
        <dt class="mb-1 text-xs text-muted">下次执行</dt>
        <dd class="wrap-anywhere">${task.enabled && task.next_run_at ? timestamp(task.next_run_at) : '—'}</dd>
      </div>
    </dl>
    <div class="flex flex-wrap items-center justify-between gap-2">
      <button type="button" class="btn btn-outline btn-sm" data-action="toggle">${task.enabled ? '停用' : '启用'}任务</button>
      ${
        task.last_run_status ||
        task.last_scheduled_at ||
        (task.consecutive_failures ?? 0) > 0
          ? `<div class="flex flex-wrap items-center gap-2 text-xs text-muted">
        ${
          task.last_run_status || task.last_scheduled_at
            ? `<span>最近执行</span>
          ${task.last_scheduled_at ? timestamp(task.last_scheduled_at) : ''}
          ${task.last_run_status ? scheduledRunBadge(task.last_run_status) : ''}`
            : ''
        }
        ${(task.consecutive_failures ?? 0) > 0 ? `<span class="badge badge-warning">连续失败 ${text(String(task.consecutive_failures))} 次</span>` : ''}
      </div>`
          : ''
      }
    </div>
  </article>`;
}

export function mountScheduledTasksPage(
  container: HTMLElement,
  api = createScheduledTasksAPI(),
): () => void {
  const lifecycle = new AbortController();
  const signal = AbortSignal.any([lifecycle.signal, instanceState.signal]);
  const instance = instanceState.selected;
  if (!instance) {
    container.innerHTML = '<div class="page-container"></div>';
    mountInstanceRequired(container.firstElementChild as HTMLElement);
    return () => lifecycle.abort();
  }

  container.innerHTML = `<div class="page-container fade-in">
    <header class="flex flex-wrap items-center justify-between gap-3 pb-1">
      <div>
        <h1 class="page-title">定时任务</h1>
        <p class="mt-1 text-sm text-muted wrap-anywhere">在当前实例安排固定消息或独立 Agent 运行，无需等待会话消息。</p>
        <p class="mt-1 text-xs text-muted wrap-anywhere">当前实例：${text(instance.name)}</p>
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <button type="button" class="btn btn-outline btn-sm" id="scheduled-refresh">${icon('refresh', 'size-4')}刷新</button>
        <button type="button" class="btn btn-primary btn-sm" id="scheduled-create" disabled>${icon('add', 'size-4')}新建任务</button>
      </div>
    </header>
    <p id="scheduled-list-status" class="text-sm text-muted" role="status"></p>
    <div id="scheduled-list" class="grid gap-3"></div>
  </div>`;

  const list = container.querySelector<HTMLElement>('#scheduled-list')!;
  const status = container.querySelector<HTMLElement>(
    '#scheduled-list-status',
  )!;
  const refresh =
    container.querySelector<HTMLButtonElement>('#scheduled-refresh')!;
  const create =
    container.querySelector<HTMLButtonElement>('#scheduled-create')!;
  let tasks: ScheduledTask[] = [];
  let loaded = false;
  let busy = false;
  function syncControls() {
    refresh.disabled = busy;
    create.disabled = busy || !loaded;
    list.querySelectorAll<HTMLButtonElement>('button').forEach((button) => {
      button.disabled = busy || !loaded;
    });
  }
  function markStale(error: StaleScheduledTaskError) {
    loaded = false;
    status.hidden = false;
    status.classList.add('text-destructive');
    status.textContent = error.message;
    syncControls();
  }
  async function load() {
    status.hidden = false;
    status.classList.remove('text-destructive');
    status.textContent = '正在加载定时任务…';
    try {
      tasks = await api.list(signal);
      if (signal.aborted) return;
      loaded = true;
      status.hidden = true;
      list.innerHTML = tasks.length
        ? tasks
            .map(
              (task, index) =>
                `<div data-task-index="${index}">${renderTask(task)}</div>`,
            )
            .join('')
        : `<article class="card grid justify-items-center gap-2 px-5 py-10 text-center">
          <div class="mb-1 flex size-11 items-center justify-center rounded-full bg-muted text-muted" aria-hidden="true">${icon('calendar', 'size-5')}</div>
          <h2 class="font-semibold">还没有定时任务</h2>
          <p class="text-sm text-muted">新建单次或周期任务，按计划投递到群聊或私聊。</p>
        </article>`;
    } catch (error) {
      if (signal.aborted) return;
      status.classList.add('text-destructive');
      status.textContent = `无法加载定时任务：${taskError(error)}`;
    }
  }
  async function perform(action: () => Promise<void>) {
    if (busy || signal.aborted) return;
    busy = true;
    syncControls();
    try {
      await action();
    } catch (error) {
      if (signal.aborted) return;
      if (error instanceof StaleScheduledTaskError) markStale(error);
      else toast.error(taskError(error));
    } finally {
      busy = false;
      if (!signal.aborted) syncControls();
    }
  }
  const reload = () => perform(load);
  const edit = (task?: ScheduledTask) =>
    openScheduledTaskEditor(
      api,
      signal,
      task,
      () => {
        toast.success(task ? '任务已更新' : '任务已创建');
        void reload();
      },
      markStale,
      () => void reload(),
    );
  refresh.addEventListener('click', () => void reload(), { signal });
  create.addEventListener('click', () => edit(), { signal });
  list.addEventListener(
    'click',
    (event) => {
      const button = (event.target as Element).closest<HTMLButtonElement>(
        'button[data-action]',
      );
      const row = button?.closest<HTMLElement>('[data-task-index]');
      const task = tasks[Number(row?.dataset.taskIndex)];
      if (!button || !task || busy || !loaded || signal.aborted) return;
      switch (button.dataset.action) {
        case 'edit':
          edit(task);
          break;
        case 'runs':
          openScheduledTaskRuns(api, signal, task);
          break;
        case 'preview':
          openScheduledTaskPreview(api, signal, task);
          break;
        case 'toggle':
          void perform(async () => {
            await api.update(
              task.id,
              { ...scheduledTaskDraftOf(task), enabled: !task.enabled },
              signal,
            );
            if (signal.aborted) return;
            toast.success(task.enabled ? '任务已停用' : '任务已启用');
            await load();
          });
          break;
        case 'delete':
          void perform(async () => {
            const confirmed = await confirmDialog({
              title: '删除定时任务？',
              message: `删除「${task.name}」后将停止后续调度，且无法撤销。`,
              confirmLabel: '删除任务',
              destructive: true,
              signal,
            });
            if (!confirmed || signal.aborted) return;
            await api.delete(task.id, task.revision, signal);
            if (signal.aborted) return;
            toast.success('任务已删除');
            await load();
          });
          break;
      }
    },
    { signal },
  );
  void reload();
  return () => lifecycle.abort();
}
