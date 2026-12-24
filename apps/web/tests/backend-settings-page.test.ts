import { createTestDOM, emit } from './dom-fixture';
import assert from 'node:assert/strict';
import { mountBackendSettingsPage } from '../src/pages/backend-settings';
import { SettingsDraft } from '../src/pages/settings-draft';
import { createInstanceAPI, extraEnvAPI } from '../src/api/client';
import { instanceState } from '../src/instance-state';
import { toast } from '../src/components/toast';

const dom = createTestDOM();
try {
  const errors: string[] = [];
  toast.error = (message) => { errors.push(message); };
  toast.success = () => {};
  const dialogs = dom.dialogs;
  instanceState.select({ id: 'a1b2c3d4', name: 'test', enabled: false, created_at: '' });
  let values = [
    { key: 'CHAT_HISTORY_PRIVATE_ENABLED', value: '', isSecret: false },
    { key: 'CHAT_HISTORY_GROUP_WHITELIST', value: '', isSecret: false },
    { key: 'MAX_CONTEXT_MESSAGES', value: '20', resetHint: '50', isSecret: false },
    { key: 'ENABLE_AT_IN_GROUP_MSG', value: 'false', isSecret: false },
    { key: 'ENABLE_THINKING_STATUS', value: 'true', isSecret: false },
    { key: 'GROUP_COMPACT_MAX_BUFFER_SIZE', value: '', resetHint: '200', isSecret: false },
    { key: 'SECURITY_GATEWAY_TIMEOUT', value: '50s', resetHint: '50s（全局继承 · 网关超时）', isInherited: true, isSecret: false },
    { key: 'BILLING_PROMPT_PRICE_PER_MILLION', value: '', isSecret: false },
    { key: 'BILLING_SAFETY_MULTIPLIER', value: '1.2', isSecret: false },
    { key: 'QUOTE_TRACE_DEPTH', value: '5', isSecret: false },
    { key: 'ENABLE_QUOTE_TRACE', value: 'true', isSecret: false },
    { key: 'PROACTIVE_REPLY_PROBABILITY', value: '0.05', isSecret: false },
    { key: 'ENABLE_PROACTIVE_REPLY', value: 'true', isSecret: false },
    { key: 'BOT_LOOP_MAX_TURNS', value: '3', isSecret: false },
    { key: 'STICKER_ACTIVITY', value: '5', isSecret: false },
    { key: 'SECURITY_CONTROL_MODE', value: 'aggressive', resetHint: '基础模式', isSecret: false },
    { key: 'BOT_LOOP_MODE', value: 'hard', isSecret: false },
    { key: 'STICKER_ACTIVITY_MODE', value: 'all_messages', isSecret: false },
    { key: 'ENABLE_STICKER_CONFIRM', value: 'true', isSecret: false },
  ];
  let fail = false;
  let validationMessage = '';
  let networkFailure = false;
  let failLoad = true;
  let holdExtra = false;
  let releaseExtra: (() => void) | undefined;
  let pageSignal: AbortSignal | undefined;
  const writes: Array<Array<{ key: string; value: string | null; isSecret: boolean }>> = [];
  const extraWrites: string[] = [];
  const extras = new Map<string, string>();
  const api = {
    async listEnvVars() {
      if (failLoad) throw new Error('synthetic initial load failure');
      return values;
    },
    async listEnvVarsWithStorage() {
      if (failLoad) throw new Error('synthetic initial load failure');
      return { envVars: values, storageBackend: 'sqlite' };
    },
    async getSessions() {
      return { sessions: [] };
    },
    async updateEnvVars(changes: (typeof writes)[number], signal: AbortSignal) {
      signal.throwIfAborted();
      pageSignal = signal;
      writes.push(changes);
      if (networkFailure) throw new Error('synthetic network failure');
      if (validationMessage) return { success: false, error: validationMessage, errors: [{ message: validationMessage }] };
      if (fail) return { success: false, error: 'synthetic save failure' };
      values = values.map((item) => {
        const change = changes.find(({ key }) => key === item.key);
        return change ? { ...item, value: change.value ?? '', isInherited: false } : item;
      });
      return { success: true, error: '' };
    },
  } as unknown as ReturnType<typeof createInstanceAPI>;
  const extraAPI = {
    async list() { return [...extras].map(([key, value]) => ({ key, value })); },
    async put({ key, value }: { key: string; value: string }, signal: AbortSignal) {
      signal.throwIfAborted();
      pageSignal = signal;
      extraWrites.push(key);
      if (holdExtra) await new Promise<void>((resolve) => { releaseExtra = resolve; });
      extras.set(key, value);
    },
    async delete(key: string) { extras.delete(key); },
  } as typeof extraEnvAPI;
  const settle = () => new Promise<void>((resolve) => setTimeout(resolve, 0));
  const root = dom.root();
  let cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
  const el = (id: string) => root.querySelector(`#${id}`)!;
  await settle();
  assert.equal(el('backend-refresh-btn').disabled, false, 'initial load failures must allow retry');
  assert.equal(el('group-at-cb').disabled, true);
  failLoad = false;
  el('backend-refresh-btn').click();
  await settle();
  assert.equal(el('group-at-cb').disabled, false);
  assert.equal(el('settings-draft-banner').hidden, true);
  assert.equal(el('setting-GROUP_COMPACT_MAX_BUFFER_SIZE').value, '');
  assert.equal(el('setting-GROUP_COMPACT_MAX_BUFFER_SIZE').placeholder, '200');
  assert.equal(el('setting-SECURITY_GATEWAY_TIMEOUT').value, '', 'inherited values appear only as placeholders');
  assert.match(el('setting-SECURITY_GATEWAY_TIMEOUT').placeholder, /50s.*全局继承/);

  for (const [key, invalid] of [['BILLING_PROMPT_PRICE_PER_MILLION', '1.25'], ['BILLING_SAFETY_MULTIPLIER', '0']]) {
    const input = el(`setting-${key}`);
    input.value = invalid;
    emit(input, 'input');
    const before = writes.length;
    el('settings-draft-save').click();
    await settle();
    assert.equal(writes.length, before, `${key} must reject values the runtime would ignore`);
    el('settings-draft-restore').click();
  }
  const toggle = el('group-at-cb');
  toggle.checked = true;
  emit(toggle, 'change');
  assert.equal(writes.length, 0, 'changing a switch must only stage a draft');
  assert.equal(el('settings-draft-banner').hidden, false);
  toggle.checked = false;
  emit(toggle, 'change');
  assert.equal(el('settings-draft-banner').hidden, true, 'reverting a value removes the dirty state');
  toggle.checked = true;
  emit(toggle, 'change');
  el('settings-draft-restore').click();
  assert.equal(toggle.checked, false);
  assert.equal(writes.length, 0, 'restore must not write to the server');
  toggle.checked = true;
  emit(toggle, 'change');
  el('settings-draft-save').click();
  await settle();
  assert.equal(writes.length, 1, 'empty optional numeric fields must not block a new instance switch save');
  assert.deepEqual(writes[0].map(({ key, value }) => ({ key, value })), [{ key: 'ENABLE_AT_IN_GROUP_MSG', value: 'true' }]);
  assert.equal(el('settings-draft-banner').hidden, true);

  fail = true;
  toggle.checked = false;
  emit(toggle, 'change');
  el('settings-draft-save').click();
  await settle();
  assert.equal(el('settings-draft-banner').hidden, false, 'failed saves retain the draft');
  assert.equal(toggle.checked, false);
  assert.equal(errors.at(-1), '保存未完成，剩余更改仍保留在草稿中：synthetic save failure');
  fail = false;
  el('settings-draft-save').click();
  await settle();
  assert.equal(el('settings-draft-banner').hidden, true);

  for (const [numberId, toggleId] of [
    ['quote-trace-depth', 'quote-trace-cb'], ['proactive-reply-number', 'proactive-reply-cb'],
  ]) {
    el(numberId).value = '0';
    emit(el(numberId), 'input');
    el(toggleId).checked = false;
    emit(el(toggleId), 'change');
    assert.equal(el(numberId).disabled, true);
    const before = writes.length;
    el('settings-draft-save').click();
    await settle();
    assert.equal(writes.length, before, 'disabled controls must not hide an invalid pending number');
    el('settings-draft-restore').click();
  }

  const context = el('setting-MAX_CONTEXT_MESSAGES');
  context.value = '';
  emit(context, 'input');
  assert.equal(el('settings-draft-banner').hidden, false);
  assert.equal(context.disabled, false, 'empty default inputs must remain editable');
  el('settings-draft-restore').click();
  assert.equal(el('setting-MAX_CONTEXT_MESSAGES').value, '20');
  el('setting-MAX_CONTEXT_MESSAGES').value = '';
  emit(el('setting-MAX_CONTEXT_MESSAGES'), 'input');
  fail = true;
  el('settings-draft-save').click();
  await settle();
  assert.equal(writes.at(-1)?.find(({ key }) => key === 'MAX_CONTEXT_MESSAGES')?.value, null, 'empty numeric input must clear its override');
  assert.equal(el('setting-MAX_CONTEXT_MESSAGES').value, '', 'failed saves retain the empty draft');
  assert.equal(el('settings-draft-banner').hidden, false);
  fail = false;
  el('settings-draft-save').click();
  await settle();
  assert.equal(el('setting-MAX_CONTEXT_MESSAGES').value, '');
  assert.equal(el('setting-MAX_CONTEXT_MESSAGES').placeholder, '50');
  assert.equal(el('settings-draft-banner').hidden, true);

  for (const [id, key, fallback] of [
    ['quote-trace-depth', 'QUOTE_TRACE_DEPTH', '5'],
    ['proactive-reply-number', 'PROACTIVE_REPLY_PROBABILITY', '0.01'],
    ['bot-loop-max-turns', 'BOT_LOOP_MAX_TURNS', '3'],
    ['sticker-activity-number', 'STICKER_ACTIVITY', '0'],
  ]) {
    el(id).value = '';
    emit(el(id), 'input');
    el('settings-draft-save').click();
    await settle();
    assert.equal(writes.at(-1)?.find((change) => change.key === key)?.value, null);
    assert.equal(el(id).value, '');
    assert.equal(el(id).placeholder, fallback);
  }
  assert.equal(el('proactive-reply-cb').checked, true);
  assert.equal(el('proactive-reply-slider').value, '0.01', 'empty enabled probability uses the actual runtime default');
  for (const [id, key] of [
    ['setting-SECURITY_CONTROL_MODE', 'SECURITY_CONTROL_MODE'],
    ['bot-loop-mode', 'BOT_LOOP_MODE'], ['sticker-activity-mode', 'STICKER_ACTIVITY_MODE'],
  ]) {
    el(id).value = '';
    emit(el(id), 'change');
    el('settings-draft-save').click();
    await settle();
    assert.equal(writes.at(-1)?.find((change) => change.key === key)?.value, null);
    assert.equal(el(id).value, '');
    assert.equal(el(id).dataset.default, 'true');
  }

  assert.equal(el('sticker-confirm-cb').checked, true, 'ENABLE_STICKER_CONFIRM loads into toggle');
  el('sticker-confirm-cb').checked = false;
  emit(el('sticker-confirm-cb'), 'change');
  assert.equal(el('settings-draft-banner').hidden, false, 'toggling sticker confirm marks settings dirty');
  el('settings-draft-save').click();
  await settle();
  assert.equal(writes.at(-1)?.find((change) => change.key === 'ENABLE_STICKER_CONFIRM')?.value, 'false');

  const malformed = el('setting-MAX_CONTEXT_MESSAGES');
  malformed.value = '';
  Object.defineProperty(malformed.validity, 'badInput', {
    configurable: true,
    get: () => true,
  });
  emit(malformed, 'input');
  assert.equal(el('settings-draft-banner').hidden, false, 'malformed numeric text remains a draft even when the browser value is empty');
  const beforeMalformed = writes.length;
  el('settings-draft-save').click();
  await settle();
  assert.equal(writes.length, beforeMalformed, 'malformed numeric text must not be saved as a default');
  el('settings-draft-restore').click();

  el('extra-env-key').value = 'SYNTHETIC_TOKEN';
  el('extra-env-value').value = 'example';
  el('extra-env-add').click();
  assert.equal(extraWrites.length, 0, 'adding extra env must only stage a draft');
  el('settings-draft-restore').click();
  assert.equal(extraWrites.length, 0);
  el('extra-env-key').value = 'SYNTHETIC_TOKEN';
  el('extra-env-value').value = 'example';
  toggle.checked = true;
  emit(toggle, 'change');
  holdExtra = true;
  const beforeLeaving = writes.length;
  el('settings-draft-save').click();
  await settle();
  assert.equal(extraWrites.length, 1, 'top save also includes an unfinished extra env composer');
  cleanup();
  assert.equal(pageSignal?.aborted, true);
  releaseExtra?.();
  await settle();
  assert.equal(writes.length, beforeLeaving, 'leaving stops later requests in the save sequence');
  cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
  await settle();
  assert.equal(el('settings-draft-banner').hidden, true, 'returning does not recover discarded page drafts');
  assert.equal(el('group-at-cb').checked, false);
  cleanup();

  holdExtra = false;
  for (const storedProbability of ['0', '-0.1', 'invalid', 'NaN', 'Infinity', '0x1', '', '0.42', ' 0.42 ']) {
    values = values.map((item) => item.key === 'ENABLE_PROACTIVE_REPLY'
      ? { ...item, value: 'false' }
      : item.key === 'PROACTIVE_REPLY_PROBABILITY' ? { ...item, value: storedProbability } : item);
    cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
    await settle();
    assert.equal(el('proactive-reply-cb').checked, false);
    const before = writes.length;
    const needsDefault = storedProbability !== '' && storedProbability.trim() !== '0.42';
    el('proactive-reply-cb').checked = true;
    emit(el('proactive-reply-cb'), 'change');
    assert.equal(writes.length, before, 'normalizing a legacy probability must remain a local draft');
    assert.equal(el('proactive-reply-number').value, needsDefault ? '' : storedProbability.trim());
    assert.equal(el('proactive-reply-number').placeholder, '0.01');
    if (storedProbability === '0') {
      el('settings-draft-restore').click();
      assert.equal(el('proactive-reply-cb').checked, false);
      assert.equal(el('proactive-reply-number').value, '0');
      el('proactive-reply-cb').checked = true;
      emit(el('proactive-reply-cb'), 'change');
      fail = true;
      el('settings-draft-save').click();
      await settle();
      assert.equal(el('settings-draft-banner').hidden, false);
      assert.equal(el('proactive-reply-number').value, '');
      assert.equal(values.find(({ key }) => key === 'PROACTIVE_REPLY_PROBABILITY')?.value, '0');
      fail = false;
    }
    el('settings-draft-save').click();
    await settle();
    const saved = writes.at(-1)!;
    assert.equal(saved.find(({ key }) => key === 'ENABLE_PROACTIVE_REPLY')?.value, 'true');
    assert.equal(saved.find(({ key }) => key === 'PROACTIVE_REPLY_PROBABILITY')?.value, needsDefault ? null : undefined);
    assert.equal(values.find(({ key }) => key === 'PROACTIVE_REPLY_PROBABILITY')?.value, needsDefault ? '' : storedProbability);
    assert.equal(el('proactive-reply-cb').checked, true);
    assert.equal(el('proactive-reply-number').value, needsDefault ? '' : storedProbability.trim());
    cleanup();
  }

  values = values.map((item) => item.key === 'ENABLE_PROACTIVE_REPLY'
    ? { ...item, value: 'false' }
    : item.key === 'PROACTIVE_REPLY_PROBABILITY' ? { ...item, value: '0.42' } : item);
  cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
  await settle();
  el('proactive-reply-cb').checked = true;
  emit(el('proactive-reply-cb'), 'change');
  el('proactive-reply-number').value = '0';
  emit(el('proactive-reply-number'), 'input');
  el('proactive-reply-cb').checked = false;
  emit(el('proactive-reply-cb'), 'change');
  el('proactive-reply-cb').checked = true;
  emit(el('proactive-reply-cb'), 'change');
  assert.equal(el('proactive-reply-number').value, '0', 'enabling must preserve an invalid unsaved edit for correction');
  const beforeEditedProbability = writes.length;
  el('settings-draft-save').click();
  await settle();
  assert.equal(writes.length, beforeEditedProbability, 'an invalid unsaved probability must still block saving');
  cleanup();

  for (const storedValue of ['', 'false', 'true']) {
    values = [
      { key: 'SANDBOX_ENABLED', value: storedValue, isSecret: false },
      { key: 'ACTIONSCAT_ENABLED', value: 'true', isSecret: false },
    ];
    cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
    await settle();
    assert.equal(root.querySelector('#setting-ACTIONSCAT_ENABLED'), null, 'ActionsCat settings must be hidden in frontend');
    assert.equal(el('settings-form').innerHTML.includes('ActionsCat'), false, 'ActionsCat group must be hidden in frontend');
    const enabled = storedValue === 'true';
    const switchControl = el('setting-SANDBOX_ENABLED');
    assert.equal(switchControl.type, 'checkbox', 'Sandbox must use a switch in the new form');
    assert.equal(switchControl.checked, enabled, 'Sandbox display must match stored setting value');
    assert.match(el('settings-form').innerHTML, /启用隔离命令执行/);
    assert.match(el('settings-form').innerHTML, /全局共享 · 仅更改此项时保留实例运行时/);
    const before = writes.length;
    switchControl.checked = !enabled;
    emit(switchControl, 'change');
    assert.equal(writes.length, before, 'switch edits must remain in the new local draft');
    assert.equal(el('settings-draft-banner').hidden, false);
    el('settings-draft-restore').click();
    assert.equal(el('setting-SANDBOX_ENABLED').checked, enabled, 'restore must revert switch edits');
    el('setting-SANDBOX_ENABLED').checked = !enabled;
    emit(el('setting-SANDBOX_ENABLED'), 'change');
    el('settings-draft-save').click();
    await settle();
    assert.equal(writes.length, before + 1);
    assert.deepEqual(writes.at(-1), [{ key: 'SANDBOX_ENABLED', value: enabled ? 'false' : 'true', isSecret: false }]);
    assert.equal(el('setting-SANDBOX_ENABLED').checked, !enabled, 'saved state must remain visible');
    assert.equal(el('settings-draft-banner').hidden, true);
    cleanup();
  }

  values = [
    { key: 'LISTEN_ADDR', value: '127.0.0.1:11024', isSecret: false },
    { key: 'WS_LISTEN_ADDR', value: '127.0.0.1:11023', isSecret: false },
    { key: 'TIME_SLEEP_TIMEOUT_SECONDS', value: '60', isSecret: false },
  ];
  cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
  await settle();
  const lifecycleText = (key: string) => root.querySelector(`[data-setting-row="${key}"]`)!.textContent;
  assert.match(lifecycleText('LISTEN_ADDR'), /仅更改此项时保留实例运行时.*管理面会重新绑定监听地址/s);
  assert.match(lifecycleText('WS_LISTEN_ADDR'), /保存时重载各实例.*重新绑定适配器监听地址/s);
  assert.match(lifecycleText('TIME_SLEEP_TIMEOUT_SECONDS'), /保存时重载实例/);
  cleanup();

  values = [
    { key: 'ENABLE_POKE', value: '', isSecret: false },
    { key: 'POKE_CUSTOM_TEXT', value: '', isSecret: false },
    { key: 'POKE_COOLDOWN_SECONDS', value: '', isSecret: false },
  ];
  cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
  await settle();
  assert.equal(el('poke-enabled').checked, false);
  assert.equal(el('poke-custom-text').placeholder, '的...');
  assert.equal(el('poke-cooldown').placeholder, '30');
  assert.equal(el('poke-custom-text').disabled, true);
  assert.equal(el('poke-preview').textContent, '发送预览：user:（用户戳了戳你）');
  const beforePoke = writes.length;
  el('poke-enabled').checked = true;
  emit(el('poke-enabled'), 'change');
  assert.equal(el('poke-custom-text').disabled, false);
  el('poke-custom-text').value = '的耳朵<script>';
  emit(el('poke-custom-text'), 'input');
  el('poke-cooldown').value = '15';
  emit(el('poke-cooldown'), 'input');
  assert.equal(writes.length, beforePoke, 'poke edits stay in the draft');
  assert.equal(el('poke-preview').textContent, '发送预览：user:（用户戳了戳你 的耳朵<script>）');
  el('settings-draft-save').click();
  await settle();
  assert.deepEqual(writes.at(-1), [
    { key: 'ENABLE_POKE', value: 'true', isSecret: false },
    { key: 'POKE_CUSTOM_TEXT', value: '的耳朵<script>', isSecret: false },
    { key: 'POKE_COOLDOWN_SECONDS', value: '15', isSecret: false },
  ]);
  el('poke-custom-text').value = '';
  emit(el('poke-custom-text'), 'input');
  el('poke-cooldown').value = '';
  emit(el('poke-cooldown'), 'input');
  el('settings-draft-restore').click();
  assert.equal(el('poke-custom-text').value, '的耳朵<script>');
  el('poke-custom-text').value = '';
  emit(el('poke-custom-text'), 'input');
  el('poke-cooldown').value = '';
  emit(el('poke-cooldown'), 'input');
  el('settings-draft-save').click();
  await settle();
  assert.deepEqual(writes.at(-1), [
    { key: 'POKE_CUSTOM_TEXT', value: null, isSecret: false },
    { key: 'POKE_COOLDOWN_SECONDS', value: null, isSecret: false },
  ]);
  assert.equal(el('poke-preview').textContent, '发送预览：user:（用户戳了戳你）');
  const beforeInvalidPoke = writes.length;
  el('poke-cooldown').value = '-1';
  emit(el('poke-cooldown'), 'input');
  el('settings-draft-save').click();
  await settle();
  assert.equal(writes.length, beforeInvalidPoke, 'invalid cooldown blocks save');
  cleanup();

  const probabilitiesKey = 'PROACTIVE_REPLY_GROUP_PROBABILITIES';
  values = [
    { key: 'ENABLE_PROACTIVE_REPLY', value: 'true', isSecret: false },
    { key: 'PROACTIVE_REPLY_PROBABILITY', value: '0.05', isSecret: false },
    { key: 'ENABLE_PROACTIVE_REPLY_WHITELIST', value: 'true', isSecret: false },
    { key: 'PROACTIVE_REPLY_GROUP_WHITELIST', value: 'synthetic,telegram:synthetic,qq:other', isSecret: false },
    { key: probabilitiesKey, value: '{"telegram:synthetic":0.38}', isSecret: false },
  ];
  cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
  await settle();
  const groupTags = () => el('proactive-whitelist-tags');
  const groupButton = (id: string) =>
    Array.from(groupTags().querySelectorAll('[data-group-probability]')).find(
      (button) => button.dataset.groupProbability === id,
    )!;
  const openProbability = (id: string) => { groupButton(id).click(); return dialogs.at(-1)!; };
  const dialogEl = (dialog: HTMLDialogElement, id: string) =>
    dialog.querySelector('#group-probability-' + id)!;
  const storedProbabilities = () => JSON.parse(values.find(({ key }) => key === probabilitiesKey)!.value || '{}');
  assert.match(groupTags().innerHTML, />0.38<\/span>/);
  assert.equal(groupTags().querySelectorAll('[data-group-probability]').length, 3);
  let dialog = openProbability('synthetic');
  assert.equal(dialogEl(dialog, 'input').value, '0.05');
  dialogEl(dialog, 'input').value = '0.25';
  const beforeGroupEdit = writes.length;
  dialogEl(dialog, 'confirm').click();
  assert.equal(!dialog.open, true);
  assert.equal(writes.length, beforeGroupEdit, 'confirm only stages a draft');
  assert.match(groupTags().innerHTML, />0.25<\/span>/);
  assert.match(groupTags().innerHTML, />0.38<\/span>/);
  assert.equal(el('settings-draft-banner').hidden, false);
  el('settings-draft-restore').click();
  assert.doesNotMatch(groupTags().innerHTML, />0.25<\/span>/);
  assert.equal(el('settings-draft-banner').hidden, true);

  dialog = openProbability('synthetic');
  dialogEl(dialog, 'input').value = '0.8';
  emit(dialog, 'cancel');
  assert.equal(!dialog.open, true);
  assert.equal(el('settings-draft-banner').hidden, true, 'cancel must not edit the draft');

  for (const [raw, expected] of [['0.25', 0.25], ['-0.5', 0.01], ['2', 1], ['bad', 0.01], ['', 0.01], ['NaN', 0.01], ['0.3tail', 0.01], ['0', 0], ['0.001', 0.001]] as const) {
    dialog = openProbability('synthetic');
    dialogEl(dialog, 'input').value = raw;
    emit(dialogEl(dialog, 'input'), 'keydown', { key: 'Enter', isComposing: false });
    assert.match(groupTags().innerHTML, new RegExp(`>${String(expected).replace('.', '\\.')}<\\/span>`));
    fail = raw === '0.25';
    el('settings-draft-save').click();
    await settle();
    if (fail) {
      assert.equal(storedProbabilities()['qq:synthetic'], undefined);
      assert.equal(el('settings-draft-banner').hidden, false, 'failed save must retain the override draft');
      fail = false;
      el('settings-draft-save').click();
      await settle();
    }
    assert.equal(storedProbabilities()['qq:synthetic'], expected);
    assert.equal(storedProbabilities()['telegram:synthetic'], 0.38, 'same-ID platform config must be preserved');
    assert.equal(el('settings-draft-banner').hidden, true);
  }
  dialog = openProbability('synthetic');
  dialogEl(dialog, 'reset').click();
  assert.doesNotMatch(groupTags().innerHTML, />0.001<\/span>/);
  el('settings-draft-save').click();
  await settle();
  assert.deepEqual(storedProbabilities(), { 'telegram:synthetic': 0.38 });

  Array.from(groupTags().querySelectorAll('[data-group-id]'))
    .find((button) => button.dataset.groupId === 'telegram:synthetic')!
    .click();
  assert.doesNotMatch(groupTags().innerHTML, />0.38<\/span>/);
  el('settings-draft-restore').click();
  assert.match(groupTags().innerHTML, />0.38<\/span>/);
  Array.from(groupTags().querySelectorAll('[data-group-id]'))
    .find((button) => button.dataset.groupId === 'telegram:synthetic')!
    .click();
  el('settings-draft-save').click();
  await settle();
  assert.deepEqual(writes.at(-1)?.map(({ key, value }) => ({ key, value })), [
    { key: probabilitiesKey, value: null },
    { key: 'PROACTIVE_REPLY_GROUP_WHITELIST', value: 'synthetic,qq:other' },
  ], 'removal must save the group and override together');
  dialog = openProbability('synthetic');
  cleanup();
  assert.equal(!dialog.open, true, 'leaving the page must close its dialog');
  dialogEl(dialog, 'input').value = '0.99';
  dialogEl(dialog, 'confirm').click();
  assert.deepEqual(storedProbabilities(), {}, 'closed instance cannot be edited through a stale dialog');

  values = values.map((item) => item.key === probabilitiesKey ? { ...item, value: 'broken' } : item);
  cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
  await settle();
  const dialogsBeforeMalformed = dialogs.length;
  groupButton('synthetic').click();
  assert.equal(dialogs.length, dialogsBeforeMalformed, 'malformed stored config must not silently lose other group values');
  assert.match(errors.at(-1)!, /无法编辑群聊概率/);
  cleanup();

  values = values.filter((item) => item.key !== probabilitiesKey && item.key !== 'ENABLE_THINKING_STATUS');
  values.push({ key: 'ENABLE_MULTI_SEGMENT_REPLY', value: '', isSecret: false });
  values.push({ key: 'ENABLE_THINKING_STATUS', value: '', isSecret: false });
  cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
  await settle();
  const multiSegment = el('multi-segment-reply-cb');
  assert.equal(multiSegment.checked, false, 'multi-segment replies default off');
  const beforeMultiSegment = writes.length;
  multiSegment.checked = true;
  emit(multiSegment, 'change');
  assert.equal(writes.length, beforeMultiSegment, 'multi-segment toggle stages a draft');
  el('settings-draft-restore').click();
  assert.equal(multiSegment.checked, false);
  multiSegment.checked = true;
  emit(multiSegment, 'change');
  el('settings-draft-save').click();
  await settle();
  assert.equal(writes.at(-1)?.find((item) => item.key === 'ENABLE_MULTI_SEGMENT_REPLY')?.value, 'true');
  el('backend-refresh-btn').click();
  await settle();
  assert.equal(multiSegment.checked, true, 'saved multi-segment switch reloads');
  multiSegment.checked = false;
  emit(multiSegment, 'change');
  el('settings-draft-save').click();
  await settle();
  assert.equal(writes.at(-1)?.find((item) => item.key === 'ENABLE_MULTI_SEGMENT_REPLY')?.value, 'false');
  const maxSegments = el('multi-segment-max-segments');
  assert.equal(maxSegments.placeholder, '0', 'segment cap defaults to unlimited');
  const beforeInvalidSegmentLimit = writes.length;
  maxSegments.value = '1';
  emit(maxSegments, 'input');
  el('settings-draft-save').click();
  await settle();
  assert.equal(writes.length, beforeInvalidSegmentLimit, 'a one-segment limit must not reach the API');
  assert.match(errors.at(-1) ?? '', /分段消息上限不能为 1/u);
  assert.equal(el('settings-draft-banner').hidden, false, 'invalid segment limit remains in the draft');
  maxSegments.value = '2';
  emit(maxSegments, 'input');
  el('settings-draft-save').click();
  await settle();
  assert.equal(writes.at(-1)?.find((item) => item.key === 'MULTI_SEGMENT_REPLY_MAX_SEGMENTS')?.value, '2');
  assert.match(root.innerHTML, /当Bot开始思考轮次时，展示正在输入的标识。（QQ：对方正在输入……; Telegram：Typing…）/u);
  const thinkingToggle = el('thinking-status-cb');
  assert.equal(thinkingToggle.checked, true, 'unset thinking status defaults on');
  thinkingToggle.checked = false;
  emit(thinkingToggle, 'change');
  assert.equal(el('settings-draft-banner').hidden, false);
  el('settings-draft-restore').click();
  assert.equal(thinkingToggle.checked, true, 'discard restores default-on thinking status');
  thinkingToggle.checked = false;
  emit(thinkingToggle, 'change');
  el('settings-draft-save').click();
  await settle();
  assert.ok(writes.at(-1)?.some(({ key, value }) => key === 'ENABLE_THINKING_STATUS' && value === 'false'));
  assert.equal(el('thinking-status-cb').checked, false, 'explicit opt-out remains off');
  thinkingToggle.checked = true;
  emit(thinkingToggle, 'change');
  el('settings-draft-save').click();
  await settle();
  assert.ok(writes.at(-1)?.some(({ key, value }) => key === 'ENABLE_THINKING_STATUS' && value === 'true'));
  assert.equal(el('thinking-status-cb').checked, true, 'saved opt-in reloads');
  cleanup();

  values = [
    { key: 'SANDBOX_ALLOW_NETWORK', value: '', isSecret: false },
    { key: 'SANDBOX_SESSION_NAMESPACE', value: '', resetHint: 'frostagent', isSecret: false },
  ];
  cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
  await settle();
  const networkSwitch = () => el('setting-SANDBOX_ALLOW_NETWORK');
  const namespaceInput = () => el('setting-SANDBOX_SESSION_NAMESPACE');
  const beforeSandboxSave = writes.length;
  networkSwitch().checked = true;
  emit(networkSwitch(), 'change');
  for (const invalidNamespace of ['', '   ', ' frostagent ']) {
    namespaceInput().value = invalidNamespace;
    emit(namespaceInput(), 'input');
    el('settings-draft-save').click();
    await settle();
    assert.equal(writes.length, beforeSandboxSave, 'a shared sandbox namespace must not reach the API');
    assert.match(errors.at(-1) ?? '', /「允许沙箱联网」.*「沙箱会话命名空间」.*my-frostagent/u);
    assert.equal(el('settings-draft-banner').hidden, false);
  }

  namespaceInput().value = 'my-frostagent';
  emit(namespaceInput(), 'input');
  validationMessage = '请在「沙箱网关地址」填写有效的 HTTP 或 HTTPS 地址';
  el('settings-draft-save').click();
  await settle();
  assert.equal(errors.at(-1), `设置校验未通过，剩余更改仍保留在草稿中：${validationMessage}`);
  assert.equal(el('settings-draft-banner').hidden, false);
  validationMessage = '';
  networkFailure = true;
  el('settings-draft-save').click();
  await settle();
  assert.equal(errors.at(-1), '保存未完成，剩余更改仍保留在草稿中：synthetic network failure');
  assert.equal(el('settings-draft-banner').hidden, false);
  networkFailure = false;
  el('settings-draft-save').click();
  await settle();
  assert.deepEqual(writes.at(-1)?.map(({ key, value }) => ({ key, value })), [
    { key: 'SANDBOX_ALLOW_NETWORK', value: 'true' },
    { key: 'SANDBOX_SESSION_NAMESPACE', value: 'my-frostagent' },
  ]);
  assert.equal(el('settings-draft-banner').hidden, true);

  namespaceInput().value = '';
  emit(namespaceInput(), 'input');
  el('settings-draft-save').click();
  await settle();
  assert.equal(writes.length, beforeSandboxSave + 3, 'clearing the namespace alone must be rejected while networking is on');
  networkSwitch().checked = false;
  emit(networkSwitch(), 'change');
  el('settings-draft-save').click();
  await settle();
  assert.deepEqual(writes.at(-1)?.map(({ key, value }) => ({ key, value })), [
    { key: 'SANDBOX_SESSION_NAMESPACE', value: null },
    { key: 'SANDBOX_ALLOW_NETWORK', value: 'false' },
  ]);
  assert.equal(el('settings-draft-banner').hidden, true);
  cleanup();

  values = [
    { key: 'SANDBOX_ALLOW_NETWORK', value: 'yes', isSecret: false },
    { key: 'SANDBOX_SESSION_NAMESPACE', value: 'synthetic-installation', isSecret: false },
  ];
  cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
  await settle();
  assert.equal(networkSwitch().checked, true, 'the switch renders stored sandbox boolean aliases as enabled');
  const beforeAliasSave = writes.length;
  namespaceInput().value = '';
  emit(namespaceInput(), 'input');
  networkSwitch().checked = false;
  emit(networkSwitch(), 'change');
  el('settings-draft-save').click();
  await settle();
  assert.equal(writes.length, beforeAliasSave + 1, 'disabling a stored alias writes the draft exactly once');
  assert.deepEqual(writes.at(-1)?.map(({ key, value }) => ({ key, value })), [
    { key: 'SANDBOX_SESSION_NAMESPACE', value: null },
    { key: 'SANDBOX_ALLOW_NETWORK', value: 'false' },
  ]);
  assert.equal(el('settings-draft-banner').hidden, true);
  cleanup();

  values = [
    { key: 'SANDBOX_ALLOW_NETWORK', value: String.fromCodePoint(0xfeff) + 'true', isSecret: false },
    { key: 'SANDBOX_SESSION_NAMESPACE', value: 'synthetic-installation', isSecret: false },
  ];
  cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
  await settle();
  assert.equal(networkSwitch().checked, false, 'Go does not trim a leading BOM');
  const beforeBOMSave = writes.length;
  namespaceInput().value = '';
  emit(namespaceInput(), 'input');
  el('settings-draft-save').click();
  await settle();
  assert.equal(writes.length, beforeBOMSave + 1, 'clearing the namespace must not be blocked when Go parses networking as disabled');
  cleanup();

  for (const [storedValue, expected] of [[' On ', true], ['t', false], ['\u0085true', true], ['\ufefftrue', false]] as const) {
    values = [{ key: 'BILLING_HIDE_RECEIPT', value: storedValue, isSecret: false }];
    cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
    await settle();
    assert.equal(
      el('setting-BILLING_HIDE_RECEIPT').checked,
      expected,
      `BILLING_HIDE_RECEIPT=${JSON.stringify(storedValue)} must match Go truthy parsing`,
    );
    cleanup();
  }

  const draft = new SettingsDraft([{ key: 'BOT_NAME', value: 'old', isSecret: false }], [{ key: 'EMPTY', value: '' }]);
  values = [
    { key: 'CHAT_HISTORY_PRIVATE_ENABLED', value: '', isSecret: false },
    { key: 'CHAT_HISTORY_GROUP_WHITELIST', value: '', isSecret: false },
  ];
  cleanup = mountBackendSettingsPage(root as unknown as HTMLElement, api, extraAPI);
  await settle();
  assert.equal(el('setting-CHAT_HISTORY_PRIVATE_ENABLED').checked, true, 'unset private originals default on');
  assert.equal(el('setting-CHAT_HISTORY_GROUP_WHITELIST').value, '', 'group originals require an explicit whitelist');
  el('setting-CHAT_HISTORY_PRIVATE_ENABLED').checked = false;
  emit(el('setting-CHAT_HISTORY_PRIVATE_ENABLED'), 'change');
  el('setting-CHAT_HISTORY_GROUP_WHITELIST').value = 'qq:group:fixture-group';
  emit(el('setting-CHAT_HISTORY_GROUP_WHITELIST'), 'input');
  el('settings-draft-save').click();
  await settle();
  assert.ok(writes.at(-1)?.some(({ key, value }) => key === 'CHAT_HISTORY_PRIVATE_ENABLED' && value === 'false'));
  assert.ok(writes.at(-1)?.some(({ key, value }) => key === 'CHAT_HISTORY_GROUP_WHITELIST' && value === 'qq:group:fixture-group'));
  el('backend-refresh-btn').click();
  await settle();
  assert.equal(el('setting-CHAT_HISTORY_PRIVATE_ENABLED').checked, false, 'private opt-out survives reload');
  cleanup();
  draft.set('BOT_NAME', '');
  assert.equal(draft.pending()[0].value, null);
  draft.set('BOT_NAME', 'old');
  assert.equal(draft.dirty, false);
  draft.deleteExtra('EMPTY');
  assert.deepEqual(draft.extraChanges(), [{ key: 'EMPTY', value: null }], 'deleting an empty env value is still a change');
  draft.acknowledgeExtra('EMPTY', null);
  draft.set('BOT_NAME', 'new');
  draft.restore();
  assert.equal(draft.get('BOT_NAME'), 'old');
  assert.deepEqual(draft.extraEntries(), [], 'restore keeps already successful extra writes');
  const inherited = new SettingsDraft([{ key: 'SECURITY_GATEWAY_TIMEOUT', value: '50s', isSecret: false, isInherited: true }], []);
  assert.equal(inherited.get('SECURITY_GATEWAY_TIMEOUT'), '');
  inherited.set('SECURITY_GATEWAY_TIMEOUT', '35s');
  inherited.set('SECURITY_GATEWAY_TIMEOUT', '');
  assert.equal(inherited.dirty, false, 'clearing an unsaved inheritance override returns to the saved default');
  process.stdout.write('PASS: server settings draft, restore, failures, numeric validation and navigation cancellation\n');
} finally {
  dom.cleanup();
}
