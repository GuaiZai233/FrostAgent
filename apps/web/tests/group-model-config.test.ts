import assert from 'node:assert/strict';
import { createTestDOM, emit, query, settle } from './dom-fixture';
import { create } from '@bufbuild/protobuf';
import { ModelBindingMode, ModelRouterConfigurationSchema, ModelWorkload, type ModelRouterConfiguration } from '@frostagent/proto';
import { openGroupModelConfig } from '../src/components/group-model-config';
import { bindingOptions, groupWorkloads as workloads } from '../src/utils/model-bindings';
import { toast } from '../src/components/toast';

const dom = createTestDOM();
const { dialogs } = dom;
try {
  const errors: string[] = [];
  const successes: string[] = [];
  toast.error = (message) => { errors.push(message); };
  toast.success = (message) => { successes.push(message); };

  function fixture() {
    const active = create(ModelRouterConfigurationSchema, {
      version: 1, revision: 5n,
      endpoints: [{ id: 'endpoint', displayName: 'Endpoint <name>', enabled: true }],
      models: [{ id: 'model', displayName: 'Model <name>', endpointId: 'endpoint', upstreamModel: 'test-model', enabled: true }],
      globalBindings: [{ workload: ModelWorkload.DIALOGUE, mode: ModelBindingMode.MODEL, modelId: 'model' }],
      groupOverrides: [
        { platform: 'qq', groupId: '123', bindings: [{ workload: ModelWorkload.DIALOGUE, mode: ModelBindingMode.DISABLED }] },
        { platform: 'onebot', groupId: '456', bindings: [{ workload: ModelWorkload.VISION, mode: ModelBindingMode.DISABLED }] },
        { platform: 'telegram', groupId: '123', bindings: [{ workload: ModelWorkload.SUBAGENT, mode: ModelBindingMode.DISABLED }] },
      ],
    });
    const draft = structuredClone(active);
    draft.globalBindings = [];
    draft.groupOverrides[1].bindings = [];
    const calls: string[] = [];
    const saved: ModelRouterConfiguration[] = [];
    let refreshed = 0;
    const state = { loadError: '', saveError: '', publishError: '',
      loadGate: Promise.resolve(), saveGate: Promise.resolve(), publishGate: Promise.resolve() };
    const api = {
      async getModelRouterState() {
        calls.push('load');
        await state.loadGate;
        return { active, draft, loadError: state.loadError, hasDraftSecretChanges: true };
      },
      async saveModelRouterDraft(configuration: ModelRouterConfiguration) {
        calls.push('save');
        saved.push(structuredClone(configuration));
        await state.saveGate;
        return { success: !state.saveError, error: state.saveError, draft: configuration };
      },
      async publishModelRouter(expected: ModelRouterConfiguration) {
        calls.push('publish');
        assert.deepEqual(expected, saved.at(-1), 'group publication did not bind to its saved configuration');
        await state.publishGate;
        return { success: !state.publishError, error: state.publishError, active: saved.at(-1) };
      },
    } as unknown as Parameters<typeof openGroupModelConfig>[2];
    const open = (platform = 'onebot', groupId = '123') => {
      const cleanup = openGroupModelConfig(platform, groupId, api, () => { refreshed++; });
      const dialog = dialogs.at(-1)!;
      const body = query(dialog, '.dialog-body');
      const button = query(dialog, '#group-model-publish');
      return { cleanup, dialog, body, button };
    };
    return { active, saved, calls, state, open, get refreshed() { return refreshed; } };
  }

  const flush = settle;

  {
    const { active } = fixture();
    active.endpoints[0].displayName = 'team';
    active.endpoints.push({ ...active.endpoints[0], id: 'relay', displayName: 'team/relay' });
    active.models[0].displayName = 'relay/flash';
    active.models[0].upstreamModel = 'flash';
    active.models.push({ ...active.models[0], id: 'other', endpointId: 'relay', displayName: 'flash' });
    const select = document.createElement('select');
    select.innerHTML = bindingOptions(active, undefined, false, '', false);
    assert.deepEqual(Array.from(select.options, (item) => item.textContent), ['team/relay/flash · flash', '"team/relay"/flash']);
  }

  {
    const { active } = fixture();
    active.endpoints[0].displayName = 'Team A';
    active.endpoints.push({ ...active.endpoints[0], id: 'other', displayName: 'Team  A' });
    const flash = { ...active.models[0], displayName: 'Flash', upstreamModel: 'fast' };
    active.models = [
      flash,
      { ...flash, id: 'relay', endpointId: 'other' },
      { ...flash, id: 'alias', displayName: 'Flash · fast', upstreamModel: 'Flash · fast' },
      { ...flash, id: 'unique', displayName: 'Pro' },
    ];
    const select = document.createElement('select');
    select.innerHTML = bindingOptions(active, active.globalBindings[0], false, '', false);
    assert.equal(select.value, 'model:model');
    assert.deepEqual(Array.from(select.options, (item) => [item.text, item.value]), [
      ['Team A/Flash · fast [model]', 'model:model'],
      ['Team A/Flash · fast [relay]', 'model:relay'],
      ['Team A/Flash · fast [alias]', 'model:alias'],
      ['Team A/Pro · fast', 'model:unique'],
    ]);
    const reserved = 'Flash · fast [model]';
    active.models.push({ ...flash, id: 'reserved', displayName: reserved, upstreamModel: reserved });
    select.innerHTML = bindingOptions(active, undefined, false, '', false);
    assert.equal(new Set(Array.from(select.options, (item) => item.text)).size, active.models.length);
  }

  {
    const f = fixture();
    f.active.endpoints.push({ ...f.active.endpoints[0], id: 'second', displayName: 'Relay' });
    f.active.models.push({ ...f.active.models[0], id: 'second-model', endpointId: 'second' });
    const { dialog, body, button } = f.open('onebot');
    await flush();
    const selects = Array.from(
      body.querySelectorAll<HTMLSelectElement>('.group-model-binding'),
    );
    assert.equal(selects.length, 7);
    assert.equal(selects[0].value, 'disabled', 'QQ platform aliases must restore the existing group binding');
    assert.equal(selects[1].value, 'inherit');
    assert.match(body.innerHTML, /Endpoint &lt;name&gt;\/Model &lt;name&gt; · test-model/);
    assert.match(body.innerHTML, /Relay\/Model &lt;name&gt; · test-model/);
    for (const workload of workloads) {
      const select = selects.find((item) => Number(item.dataset.workload) === workload.value)!;
      const globalOptions = bindingOptions(f.active, undefined, false, '继承实例默认', workload.value !== ModelWorkload.REFLECTION, workload.value !== ModelWorkload.DIALOGUE && workload.value !== ModelWorkload.EMBEDDING);
      assert.equal(/value="follow-dialogue"/.test(select.innerHTML), /value="follow-dialogue"/.test(globalOptions));
      assert.equal(/value="disabled"/.test(select.innerHTML), workload.value===ModelWorkload.EMBEDDING ? false : /value="disabled"/.test(globalOptions));
      assert.match(select.innerHTML, /value="model:model"/);
    }
    selects[0].value = 'model:second-model';
    selects[1].value = 'follow-dialogue';
    selects[2].value = 'disabled';
    button.click();
    await flush();
    assert.deepEqual(f.calls, ['load', 'save', 'publish']);
    assert.deepEqual(f.saved[0].globalBindings, f.active.globalBindings, 'unrelated draft defaults were published');
    assert.deepEqual(f.saved[0].groupOverrides.slice(1), f.active.groupOverrides.slice(1), 'other group routes changed');
    assert.deepEqual(f.saved[0].models, f.active.models);
    assert.deepEqual(f.saved[0].endpoints, f.active.endpoints);
    assert.equal(f.saved[0].revision, 5n);
    assert.equal(f.saved[0].groupOverrides.length, 3, 'platform alias created a duplicate group');
    assert.equal(f.saved[0].groupOverrides[0].platform, 'qq');
    assert.equal(f.saved[0].groupOverrides[0].bindings[0].modelId, 'second-model');
    assert.equal(f.saved[0].groupOverrides[0].bindings[1].mode, ModelBindingMode.FOLLOW_DIALOGUE);
    assert.equal(!dialog.open, true);
    assert.equal(f.refreshed, 1);
    assert.equal(successes.at(-1), '群级模型配置已发布');
  }

  {
    const f = fixture();
    const { dialog, body, button } = f.open();
    await flush();
    body.querySelectorAll('.group-model-binding').forEach((select) => { select.value = 'inherit'; });
    f.state.publishError = 'publish unavailable';
    button.click();
    await flush();
    assert.equal(!dialog.open, false);
    assert.equal(button.disabled, false);
    assert.ok(
      Array.from(
        dialog.querySelectorAll<HTMLButtonElement>('.dialog-close-btn'),
      ).every((item) => !item.disabled),
      'failed publication left dismissal disabled',
    );
    assert.equal(f.refreshed, 0);
    assert.match(errors.at(-1) || '', /publish unavailable/);
    f.state.publishError = '';
    button.click();
    await flush();
    assert.deepEqual(f.saved[1].groupOverrides, f.active.groupOverrides.slice(1), 'retry removed an unrelated group');
    assert.equal(f.refreshed, 1);
  }

  {
    const f = fixture();
    const { button } = f.open('telegram', '789');
    await flush();
    f.state.saveError = 'stale revision';
    button.click();
    await flush();
    assert.deepEqual(f.calls, ['load', 'save']);
    assert.equal(f.refreshed, 0);
    assert.equal(button.disabled, false);
    assert.match(errors.at(-1) || '', /stale revision/);
  }

  {
    const f = fixture();
    const { body, button } = f.open('telegram', '789');
    await flush();
    body.querySelectorAll('.group-model-binding')[0].value = 'model:model';
    button.click();
    await flush();
    assert.equal(f.saved[0].groupOverrides.at(-1)?.platform, 'telegram');
    assert.equal(f.saved[0].groupOverrides.at(-1)?.groupId, '789');
    assert.deepEqual(f.saved[0].groupOverrides.slice(0, 3), f.active.groupOverrides);
  }

  {
    const f = fixture();
    f.state.loadError = 'configuration unavailable';
    const { button, cleanup } = f.open();
    await flush();
    assert.equal(button.disabled, true);
    assert.deepEqual(f.calls, ['load']);
    assert.match(errors.at(-1) || '', /configuration unavailable/);
    cleanup();
  }

  {
    const f = fixture();
    let release!: () => void;
    f.state.loadGate = new Promise((resolve) => { release = resolve; });
    const { cleanup, body, dialog } = f.open();
    cleanup();
    release();
    await flush();
    assert.equal(!dialog.open, true);
    assert.doesNotMatch(body.innerHTML, /group-model-binding/);
  }

  {
    const f = fixture();
    const { button, cleanup } = f.open();
    await flush();
    let release!: () => void;
    f.state.saveGate = new Promise((resolve) => { release = resolve; });
    button.click();
    button.click();
    await flush();
    assert.deepEqual(f.calls, ['load', 'save'], 'duplicate clicks started another save');
    cleanup();
    release();
    await flush();
    assert.deepEqual(f.calls, ['load', 'save'], 'closed dialog published a stale edit');
    assert.equal(f.refreshed, 0);
  }

  {
    const f = fixture();
    const first = f.open();
    await flush();
    let release!: () => void;
    f.state.saveGate = new Promise((resolve) => { release = resolve; });
    first.body.querySelectorAll('.group-model-binding')[0].value = 'model:model';
    first.button.click();
    await flush();
    first.cleanup();
    const second = f.open('telegram', '789');
    await flush();
    second.body.querySelectorAll('.group-model-binding')[0].value = 'model:model';
    f.state.saveGate = Promise.resolve();
    second.button.click();
    await flush();
    assert.deepEqual(f.calls, ['load', 'save', 'load'], 'reopened dialog overtook an unfinished save');
    release();
    await flush();
    assert.deepEqual(f.calls, ['load', 'save', 'load', 'save', 'publish']);
    assert.deepEqual(f.saved[1].groupOverrides[0], f.active.groupOverrides[0], 'closed dialog edit leaked into the next publication');
    assert.equal(f.saved[1].groupOverrides.at(-1)?.groupId, '789');
    assert.equal(f.refreshed, 1);
  }

  for (const failure of [false, true]) {
    const f = fixture();
    const { dialog, button } = f.open();
    await flush();
    let release!: () => void;
    f.state.publishGate = new Promise((resolve) => { release = resolve; });
    f.state.publishError = failure ? 'publication rejected' : '';
    button.click();
    await flush();
    assert.deepEqual(f.calls, ['load', 'save', 'publish']);
    assert.equal(button.textContent, '发布中...');
    for (const dismissButton of dialog.querySelectorAll('.dialog-close-btn')) {
      assert.equal(dismissButton.disabled, true);
      dismissButton.click();
      assert.equal(
        !dialog.open,
        false,
        'a button dismissed the in-flight publication',
      );
    }
    const escape = new Event('cancel', { cancelable: true });
    dialog.dispatchEvent(escape);
    assert.equal(escape.defaultPrevented, true);
    assert.equal(
      !dialog.open,
      false,
      'Escape dismissed the in-flight publication',
    );
    emit(dialog, 'click', { clientX: -1, clientY: -1 });
    assert.equal(
      !dialog.open,
      false,
      'backdrop dismissed the in-flight publication',
    );
    release();
    await flush();
    if (failure) {
      assert.equal(!dialog.open, false);
      assert.equal(f.refreshed, 0);
      assert.match(errors.at(-1) || '', /publication rejected/);
      assert.ok(
        Array.from(
          dialog.querySelectorAll<HTMLButtonElement>('.dialog-close-btn'),
        ).every((item) => !item.disabled),
      );
      query(dialog, '.dialog-close-btn').click();
      assert.equal(
        !dialog.open,
        true,
        'failed publication could not be dismissed',
      );
    } else {
      assert.equal(!dialog.open, true);
      assert.equal(f.refreshed, 1, 'publication success did not refresh the context');
      assert.equal(successes.at(-1), '群级模型配置已发布');
      const next = f.open('telegram', '789');
      await flush();
      assert.equal(next.button.disabled, false, 'completed publication blocked a new dialog');
      next.cleanup();
    }
  }

  {
    const f = fixture();
    const { dialog, button, cleanup } = f.open();
    await flush();
    let release!: () => void;
    f.state.publishGate = new Promise((resolve) => { release = resolve; });
    button.click();
    await flush();
    const successCount = successes.length;
    cleanup();
    assert.equal(
      !dialog.open,
      true,
      'page teardown left a busy dialog mounted',
    );
    release();
    await flush();
    assert.equal(f.refreshed, 0, 'unmounted page refreshed through an old publication');
    assert.equal(successes.length, successCount);
  }
} finally {
  dom.cleanup();
}

process.stdout.write('PASS: inline group model options, isolated publication, retry, and lifecycle guards\n');
