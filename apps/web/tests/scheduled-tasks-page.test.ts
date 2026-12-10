import assert from 'node:assert/strict';
import { setControlToken } from '../src/api/control-auth';
import {
  createScheduledTasksAPI,
  type ScheduledTask,
  type ScheduledTaskRun,
} from '../src/api/scheduled-tasks';
import { toast } from '../src/components/toast';
import { instanceState } from '../src/instance-state';
import { mountScheduledTasksPage } from '../src/pages/scheduled-tasks';
import {
  scheduledDateTimeInput,
  scheduledOneOffInstant,
} from '../src/utils/scheduled-time';
import { createTestDOM, emit, query, settle } from './dom-fixture';

assert.equal(
  scheduledOneOffInstant('2030-01-15T00:00', 'Asia/Kathmandu'),
  '2030-01-14T18:15:00.000Z',
);
assert.equal(
  scheduledDateTimeInput('2030-01-14T18:15:00Z', 'Asia/Kathmandu'),
  '2030-01-15T00:00:00',
);
assert.equal(
  scheduledOneOffInstant('2030-07-20T09:15:45', 'America/New_York'),
  '2030-07-20T13:15:45.000Z',
);
assert.throws(
  () => scheduledOneOffInstant('2030-03-10T02:30', 'America/New_York'),
  /跳过/,
);
assert.throws(
  () => scheduledOneOffInstant('2030-11-03T01:30', 'America/New_York'),
  /重复/,
);
assert.throws(
  () => scheduledOneOffInstant('2030-04-07T01:45', 'Australia/Lord_Howe'),
  /重复/,
);
assert.throws(
  () => scheduledOneOffInstant('2030-02-30T15:00', 'UTC'),
  /有效的执行日期/,
);
assert.throws(
  () => scheduledOneOffInstant('2030-02-01T15:00', '+08:00'),
  /IANA/,
);

const dom = createTestDOM();
try {
  const instance = (id: string) => ({
    id,
    name: 'Test instance',
    created_at: '',
    enabled: true,
  });
  const originalInstant = '2030-11-03T06:30:00.123Z';
  const agentID = 'test-agent+1';
  const basePath = '/instances/test-instance/api/v1/scheduled-tasks';
  const agentPath = `/${encodeURIComponent(agentID)}`;
  const runID = 'test-run#1';
  const scheduledAt = '2030-08-01T09:00:00Z';
  let tasks: ScheduledTask[] = [
    {
      id: agentID,
      revision: 4,
      name: '<script>Agent</script>',
      kind: 'agent',
      enabled: true,
      timezone: 'America/New_York',
      run_at: originalInstant,
      created_at: '2029-01-01T00:00:00Z',
      platform: 'qq',
      adapter_id: 'onebot',
      message_type: 'private',
      target_id: 'test-user',
      content: 'Draft a note',
      tools: ['retired-tool'],
      next_run_at: originalInstant,
      last_run_status: 'failed',
      last_scheduled_at: scheduledAt,
      consecutive_failures: 3,
    },
  ];
  let runs: ScheduledTaskRun[] = [
    {
      id: runID,
      status: 'unknown',
      scheduled_at: scheduledAt,
      started_at: scheduledAt,
      finished_at: scheduledAt,
      usage: 0,
      model: 'test-model',
      output: '\n<img src=x>',
      error: '<script>error</script>',
    },
    {
      id: 'not-resendable',
      status: 'failed',
      scheduled_at: scheduledAt,
      error: 'No saved output',
    },
    { id: 'missed', status: 'missed', scheduled_at: scheduledAt },
  ];
  let failList = true;
  let failSave = false;
  let failOlder = true;
  const historyCursor = '2030-07-31T21:59:59.123456Z';
  const priorRuns: ScheduledTaskRun[] = [
    ...Array.from(
      { length: 96 },
      (_, index): ScheduledTaskRun => ({
        id: `prior-${index}`,
        status: 'delivered',
        scheduled_at: new Date(
          Date.parse(scheduledAt) - (index + 1) * 60000,
        ).toISOString(),
      }),
    ),
    {
      id: 'first-page-oldest',
      status: 'delivered',
      scheduled_at: historyCursor,
    },
  ];
  let busyUpdate = false;
  let preview = 0;
  let latePreview: ((value: Response) => void) | undefined;
  let lateTimes: ((value: Response) => void) | undefined;
  let timesRequest = 0;
  const calls: Array<{
    path: string;
    method: string;
    body: Record<string, unknown> | undefined;
    signal: AbortSignal;
  }> = [];
  toast.success = () => {};
  toast.error = (message: string) => {
    throw new Error(`unexpected notification: ${message}`);
  };
  setControlToken('test-token');
  globalThis.fetch = async (input, init) => {
    assert.equal(
      new Headers(init?.headers).get('Authorization'),
      'Bearer test-token',
    );
    assert.equal(new Headers(init?.headers).get('Accept'), 'application/json');
    assert.ok(String(input).startsWith(basePath), String(input));
    const path = String(input).slice(basePath.length);
    const method = init?.method;
    const body = init?.body ? JSON.parse(String(init.body)) : undefined;
    const signal = init?.signal;
    assert.ok(method);
    assert.ok(signal);
    signal.throwIfAborted();
    calls.push({ path, method, body, signal });
    if (body)
      assert.equal(
        new Headers(init?.headers).get('Content-Type'),
        'application/json',
      );
    if (path === '' && method === 'GET')
      return failList
        ? Response.json({ error: 'synthetic list failure' }, { status: 503 })
        : Response.json(tasks);
    if (path === '' && method === 'POST') {
      if (failSave)
        return Response.json(
          { error: 'synthetic save rejection' },
          { status: 400 },
        );
      const task = {
        ...body,
        id: 'new-task',
        revision: 1,
        next_run_at: body.run_at,
      };
      tasks = [...tasks, task];
      return Response.json(task);
    }
    if (path === agentPath && method === 'PUT') {
      if (busyUpdate)
        return Response.json(
          { error: 'synthetic instance busy', code: 'aborted' },
          { status: 409 },
        );
      const current = tasks.find((item) => item.id === agentID)!;
      if (body.revision !== current.revision)
        return Response.json(
          { error: 'synthetic stale revision conflict', code: 'task_conflict' },
          { status: 409 },
        );
      const task = { ...body, id: agentID, revision: current.revision + 1 };
      tasks = [task, ...tasks.filter((item) => item.id !== agentID)];
      return Response.json(task);
    }
    if (path === '/new-task?revision=1' && method === 'DELETE') {
      tasks = tasks.filter((item) => item.id !== 'new-task');
      return new Response(null, { status: 204 });
    }
    if (path === '/tools' && method === 'GET')
      return Response.json([{ id: 'calendar-info', label: '日历信息' }]);
    if (path.startsWith('/times?') && method === 'GET') {
      assert.deepEqual(
        Object.fromEntries(new URLSearchParams(path.split('?')[1])),
        { cron: '0 9 * * 1-5', timezone: 'America/New_York' },
      );
      if (++timesRequest === 1)
        return new Promise<Response>((resolve) => {
          lateTimes = resolve;
        });
      return Response.json([
        '2030-08-01T13:00:00Z',
        '2030-08-02T13:00:00Z',
        '2030-08-05T13:00:00Z',
      ]);
    }
    if (path === `${agentPath}/preview` && method === 'POST') {
      assert.equal(body, undefined);
      if (++preview === 3)
        return new Promise<Response>((resolve) => {
          latePreview = resolve;
        });
      return Response.json({
        output: preview === 1 ? '<img src=x>' : '',
        silent: preview === 2,
        usage: 0,
      });
    }
    if (path === `${agentPath}/runs` && method === 'GET')
      return Response.json([...runs, ...priorRuns]);
    if (path.startsWith(`${agentPath}/runs?`) && method === 'GET') {
      assert.deepEqual(
        Object.fromEntries(new URLSearchParams(path.split('?')[1])),
        { before: historyCursor },
      );
      return failOlder
        ? Response.json({ error: 'synthetic history failure' }, { status: 503 })
        : Response.json([
            {
              id: 'older-page',
              status: 'delivered',
              scheduled_at: '2030-07-31T21:59:59.123455Z',
            },
          ]);
    }
    if (
      path === `${agentPath}/runs/${encodeURIComponent(runID)}/resend` &&
      method === 'POST'
    ) {
      const run: ScheduledTaskRun = { ...runs[0], status: 'delivered' };
      runs = [run, ...runs.slice(1)];
      return Response.json(run);
    }
    throw new Error(`unexpected request: ${method} ${path}`);
  };

  const root = dom.root();
  mountScheduledTasksPage(root)();
  assert.match(root.textContent!, /请选择实例/);
  assert.equal(calls.length, 0);
  instanceState.select(instance('test-instance'));
  const staleAPI = createScheduledTasksAPI();
  const cleanup = mountScheduledTasksPage(root);
  const page = (selector: string) => query<HTMLButtonElement>(root, selector);
  const modal = () =>
    query<HTMLDialogElement>(dom.window.document, 'dialog[open]');
  const field = <T extends HTMLElement = HTMLInputElement>(selector: string) =>
    query<T>(modal(), selector);
  const set = (selector: string, value: string, event = 'input') => {
    field(selector).value = value;
    emit(field(selector), event);
  };
  await settle();
  assert.equal(page('#scheduled-create').disabled, true);
  assert.match(
    page('#scheduled-list-status').textContent!,
    /synthetic list failure/,
  );
  failList = false;
  page('#scheduled-refresh').click();
  await settle();
  assert.match(root.textContent!, /<script>Agent<\/script>/);
  assert.equal(root.querySelector('script'), null);
  assert.match(root.textContent!, /2030-11-03 01:30:00/);
  assert.match(root.textContent!, /最近执行.*2030-08-01 05:00:00.*失败/s);
  assert.match(root.textContent!, /连续失败 3 次/);

  page('#scheduled-create').click();
  set('#task-name', 'Morning note');
  set('#task-target', 'test-group');
  set('#task-content', ' hello\nworld ');
  set('#task-timezone', 'America/New_York');
  set('#task-run-at', '2030-03-10T02:30');
  field<HTMLButtonElement>('#task-save').click();
  assert.match(field('#task-form-error').textContent!, /跳过/);
  assert.ok(!calls.some((call) => call.method === 'POST'));
  set('#task-timezone', 'Asia/Shanghai');
  set('#task-run-at', '2030-07-20T09:15:45');
  failSave = true;
  field<HTMLButtonElement>('#task-save').click();
  await settle();
  assert.match(
    field('#task-form-error').textContent!,
    /synthetic save rejection/,
  );
  assert.equal(field('#task-name').value, 'Morning note');
  failSave = false;
  field<HTMLButtonElement>('#task-save').click();
  await settle();
  assert.deepEqual(
    calls.filter((call) => call.method === 'POST').at(-1)?.body,
    {
      name: 'Morning note',
      kind: 'message',
      enabled: true,
      timezone: 'Asia/Shanghai',
      platform: 'qq',
      adapter_id: 'onebot',
      message_type: 'group',
      target_id: 'test-group',
      content: ' hello\nworld ',
      run_at: '2030-07-20T01:15:45.000Z',
    },
  );
  assert.equal(root.querySelectorAll('[data-action="preview"]').length, 1);

  page('[data-action="edit"]').click();
  await settle();
  assert.match(field('#task-tools').textContent!, /retired-tool（当前不可选）/);
  assert.equal(field('#task-run-at').value, '2030-11-03T01:30');
  set('#task-name', 'Agent draft');
  field<HTMLButtonElement>('#task-save').click();
  await settle();
  assert.equal(
    calls.find((call) => call.method === 'PUT')?.body?.run_at,
    originalInstant,
  );
  assert.deepEqual(calls.find((call) => call.method === 'PUT')?.body?.tools, [
    'retired-tool',
  ]);
  assert.equal(calls.find((call) => call.method === 'PUT')?.body?.revision, 4);

  page('[data-action="edit"]').click();
  await settle();
  set('#task-name', 'Stale local draft');
  busyUpdate = true;
  field<HTMLButtonElement>('#task-save').click();
  await settle();
  assert.match(
    field('#task-form-error').textContent!,
    /synthetic instance busy/,
  );
  assert.equal(field('#task-name').value, 'Stale local draft');
  assert.equal(field<HTMLButtonElement>('#task-save').disabled, false);
  busyUpdate = false;
  tasks[0] = { ...tasks[0], revision: 6, name: 'Updated elsewhere' };
  const updatesBeforeConflict = calls.filter(
    (call) => call.method === 'PUT',
  ).length;
  const loadsBeforeConflict = calls.filter(
    (call) => call.path === '' && call.method === 'GET',
  ).length;
  field<HTMLButtonElement>('#task-save').click();
  await settle();
  assert.equal(
    calls.filter((call) => call.method === 'PUT').at(-1)?.body?.revision,
    5,
  );
  assert.match(field('#task-form-error').textContent!, /刷新任务列表/);
  assert.equal(field('#task-name').value, 'Stale local draft');
  assert.equal(field<HTMLButtonElement>('#task-save').disabled, true);
  emit(field('#scheduled-task-form'), 'submit');
  assert.equal(
    calls.filter((call) => call.method === 'PUT').length,
    updatesBeforeConflict + 1,
  );
  assert.equal(
    calls.filter((call) => call.path === '' && call.method === 'GET').length,
    loadsBeforeConflict,
  );
  field<HTMLButtonElement>('#task-refresh-list').click();
  await settle();
  assert.match(root.textContent!, /Updated elsewhere/);

  page('[data-action="edit"]').click();
  await settle();
  set('#task-schedule', 'cron', 'change');
  set('#task-cron', '0 9 * * 1-5');
  field<HTMLButtonElement>('#task-verify-cron').click();
  set('#task-cron', '0 8 * * 1-5');
  assert.equal(calls.at(-1)?.signal.aborted, true);
  lateTimes?.(Response.json(['2030-08-01T13:00:00Z']));
  await settle();
  assert.equal(field('#task-cron-result').textContent, '');
  set('#task-cron', '0 9 * * 1-5');
  field<HTMLButtonElement>('#task-verify-cron').click();
  await settle();
  assert.equal(field('#task-cron-result').querySelectorAll('time').length, 3);
  assert.match(field('#task-cron-result').textContent!, /2030-08-01 09:00:00/);
  field('#task-tools [value="retired-tool"]').click();
  field('#task-tools [value="calendar-info"]').click();
  field<HTMLButtonElement>('#task-save').click();
  await settle();
  const cronUpdate = calls.filter((call) => call.method === 'PUT').at(-1)?.body;
  assert.equal(cronUpdate?.revision, 6);
  assert.equal(cronUpdate?.cron, '0 9 * * 1-5');
  assert.equal(cronUpdate?.run_at, undefined);
  assert.deepEqual(cronUpdate?.tools, ['calendar-info']);
  tasks[0] = { ...tasks[0], revision: 8 };
  page('[data-action="toggle"]').click();
  await settle();
  assert.equal(
    calls.filter((call) => call.method === 'PUT').at(-1)?.body?.revision,
    7,
  );
  assert.match(page('#scheduled-list-status').textContent!, /刷新任务列表/);
  assert.equal(page('[data-action="toggle"]').disabled, true);
  failList = true;
  page('#scheduled-refresh').click();
  await settle();
  assert.equal(page('[data-action="toggle"]').disabled, true);
  failList = false;
  page('#scheduled-refresh').click();
  await settle();
  page('[data-action="toggle"]').click();
  await settle();
  const toggleUpdate = calls
    .filter((call) => call.method === 'PUT')
    .at(-1)?.body;
  assert.deepEqual(toggleUpdate, {
    ...cronUpdate,
    revision: 8,
    enabled: false,
  });

  page('[data-action="preview"]').click();
  assert.equal(preview, 0);
  assert.match(modal().textContent!, /不会向目标发送消息/);
  field<HTMLButtonElement>('#task-preview-run').click();
  await settle();
  assert.match(field('#task-preview-output').textContent!, /<img src=x>/);
  assert.match(field('#task-preview-output').textContent!, /Token：0/);
  assert.equal(modal().querySelector('img'), null);
  field<HTMLButtonElement>('#task-preview-run').click();
  await settle();
  assert.match(field('#task-preview-output').textContent!, /静默/);
  field<HTMLButtonElement>('[data-close]').click();

  page('[data-action="runs"]').click();
  await settle();
  assert.equal(
    modal().querySelector('[data-resend]'),
    null,
    'disabled tasks cannot resend',
  );
  field<HTMLButtonElement>('[data-close]').click();
  page('[data-action="toggle"]').click();
  await settle();
  page('[data-action="runs"]').click();
  await settle();
  assert.match(modal().textContent!, /投递结果未知/);
  assert.match(modal().textContent!, /错过/);
  assert.match(modal().textContent!, /test-model/);
  assert.match(modal().textContent!, /<script>error<\/script>/);
  assert.equal(modal().querySelector('script'), null);
  assert.equal(modal().querySelectorAll('[data-resend]').length, 1);
  field<HTMLDetailsElement>(`details[data-run="${runID}"]`).open = true;
  field<HTMLButtonElement>('[data-resend]').click();
  const resendConfirm = query<HTMLDialogElement>(
    dom.window.document,
    'dialog:has(#confirm-ok-btn)',
  );
  assert.match(resendConfirm.textContent!, /重复消息/);
  query<HTMLButtonElement>(resendConfirm, '#confirm-ok-btn').click();
  await settle();
  assert.match(modal().textContent!, /已投递/);
  assert.equal(modal().querySelector('[data-resend]'), null);
  assert.equal(
    field<HTMLDetailsElement>(`details[data-run="${runID}"]`).open,
    true,
  );
  const older = field<HTMLButtonElement>('#task-runs-older');
  assert.equal(modal().querySelectorAll('details').length, 100);
  assert.equal(older.hidden, false);
  older.click();
  await settle();
  assert.match(
    field('#task-runs-status').textContent!,
    /synthetic history failure/,
  );
  assert.equal(modal().querySelectorAll('details').length, 100);
  assert.equal(older.hidden, false);
  failOlder = false;
  older.click();
  await settle();
  assert.equal(modal().querySelectorAll('details').length, 101);
  assert.equal(
    modal().querySelector('details:last-child')?.getAttribute('data-run'),
    'older-page',
  );
  assert.equal(
    field<HTMLDetailsElement>(`details[data-run="${runID}"]`).open,
    true,
  );
  assert.equal(older.hidden, true);
  field<HTMLButtonElement>('#task-runs-refresh').click();
  await settle();
  assert.equal(modal().querySelectorAll('details').length, 100);
  assert.equal(older.hidden, false);
  field<HTMLButtonElement>('[data-close]').click();

  page('[data-task-index="1"] [data-action="delete"]').click();
  field<HTMLButtonElement>('#confirm-cancel-btn').click();
  await settle();
  assert.ok(!calls.some((call) => call.method === 'DELETE'));
  page('[data-task-index="1"] [data-action="delete"]').click();
  field<HTMLButtonElement>('#confirm-ok-btn').click();
  await settle();
  assert.ok(
    calls.some(
      (call) =>
        call.method === 'DELETE' && call.path === '/new-task?revision=1',
    ),
  );
  assert.doesNotMatch(root.textContent!, /Morning note/);

  page('[data-action="preview"]').click();
  field<HTMLButtonElement>('#task-preview-run').click();
  const previewSignal = calls.at(-1)?.signal;
  instanceState.select(instance('next-instance'));
  assert.equal(previewSignal?.aborted, true);
  assert.equal(dom.window.document.querySelector('dialog[open]'), null);
  latePreview?.(Response.json({ output: 'stale', silent: false }));
  await settle();
  await assert.rejects(staleAPI.list(), { name: 'AbortError' });
  cleanup();
  console.log(
    'Scheduled task CRUD, cron and DST, preview, history, resend, and instance-isolation checks passed',
  );
} finally {
  instanceState.select(null);
  dom.cleanup();
}
