import {
  StaleScheduledTaskError,
  type ScheduledTask,
  type ScheduledTaskDraft,
  type ScheduledTaskRun,
  type ScheduledTaskTool,
  type ScheduledTasksAPI,
  type ScheduledTaskUpdate,
} from '../api/scheduled-tasks';
import { confirmDialog } from '../components/confirm';
import { openDialog, type DialogOptions } from '../components/dialog';
import { toast } from '../components/toast';
import { escapeHtml } from '../utils/formatters';
import {
  formatScheduledTime,
  scheduledDateTimeInput,
  scheduledOneOffInstant,
  validateScheduledTimezone,
} from '../utils/scheduled-time';

const text = escapeHtml;
const closeButton =
  '<button type="button" class="btn btn-outline btn-sm" data-close>关闭</button>';
const outputBlock = (value: string) =>
  `<pre class="rounded-md border border-border bg-muted/40 p-3 text-sm whitespace-pre-wrap wrap-anywhere"><code>${text(value)}</code></pre>`;

export function taskError(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

export function scheduledTaskDraftOf(task: ScheduledTask): ScheduledTaskUpdate {
  const {
    revision,
    name,
    enabled,
    kind,
    cron,
    run_at,
    timezone,
    platform,
    adapter_id,
    message_type,
    target_id,
    content,
    tools,
  } = task;
  return {
    revision,
    name,
    enabled,
    kind,
    cron,
    run_at,
    timezone,
    platform,
    adapter_id,
    message_type,
    target_id,
    content,
    tools,
  };
}

type TaskDialogOptions = Omit<DialogOptions, 'onMount' | 'onClose'> & {
  mount: (
    dialog: HTMLDialogElement,
    close: () => void,
    signal: AbortSignal,
  ) => void;
};

function openTaskDialog(
  parent: AbortSignal,
  { mount, ...options }: TaskDialogOptions,
): void {
  if (parent.aborted) return;
  const controller = new AbortController();
  void openDialog({
    ...options,
    onMount(dialog, close) {
      dialog.classList.add('scheduled-task-dialog');
      dialog.setAttribute('aria-label', options.title);
      parent.addEventListener('abort', () => close(), {
        signal: controller.signal,
      });
      dialog
        .querySelector('[data-close]')
        ?.addEventListener('click', () => close());
      mount(dialog, close, controller.signal);
    },
    onClose() {
      controller.abort();
    },
  });
}

function cronSchedule(
  cron: string,
  timezone: string,
): { cron: string; timezone: string } {
  validateScheduledTimezone(timezone);
  if (cron.split(/\s+/).length !== 5)
    throw new Error('请输入五段 Cron 表达式（分 时 日 月 周）。');
  return { cron, timezone };
}

export function openScheduledTaskEditor(
  api: ScheduledTasksAPI,
  parent: AbortSignal,
  task: ScheduledTask | undefined,
  onSaved: () => void,
  onStale: (error: StaleScheduledTaskError) => void,
  onRefresh: () => void,
): void {
  let saving = false;
  let stale = false;
  openTaskDialog(parent, {
    title: task ? '编辑定时任务' : '新建定时任务',
    description: '选择何时执行、执行内容和投递目标。修改仅在保存后生效。',
    maxWidth: '46rem',
    canDismiss: () => !saving,
    bodyHtml: `
      <form id="scheduled-task-form" class="grid gap-5">
        <fieldset id="scheduled-task-fields" class="grid gap-5 min-w-0">
          <section class="grid gap-3 rounded-lg border border-border p-4" aria-labelledby="task-basics-title">
            <h3 id="task-basics-title" class="text-sm font-semibold">任务设置</h3>
            <div class="grid gap-3 sm:grid-cols-2">
              <label class="grid gap-1 text-sm">任务名称
                <input id="task-name" class="input w-full" placeholder="例如：工作日早报" required>
              </label>
              <label class="grid gap-1 text-sm">任务类型
                <select id="task-kind" class="input w-full">
                  <option value="message">固定消息</option>
                  <option value="agent">独立 Agent</option>
                </select>
              </label>
            </div>
            <label class="flex items-center gap-2 text-sm">
              <input id="task-enabled" type="checkbox" class="checkbox"> 启用此任务
            </label>
          </section>
          <section class="grid gap-3 rounded-lg border border-border p-4" aria-labelledby="task-schedule-title">
            <h3 id="task-schedule-title" class="text-sm font-semibold">执行计划</h3>
            <div class="grid gap-3 sm:grid-cols-2">
              <label class="grid gap-1 text-sm">调度方式
                <select id="task-schedule" class="input w-full"><option value="once">单次</option><option value="cron">Cron 周期</option></select>
              </label>
              <label class="grid gap-1 text-sm">IANA 时区
                <input id="task-timezone" class="input w-full font-mono" placeholder="Asia/Shanghai" spellcheck="false" required>
              </label>
            </div>
            <div id="task-once-fields">
              <label class="grid gap-1 text-sm">执行时间
                <input id="task-run-at" type="datetime-local" class="input w-full" step="1">
              </label>
              <p class="mt-1 text-xs text-muted">按上方任务时区填写，不使用浏览器的本地时区。</p>
            </div>
            <div id="task-cron-fields" hidden>
              <label class="grid gap-1 text-sm">Cron 表达式
                <input id="task-cron" class="input w-full font-mono" placeholder="0 9 * * 1-5" spellcheck="false">
              </label>
              <p class="mt-1 text-xs text-muted">五段：分、时、日、月、周。示例为工作日 09:00。</p>
              <button type="button" id="task-verify-cron" class="btn btn-outline btn-sm mt-3">预览未来 3 次执行</button>
              <div id="task-cron-result" class="mt-2 text-sm" role="status"></div>
            </div>
          </section>
          <section class="grid gap-3 rounded-lg border border-border p-4" aria-labelledby="task-target-title">
            <h3 id="task-target-title" class="text-sm font-semibold">投递目标</h3>
            <div class="grid gap-3 sm:grid-cols-2">
              <label class="grid gap-1 text-sm">平台
                <input id="task-platform" class="input w-full" readonly>
              </label>
              <label class="grid gap-1 text-sm">适配器
                <select id="task-adapter" class="input w-full">
                  <option value="">自动选择</option>
                  <option value="onebot">OneBot (onebot)</option>
                </select>
              </label>
              <label class="grid gap-1 text-sm">会话类型
                <select id="task-message-type" class="input w-full"><option value="group">群聊</option><option value="private">私聊</option></select>
              </label>
              <label class="grid gap-1 text-sm"><span id="task-target-label">群号</span>
                <input id="task-target" class="input w-full font-mono" inputmode="numeric" spellcheck="false" required>
              </label>
            </div>
          </section>
          <section class="grid gap-3 rounded-lg border border-border p-4">
            <label class="grid gap-1 text-sm"><span id="task-content-label" class="font-semibold">消息内容</span>
              <textarea id="task-content" class="textarea w-full min-h-28" rows="5" aria-describedby="task-content-hint" required></textarea>
            </label>
            <p id="task-content-hint" class="text-xs text-muted"></p>
            <div id="task-tool-fields" hidden>
              <h3 class="text-sm font-semibold">允许使用的工具</h3>
              <p class="mt-1 text-xs text-muted">仅列出声明只读的 MCP 工具。请只授权你信任的工具；不选则只允许 Agent 正常回复或静默。</p>
              <p id="task-tool-status" class="mt-2 text-xs text-muted" role="status"></p>
              <div id="task-tools" class="mt-2 grid gap-2 sm:grid-cols-2"></div>
              <button type="button" id="task-retry-tools" class="btn btn-outline btn-sm mt-2" hidden>重新加载工具</button>
            </div>
          </section>
        </fieldset>
        <p id="task-form-error" class="text-sm text-destructive wrap-anywhere" role="alert" hidden></p>
      </form>`,
    footerHtml: `
      <button type="button" id="task-cancel" class="btn btn-outline btn-sm" data-close>取消</button>
      <button type="submit" id="task-save" form="scheduled-task-form" class="btn btn-primary btn-sm">保存任务</button>
      <button type="button" id="task-refresh-list" class="btn btn-primary btn-sm" hidden>刷新任务列表</button>`,
    mount(dialog, close, signal) {
      const el = <T extends HTMLElement>(id: string) =>
        dialog.querySelector<T>(`#${id}`)!;
      const name = el<HTMLInputElement>('task-name');
      const kind = el<HTMLSelectElement>('task-kind');
      const enabled = el<HTMLInputElement>('task-enabled');
      const schedule = el<HTMLSelectElement>('task-schedule');
      const timezone = el<HTMLInputElement>('task-timezone');
      const cron = el<HTMLInputElement>('task-cron');
      const runAt = el<HTMLInputElement>('task-run-at');
      const platform = el<HTMLInputElement>('task-platform');
      const adapter = el<HTMLSelectElement>('task-adapter');
      const messageType = el<HTMLSelectElement>('task-message-type');
      const target = el<HTMLInputElement>('task-target');
      const content = el<HTMLTextAreaElement>('task-content');
      const cronResult = el('task-cron-result');
      const verify = el<HTMLButtonElement>('task-verify-cron');
      const retryTools = el<HTMLButtonElement>('task-retry-tools');
      const formError = el('task-form-error');
      const save = el<HTMLButtonElement>('task-save');
      const refreshList = el<HTMLButtonElement>('task-refresh-list');
      refreshList.addEventListener('click', () => {
        if (!stale || signal.aborted) return;
        close();
        onRefresh();
      });

      name.value = task?.name ?? '';
      kind.value = task?.kind ?? 'message';
      enabled.checked = task?.enabled ?? true;
      schedule.value = task?.cron ? 'cron' : 'once';
      timezone.value =
        task?.timezone ||
        Intl.DateTimeFormat().resolvedOptions().timeZone ||
        'UTC';
      cron.value = task?.cron ?? '';
      if (task?.run_at && !task.cron) {
        try {
          runAt.value = scheduledDateTimeInput(task.run_at, timezone.value);
        } catch {
          formError.textContent =
            '浏览器无法显示保存的本地时间。请检查时区并重新填写执行时间。';
          formError.hidden = false;
        }
      }
      const originalLocalTime = runAt.value;
      platform.value = task?.platform ?? 'qq';
      adapter.value = task ? (task.adapter_id ?? '') : 'onebot';
      messageType.value = task?.message_type ?? 'group';
      target.value = task?.target_id ?? '';
      content.value = task?.content ?? '';

      let toolOptions: ScheduledTaskTool[] | undefined;
      let loadingTools = false;
      let cronRequest: AbortController | undefined;
      const selectedTools = new Set(task?.tools);
      function renderTools() {
        const options = new Map(
          toolOptions?.map(({ id, label }) => [id, label]),
        );
        for (const id of selectedTools) {
          if (!options.has(id))
            options.set(id, toolOptions ? `${id}（当前不可选）` : id);
        }
        el('task-tools').innerHTML = Array.from(
          options,
          ([id, label]) => `
          <label class="flex items-start gap-2 text-sm wrap-anywhere">
            <input type="checkbox" class="checkbox" value="${text(id)}" ${selectedTools.has(id) ? 'checked' : ''}>${text(label)}
          </label>`,
        ).join('');
      }
      async function loadTools() {
        if (loadingTools || toolOptions || signal.aborted) return;
        loadingTools = true;
        retryTools.hidden = true;
        const status = el('task-tool-status');
        status.textContent = '正在加载工具…';
        try {
          toolOptions = await api.tools(signal);
          if (signal.aborted) return;
          status.textContent = toolOptions.length ? '' : '当前没有可用工具。';
          renderTools();
        } catch (error) {
          if (signal.aborted) return;
          status.textContent = `无法加载工具：${taskError(error)}`;
          retryTools.hidden = false;
        } finally {
          loadingTools = false;
        }
      }
      function syncFields() {
        const once = schedule.value === 'once';
        const agent = kind.value === 'agent';
        el('task-once-fields').hidden = !once;
        el('task-cron-fields').hidden = once;
        runAt.required = once;
        runAt.disabled = !once;
        cron.required = !once;
        cron.disabled = once;
        el('task-target-label').textContent =
          messageType.value === 'group' ? '群号' : '用户 ID';
        el('task-content-label').textContent = agent
          ? 'Agent 指令'
          : '消息内容';
        el('task-content-hint').textContent = agent
          ? '独立运行，不读取目标会话历史。可在保存后预览输出，不投递消息。'
          : '按填写的内容发送，不调用 Agent。';
        el('task-tool-fields').hidden = !agent;
        if (agent) void loadTools();
      }
      function invalidateCronPreview() {
        cronRequest?.abort();
        cronRequest = undefined;
        cronResult.textContent = '';
        verify.disabled = false;
      }

      renderTools();
      syncFields();
      kind.addEventListener('change', syncFields);
      messageType.addEventListener('change', syncFields);
      schedule.addEventListener('change', () => {
        invalidateCronPreview();
        syncFields();
      });
      timezone.addEventListener('input', invalidateCronPreview);
      cron.addEventListener('input', invalidateCronPreview);
      retryTools.addEventListener('click', () => void loadTools());
      el('task-tools').addEventListener('change', (event) => {
        const checkbox = event.target as HTMLInputElement;
        if (checkbox.checked) selectedTools.add(checkbox.value);
        else selectedTools.delete(checkbox.value);
      });
      verify.addEventListener('click', async () => {
        const current = new AbortController();
        cronRequest = current;
        const requestSignal = AbortSignal.any([signal, current.signal]);
        verify.disabled = true;
        cronResult.textContent = '正在计算…';
        cronResult.classList.remove('text-destructive');
        try {
          const fields = cronSchedule(cron.value.trim(), timezone.value.trim());
          const times = await api.times(
            fields.cron,
            fields.timezone,
            requestSignal,
          );
          if (requestSignal.aborted) return;
          cronResult.innerHTML = `<p class="text-xs text-muted">${text(fields.timezone)}</p><ol class="list-decimal ps-5 font-mono">${times.map((time) => `<li><time datetime="${text(time)}">${text(formatScheduledTime(time, fields.timezone))}</time></li>`).join('')}</ol>`;
        } catch (error) {
          if (requestSignal.aborted) return;
          cronResult.classList.add('text-destructive');
          cronResult.textContent = taskError(error);
        } finally {
          if (cronRequest === current) verify.disabled = false;
        }
      });
      el<HTMLFormElement>('scheduled-task-form').addEventListener(
        'submit',
        async (event) => {
          event.preventDefault();
          if (saving || stale || signal.aborted) return;
          const fields = el<HTMLFieldSetElement>('scheduled-task-fields');
          const cancel = el<HTMLButtonElement>('task-cancel');
          formError.hidden = true;
          try {
            const zone = timezone.value.trim();
            const agent = kind.value === 'agent';
            if (
              !name.value.trim() ||
              !target.value.trim() ||
              !content.value.trim()
            )
              throw new Error('请填写任务名称、目标和内容。');
            const scheduleFields =
              schedule.value === 'cron'
                ? cronSchedule(cron.value.trim(), zone)
                : {
                    timezone: zone,
                    // Preserve the stored instant when editing other fields, even during a DST fold.
                    run_at:
                      task?.run_at &&
                      originalLocalTime &&
                      zone === task.timezone &&
                      runAt.value === originalLocalTime
                        ? task.run_at
                        : scheduledOneOffInstant(runAt.value, zone),
                  };
            const draft: ScheduledTaskDraft = {
              ...scheduleFields,
              name: name.value.trim(),
              enabled: enabled.checked,
              kind: agent ? 'agent' : 'message',
              platform: platform.value,
              adapter_id: adapter.value.trim() || undefined,
              message_type: messageType.value === 'group' ? 'group' : 'private',
              target_id: target.value.trim(),
              content: content.value,
              tools: agent ? Array.from(selectedTools) : undefined,
            };
            saving = fields.disabled = save.disabled = cancel.disabled = true;
            save.textContent = '保存中…';
            if (task)
              await api.update(
                task.id,
                { ...draft, revision: task.revision },
                signal,
              );
            else await api.create(draft, signal);
            if (signal.aborted) return;
            close();
            onSaved();
          } catch (error) {
            if (!signal.aborted) {
              if (error instanceof StaleScheduledTaskError) {
                stale = true;
                save.hidden = true;
                refreshList.hidden = false;
                onStale(error);
              }
              formError.textContent = stale
                ? `${taskError(error)} 刷新会关闭编辑器，未保存的内容不会保留。`
                : taskError(error);
              formError.hidden = false;
              formError.scrollIntoView?.({ block: 'nearest' });
            }
          } finally {
            saving = fields.disabled = cancel.disabled = false;
            save.disabled = stale;
            save.textContent = '保存任务';
          }
        },
      );
    },
  });
}

const runStatuses = {
  running: ['运行中', 'badge-outline'],
  sending: ['投递中', 'badge-outline'],
  delivered: ['已投递', 'badge-success'],
  silent: ['静默', 'badge-outline'],
  failed: ['失败', 'badge-destructive'],
  missed: ['错过', 'badge-warning'],
  unknown: ['投递结果未知', 'badge-warning'],
  canceled: ['已取消', 'badge-outline'],
} satisfies Record<ScheduledTaskRun['status'], [string, string]>;

export function scheduledRunBadge(status: ScheduledTaskRun['status']): string {
  const [label, tone] = runStatuses[status] ?? ['未知状态', 'badge-outline'];
  return `<span class="badge ${tone}">${label}</span>`;
}

// Keep in sync with the backend's maxRunsPerPage.
const runHistoryPageSize = 100;

export function openScheduledTaskRuns(
  api: ScheduledTasksAPI,
  parent: AbortSignal,
  task: ScheduledTask,
): void {
  openTaskDialog(parent, {
    title: `执行记录 · ${task.name}`,
    description: `时间均以 ${task.timezone} 显示。展开记录可查看输出、错误和投递状态。`,
    maxWidth: '46rem',
    bodyHtml:
      '<p id="task-runs-status" class="mb-2 text-sm text-muted" role="status"></p><div id="task-runs-list" class="grid gap-2"></div>',
    footerHtml: `<button type="button" id="task-runs-older" class="btn btn-outline btn-sm" hidden>加载更早记录</button><button type="button" id="task-runs-refresh" class="btn btn-outline btn-sm">刷新记录</button>${closeButton}`,
    mount(dialog, _close, signal) {
      const list = dialog.querySelector<HTMLElement>('#task-runs-list')!;
      const status = dialog.querySelector<HTMLElement>('#task-runs-status')!;
      const refresh =
        dialog.querySelector<HTMLButtonElement>('#task-runs-refresh')!;
      const older =
        dialog.querySelector<HTMLButtonElement>('#task-runs-older')!;
      let runs: ScheduledTaskRun[] = [];
      let before: string | undefined;
      let busy = false;
      const time = (value: string) =>
        `<time datetime="${text(value)}">${text(formatScheduledTime(value, task.timezone))}</time>`;
      const canResend = (run: ScheduledTaskRun) =>
        task.enabled &&
        (run.status === 'failed' || run.status === 'unknown') &&
        Boolean(run.output?.trim());
      function render() {
        const expanded = new Set(
          Array.from(
            list.querySelectorAll<HTMLDetailsElement>('details[open]'),
            (details) => details.dataset.run,
          ),
        );
        older.hidden = !before;
        list.innerHTML = runs
          .map((run) => {
            return `<details class="card p-3" data-run="${text(run.id)}" ${expanded.has(run.id) ? 'open' : ''}>
            <summary class="cursor-pointer text-sm">
              <span class="font-mono me-2">${time(run.scheduled_at)}</span>
              ${scheduledRunBadge(run.status)}
            </summary>
            <div class="mt-3 grid gap-2">
              <div class="flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted wrap-anywhere">
                ${run.started_at ? `<span>开始：${time(run.started_at)}</span>` : ''}
                ${run.finished_at ? `<span>结束：${time(run.finished_at)}</span>` : ''}
                ${run.model ? `<span>模型：${text(run.model)}</span>` : ''}
                ${run.usage !== undefined ? `<span>Token：${text(String(run.usage))}</span>` : ''}
              </div>
              ${run.output ? outputBlock(run.output) : '<p class="text-xs text-muted">无输出</p>'}
              ${run.error ? `<p class="text-sm text-destructive whitespace-pre-wrap wrap-anywhere">${text(run.error)}</p>` : ''}
              ${canResend(run) ? `<div><button type="button" class="btn btn-outline btn-sm" data-resend="${text(run.id)}" ${busy ? 'disabled' : ''}>重新投递</button></div>` : ''}
            </div>
          </details>`;
          })
          .join('');
      }
      async function perform(
        action: () => Promise<void>,
        pending: string,
        fallback: string,
      ) {
        if (busy || signal.aborted) return;
        older.disabled = refresh.disabled = busy = true;
        list
          .querySelectorAll<HTMLButtonElement>('button[data-resend]')
          .forEach((button) => {
            button.disabled = true;
          });
        status.textContent = pending;
        status.classList.remove('text-destructive');
        try {
          await action();
          if (!signal.aborted)
            status.textContent = runs.length ? '' : '暂无执行记录。';
        } catch (error) {
          if (!signal.aborted) {
            status.classList.add('text-destructive');
            status.textContent = `${fallback}：${taskError(error)}`;
          }
        } finally {
          older.disabled = refresh.disabled = busy = false;
          if (!signal.aborted) render();
        }
      }
      const load = (cursor?: string) =>
        perform(
          async () => {
            const page = await api.runs(task.id, signal, cursor);
            if (signal.aborted) return;
            if (cursor) {
              const seen = new Set(runs.map((run) => run.id));
              runs = [...runs, ...page.filter((run) => !seen.has(run.id))];
            } else {
              runs = page;
            }
            // Server order is newest first. Pass the original timestamp unchanged
            // because the cursor can have more precision than a JavaScript Date.
            const oldest = page.at(-1)?.scheduled_at;
            before =
              page.length >= runHistoryPageSize && oldest !== cursor
                ? oldest
                : undefined;
          },
          cursor ? '正在加载更早记录…' : '正在加载记录…',
          '无法加载记录',
        );
      refresh.addEventListener('click', () => void load());
      older.addEventListener('click', () => {
        if (before) void load(before);
      });
      list.addEventListener('click', async (event) => {
        const button = (event.target as Element).closest<HTMLButtonElement>(
          'button[data-resend]',
        );
        const run = runs.find((item) => item.id === button?.dataset.resend);
        if (!button || !run || !canResend(run) || busy || signal.aborted)
          return;
        const confirmed = await confirmDialog({
          title: '重新投递这条输出？',
          message:
            '不会重新运行任务，将向原目标发送已保存的输出。如果上次实际已投递，对方可能收到重复消息。',
          confirmLabel: '重新投递',
          signal,
        });
        if (!confirmed) return;
        void perform(
          async () => {
            const result = await api.resend(task.id, run.id, signal);
            runs = runs.some((item) => item.id === result.id)
              ? runs.map((item) => (item.id === result.id ? result : item))
              : [result, ...runs];
            if (!signal.aborted && result.status === 'delivered')
              toast.success('已重新投递');
          },
          '正在重新投递…',
          '无法重新投递',
        );
      });
      void load();
    },
  });
}

export function openScheduledTaskPreview(
  api: ScheduledTasksAPI,
  parent: AbortSignal,
  task: ScheduledTask,
): void {
  if (task.kind !== 'agent') return;
  openTaskDialog(parent, {
    title: `Agent 预览 · ${task.name}`,
    description:
      '使用已保存的配置运行 Agent，可能消耗模型额度，不会向目标发送消息。',
    maxWidth: '40rem',
    bodyHtml:
      '<p id="task-preview-status" class="text-sm text-muted" role="status"></p><div id="task-preview-output" class="grid gap-2"></div>',
    footerHtml: `<button type="button" id="task-preview-run" class="btn btn-primary btn-sm">运行预览</button>${closeButton}`,
    mount(dialog, _close, signal) {
      const status = dialog.querySelector<HTMLElement>('#task-preview-status')!;
      const output = dialog.querySelector<HTMLElement>('#task-preview-output')!;
      const button =
        dialog.querySelector<HTMLButtonElement>('#task-preview-run')!;
      button.addEventListener('click', async () => {
        if (button.disabled || signal.aborted) return;
        button.disabled = true;
        status.textContent = '正在生成预览…';
        status.classList.remove('text-destructive');
        output.replaceChildren();
        try {
          const result = await api.preview(task.id, signal);
          if (signal.aborted) return;
          status.textContent = '';
          output.innerHTML = `${
            result.silent
              ? '<p class="text-sm text-muted">Agent 选择静默，本次不会产生投递内容。</p>'
              : outputBlock(result.output || '无输出')
          }
            ${result.usage !== undefined ? `<p class="text-xs text-muted">Token：${text(String(result.usage))}</p>` : ''}`;
        } catch (error) {
          if (!signal.aborted) {
            status.classList.add('text-destructive');
            status.textContent = `预览失败：${taskError(error)}`;
          }
        } finally {
          button.disabled = false;
        }
      });
    },
  });
}
