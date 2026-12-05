import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { resolve } from 'node:path';
import { getControlToken, controlPlaneFetch, directChatWebSocket } from '../src/api/control-auth';
import { toast } from '../src/components/toast';
import { instanceState } from '../src/instance-state';
import { mountAccessCredentialsPage } from '../src/pages/access-credentials';
import { mountSettingsPage } from '../src/pages/settings';

const { JSDOM } = createRequire(resolve('package.json'))('jsdom');
const dom = new JSDOM('<body><main id="root"></main></body>', { url: 'https://panel.example/#/settings?tab=credentials' });
const originals = {
  window: globalThis.window, document: globalThis.document, localStorage: globalThis.localStorage,
  fetch: globalThis.fetch, WebSocket: globalThis.WebSocket, Event: globalThis.Event,
};
const originalToast = toast.success;
Object.assign(globalThis, { window: dom.window, document: dom.window.document, localStorage: dom.window.localStorage, Event: dom.window.Event });
dom.window.matchMedia = () => ({ matches: false, addEventListener() {} });
const root = document.querySelector<HTMLElement>('#root')!;
const messages: string[] = [];
toast.success = (message) => { messages.push(message); };
const input = () => root.querySelector<HTMLInputElement>('#control-token-input')!;
const button = (id: string) => root.querySelector<HTMLButtonElement>(`#${id}`)!;
const feedback = () => root.querySelector<HTMLElement>('#control-token-feedback')!.textContent;
const clearAction = () => root.querySelector<HTMLElement>('#clear-token-action')!;
const settle = () => new Promise<void>((done) => setImmediate(done));
const versionResponse = () => Response.json({ version: 'synthetic' });
let cleanup: (() => void) | undefined;
try {
  instanceState.select(null);
  globalThis.fetch = async () => { throw new Error('credentials page must not require an authenticated API'); };
  cleanup = mountSettingsPage(root);
  const entry = root.querySelector<HTMLAnchorElement>('a[href="#/settings?tab=credentials"]');
  assert.ok(entry, 'Settings must have a separate credentials entry without an instance');
  assert.equal(entry.querySelector('.settings-nav-label')?.textContent, '访问凭据');
  assert.ok(root.querySelector('a[href="#/settings?tab=frontend"]'), 'appearance entry must stay separate');
  cleanup();
  cleanup = mountAccessCredentialsPage(root);
  assert.equal(dom.window.getComputedStyle(clearAction()).display, 'none', 'no clear action on an empty mount');
  cleanup();

  const existing = 'synthetic-legacy-credential';
  localStorage.setItem('frostagent_control_token', existing);
  cleanup = mountAccessCredentialsPage(root);
  assert.equal(root.querySelector('h2')?.textContent, '访问凭据');
  assert.equal(input().value, existing, 'existing browser credentials need no migration');
  assert.equal(input().type, 'password');
  assert.match(root.querySelector('#control-token-status')!.textContent!, /已保存.*尚未验证/);
  assert.match(root.textContent!, /所有管理访问（包括本机浏览器）/);
  assert.match(root.textContent!, /frostctl bootstrap init/);
  assert.match(root.textContent!, /FROSTAGENT_BOOTSTRAP_CONTROL_TOKEN/);
  assert.equal(root.querySelector('[data-mode]'), null, 'credentials must not include appearance controls');
  assert.ok(!root.innerHTML.includes(existing), 'credential must not be interpolated into HTML');
  button('toggle-token-visibility').click();
  assert.equal(input().type, 'text');
  assert.equal(button('toggle-token-visibility').getAttribute('aria-pressed'), 'true');
  button('toggle-token-visibility').click();
  assert.equal(input().type, 'password');

  const edited = 'synthetic-"<img>credential';
  let requests = 0;
  let complete!: (response: Response) => void;
  globalThis.fetch = async (path, init) => {
    requests++;
    assert.equal(path, '/api/version');
    assert.equal(new Headers(init?.headers).get('Authorization'), `Bearer ${edited}`);
    assert.equal(init?.cache, 'no-store');
    assert.equal(init?.mode, 'same-origin');
    assert.equal(init?.redirect, 'error');
    return new Promise<Response>((resolveResponse) => { complete = resolveResponse; });
  };
  input().value = ` ${edited} `;
  assert.equal(getControlToken(), existing, 'editing is local until Save');
  button('save-token-btn').click();
  button('save-token-btn').click();
  assert.equal(requests, 1, 'a pending validation must not be duplicated');
  assert.equal(button('save-token-btn').getAttribute('aria-busy'), 'true');
  assert.ok(button('save-token-btn').querySelector('.spinner'));
  assert.equal(button('clear-token-btn').disabled, true);
  assert.equal(getControlToken(), existing, 'an unverified draft must not replace the saved token');
  assert.deepEqual(messages, []);
  const liveRegion = root.querySelector('#control-token-feedback')!;
  assert.match(liveRegion.textContent!, /正在验证/);
  complete(versionResponse());
  await settle();
  assert.equal(root.querySelector('#control-token-feedback'), liveRegion, 'keep the live region mounted on success');
  assert.equal(liveRegion.textContent, '访问凭据已验证并保存');
  assert.match(root.querySelector('#control-token-status')!.textContent!, /已验证并保存/);
  assert.equal(getControlToken(), edited, 'Save must keep the original trimming/storage contract');
  assert.equal(input().value, edited);
  assert.equal(input().type, 'password', 'Save resets visibility');
  assert.equal(root.querySelector('img'), null);
  assert.ok(!root.innerHTML.includes(edited));
  assert.deepEqual(messages, ['访问凭据已验证并保存']);

  let authorization: string | null = null;
  globalThis.fetch = async (_request, init) => {
    authorization = new Headers(init?.headers).get('Authorization');
    return Response.json({ success: true });
  };
  await controlPlaneFetch('/api/instances');
  assert.equal(authorization, `Bearer ${edited}`, 'the new page must feed the existing API authentication');
  const sockets: { url: string; protocols: string[] }[] = [];
  Object.assign(globalThis, { WebSocket: class {
    constructor(url: string, protocols: string[]) { sockets.push({ url, protocols }); }
  } });
  directChatWebSocket('wss://panel.example/instances/synthetic/ws/onebot?mock=true');
  assert.equal(sockets[0].protocols[1], `frostagent.control-token.${Buffer.from(edited).toString('base64url')}`);
  assert.ok(!sockets[0].url.includes(edited));

  const draft = 'synthetic-unsaved-draft';
  input().value = draft;
  for (const [response, expected] of [
    [() => new Response(null, { status: 401 }), /管理凭据无效/],
    [() => new Response(null, { status: 503 }), /无法验证/],
    [() => new Response('<html>Unexpected login page</html>'), /无法验证/],
    [() => { throw new Error('test network failure'); }, /无法验证/],
  ] as const) {
    globalThis.fetch = async () => response();
    button('save-token-btn').click();
    await settle();
    assert.match(feedback()!, expected);
    assert.equal(getControlToken(), edited, 'failed verification keeps the previous credential');
    assert.equal(input().value, draft, 'the draft remains available for correction');
    assert.equal(button('save-token-btn').disabled, false);
    assert.deepEqual(messages, ['访问凭据已验证并保存']);
  }

  let signal: AbortSignal | undefined;
  globalThis.fetch = async (_path, init) => {
    signal = init?.signal ?? undefined;
    return new Promise<Response>((resolveResponse) => { complete = resolveResponse; });
  };
  const staleInput = input();
  const staleSave = button('save-token-btn');
  staleSave.click();
  cleanup();
  assert.equal(signal?.aborted, true, 'leaving aborts the pending request');
  assert.equal(staleInput.value, '', 'leaving clears the detached credential input');
  complete(versionResponse());
  await settle();
  staleInput.value = 'synthetic-stale-write';
  staleSave.click();
  assert.equal(getControlToken(), edited, 'a successful response after unmount must not save');
  cleanup = mountAccessCredentialsPage(root);
  assert.equal(input().value, edited, 'remount retains only the saved value');
  button('clear-token-btn').click();
  assert.equal(getControlToken(), '');
  assert.equal(localStorage.getItem('frostagent_control_token'), null);
  assert.equal(input().value, '');
  assert.equal(dom.window.getComputedStyle(clearAction()).display, 'none', 'clear hides the action again');
  assert.match(root.querySelector('#control-token-status')!.textContent!, /未设置/);
  assert.equal(messages.at(-1), '访问凭据已清除');

  const messagesAfterClear = [...messages];
  let requestsAfterClear = 0;
  globalThis.fetch = async () => {
    requestsAfterClear++;
    return versionResponse();
  };
  button('save-token-btn').click();
  await settle();
  assert.equal(requestsAfterClear, 0, 'saving with no token must not contact the server');
  assert.equal(getControlToken(), '');
  assert.deepEqual(messages, messagesAfterClear, 'empty Save must not announce another clear');
  assert.equal(feedback(), '请输入管理 Token');
  assert.equal(input().getAttribute('aria-invalid'), 'true');

  input().value = existing;
  input().dispatchEvent(new Event('input'));
  assert.equal(feedback(), '', 'editing dismisses the empty Save feedback');
  assert.equal(input().hasAttribute('aria-invalid'), false);
  globalThis.fetch = async () => versionResponse();
  button('save-token-btn').click();
  await settle();
  assert.equal(getControlToken(), existing);
  assert.notEqual(dom.window.getComputedStyle(clearAction()).display, 'none', 'successful save reveals the action');
  input().value = '   ';
  button('save-token-btn').click();
  assert.equal(getControlToken(), '', 'saving a blank token must still clear it');
  assert.equal(feedback(), '访问凭据已清除');
  assert.equal(messages.at(-1), '访问凭据已清除');
  cleanup();

  localStorage.setItem('frostagent_control_token', existing);
  const { mountFrontendSettingsPage } = await import('../src/pages/frontend-settings');
  cleanup = mountFrontendSettingsPage(root);
  assert.equal(root.querySelector('h2')?.textContent, '网页端外观设置');
  assert.equal(root.querySelectorAll('[data-mode]').length, 3);
  assert.equal(root.querySelector('#control-token-input'), null, 'appearance page must no longer contain credentials');
  for (const mode of ['dark', 'light', 'system']) {
    root.querySelector<HTMLButtonElement>(`[data-mode="${mode}"]`)!.click();
    assert.equal(localStorage.getItem('user-theme'), mode);
    assert.equal(getControlToken(), existing, 'theme changes must not alter credentials');
  }

  const main = readFileSync('src/main.ts', 'utf8');
  assert.match(main, /router\.register\('\/settings', '系统设置', mountSettingsPage\)/);
  assert.match(main, /router\.registerRedirect\(resolveSettingsRedirect\)/);
  const tabsSource = readFileSync('src/pages/settings-tabs.ts', 'utf8');
  assert.match(tabsSource, /key:\s*'credentials'[^}]*requiresInstance:\s*false/, 'credentials tab must work before choosing an instance');
  const mcp = readFileSync('src/pages/mcp.ts', 'utf8');
  assert.match(mcp, /href="#\/settings\?tab=credentials"/);
  assert.doesNotMatch(mcp, /#\/settings\/frontend|#\/settings\?tab=frontend/);
  const appearance = readFileSync('src/pages/frontend-settings.ts', 'utf8');
  assert.doesNotMatch(appearance, /getControlToken|setControlToken|访问凭据/);
} finally {
  cleanup?.();
  toast.success = originalToast;
  Object.assign(globalThis, originals);
  dom.window.close();
}
console.log('PASS: separate credentials page, existing storage, save/clear, auth integration and appearance isolation');
