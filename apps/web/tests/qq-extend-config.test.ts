import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { resolve } from 'node:path';
import { setImmediate } from 'node:timers/promises';
import { mountOverviewPage } from '../src/pages/overview';
import { instanceState } from '../src/instance-state';

const { JSDOM } = createRequire(resolve('package.json'))('jsdom');
const dom = new JSDOM('<body><main id="root"></main></body>', { url: 'http://panel.example/' });
const originals = { window: globalThis.window, document: globalThis.document, Event: globalThis.Event, fetch: globalThis.fetch };
Object.assign(globalThis, { window: dom.window, document: dom.window.document, Event: dom.window.Event });
dom.window.HTMLDialogElement.prototype.showModal = function () { this.open = true; };
dom.window.HTMLDialogElement.prototype.close = function () { this.open = false; };
dom.window.setInterval = () => 1;
const root = document.querySelector<HTMLElement>('#root')!;
const instance = { id: 'fixture-qq-extend', name: 'QQ', enabled: true, created_at: '' };
const groupsKey = 'QQ_EXTEND_MESSAGES_TARGET_GROUPS';
const usersKey = 'QQ_EXTEND_MESSAGES_TARGET_USERS';
let groups = '42,43';
let users = '10001';
let failSave = false;
let deferLoad = false;
let releaseLoad: (() => void) | undefined;
const writes: Record<string, unknown>[] = [];
globalThis.fetch = async (input, init) => {
  const path = new URL(input instanceof Request ? input.url : String(input), dom.window.location.origin).pathname;
  assert.ok(path === '/api/version' || path === '/api/instances' || path.startsWith(`/instances/${instance.id}/`), 'configuration escaped its instance');
  if (path === '/api/version') return Response.json({ display: 'synthetic-version' });
  if (path === '/api/instances') return Response.json({ instances: [instance] });
  if (path.endsWith('/GetOverview')) return Response.json({ status: 2, tools: [{ name: 'qq_extend_messages', configurable: true, enabled: true, available: true }] });
  if (path.endsWith('/ListEnvVars')) {
    if (deferLoad) await new Promise<void>((resolve) => { releaseLoad = resolve; });
    return Response.json({ envVars: [{ key: groupsKey, value: groups }, { key: usersKey, value: users }] });
  }
  assert.ok(path.endsWith('/UpdateEnvVars'), path);
  const body = (await (input instanceof Request ? input : new Request(new URL(path, dom.window.location.origin), init)).json()) as {
    updates: { key: string; value?: string }[];
    clearKeys: string[];
  };
  writes.push(body);
  if (failSave) return Response.json({ success: false, error: 'synthetic save failure' });
  for (const update of body.updates) {
    if (update.key === groupsKey) groups = update.value ?? '';
    else users = update.value ?? '';
  }
  return Response.json({ success: true });
};
const flush = async () => { for (let i = 0; i < 8; i++) await setImmediate(); };
const open = async () => { root.querySelector<HTMLButtonElement>('[data-tool-config="qq_extend_messages"]')!.click(); await flush(); };
const submit = async () => { document.querySelector<HTMLFormElement>('#qq-extend-form')!.dispatchEvent(new dom.window.Event('submit', { bubbles: true, cancelable: true })); await flush(); };
const dialogsOpen = () => document.querySelectorAll('dialog').length;
let cleanup = () => {};
try {
  instanceState.select(instance);
  cleanup = mountOverviewPage(root);
  await flush();
  assert.equal(root.querySelector('.overview-tool-configurable')?.textContent, '可配置');
  await open();
  let groupsInput = document.querySelector<HTMLTextAreaElement>('#qq-extend-groups')!;
  let usersInput = document.querySelector<HTMLTextAreaElement>('#qq-extend-users')!;
  assert.equal(groupsInput.value, '42,43');
  assert.equal(usersInput.value, '10001');
  groupsInput.value = '42,bad';
  await submit();
  assert.equal(writes.length, 0);
  assert.match(document.querySelector('#qq-extend-error')!.textContent!, /群号/);
  groupsInput.value = '44\n45,44';
  usersInput.value = '10002,oops';
  await submit();
  assert.equal(writes.length, 0);
  assert.match(document.querySelector('#qq-extend-error')!.textContent!, /QQ 号/);
  usersInput.value = '10002,10003,10002';
  failSave = true;
  await submit();
  assert.equal(groupsInput.value, '44\n45,44');
  assert.match(document.querySelector('#qq-extend-error')!.textContent!, /synthetic save failure/);
  failSave = false;
  const writesBeforeSuccess = writes.length;
  await submit();
  assert.equal(groups, '44,45');
  assert.equal(users, '10002,10003');
  // Proto3 JSON omits default fields (isSecret: false, empty clearKeys).
  assert.deepEqual(writes.at(-1), {
    updates: [
      { key: groupsKey, value: '44,45' },
      { key: usersKey, value: '10002,10003' },
    ],
  });
  assert.equal(writes.length, writesBeforeSuccess + 1, 'both lists must commit in one batch request');
  assert.equal(dialogsOpen(), 0);
  // Editing only the group list must not restore a user list changed elsewhere.
  const writesBeforeGroupOnly = writes.length;
  await open();
  groupsInput = document.querySelector<HTMLTextAreaElement>('#qq-extend-groups')!;
  groupsInput.value = '44';
  await submit();
  assert.equal(writes.length, writesBeforeGroupOnly + 1);
  assert.deepEqual(writes.at(-1), {
    updates: [{ key: groupsKey, value: '44' }],
  });
  assert.equal(users, '10002,10003', 'untouched user list must not be rewritten');
  // Re-typing the same normalized lists is not an edit.
  const writesBeforeNoop = writes.length;
  await open();
  groupsInput = document.querySelector<HTMLTextAreaElement>('#qq-extend-groups')!;
  usersInput = document.querySelector<HTMLTextAreaElement>('#qq-extend-users')!;
  groupsInput.value = '44';
  usersInput.value = '10002, 10003';
  await submit();
  assert.equal(writes.length, writesBeforeNoop, 'unchanged lists must not be submitted');
  assert.equal(dialogsOpen(), 0, 'no-op save must still close the dialog');
  await open();
  groupsInput = document.querySelector<HTMLTextAreaElement>('#qq-extend-groups')!;
  usersInput = document.querySelector<HTMLTextAreaElement>('#qq-extend-users')!;
  groupsInput.value = '';
  usersInput.value = '';
  await submit();
  assert.equal(groups, '');
  assert.equal(users, '');
  assert.equal(root.querySelector<HTMLInputElement>('[data-tool-toggle]')!.checked, true, 'empty whitelists must retain current-session tool access');
  deferLoad = true;
  await open();
  assert.ok(releaseLoad);
  instanceState.select(null);
  releaseLoad!();
  await flush();
  assert.equal(dialogsOpen(), 0, 'late load must not open a dialog for the previous instance');
} finally {
  cleanup();
  Object.assign(globalThis, originals);
  dom.window.close();
}
