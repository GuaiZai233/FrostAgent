import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { resolve } from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';
import { create } from '@bufbuild/protobuf';
import { ModelRouterConfigurationSchema, type ModelRouterConfiguration } from '@frostagent/proto';
import { createModelRouterEditorAPI } from '../src/api/model-router-editor';
import { toast } from '../src/components/toast';
import { mountModelRouterPage } from '../src/pages/model-router';

const { JSDOM } = createRequire(resolve('package.json'))('jsdom');
const dom = new JSDOM('<!doctype html><html><body></body></html>', { url: 'https://console.invalid/' });
const previousGlobals = new Map(['window', 'document'].map((key) => [key, Object.getOwnPropertyDescriptor(globalThis, key)]));
Object.defineProperty(globalThis, 'window', { configurable: true, value: dom.window });
Object.defineProperty(globalThis, 'document', { configurable: true, value: dom.window.document });
dom.window.HTMLDialogElement.prototype.showModal = function () { this.setAttribute('open', ''); };
dom.window.HTMLDialogElement.prototype.close = function () { this.removeAttribute('open'); };
const errors: string[] = [];
const previousToast = { error: toast.error, success: toast.success };
toast.error = (message: string) => { errors.push(message); };
toast.success = () => undefined;
const settle = async () => { await delay(0); await delay(0); };
const click = (root: ParentNode, selector: string) => {
  const button = root.querySelector<HTMLButtonElement>(selector);
  assert.ok(button, `missing ${selector}`);
  button.click();
};

const upstreamDisplayNames = new Map([
  ['synthetic-model', 'Upstream <Label>'],
  ['same-name-model', 'same-name-model'],
]);

function fixture(
  initial = create(ModelRouterConfigurationSchema, { version: 1 }),
  upstreamModels = ['synthetic-model', 'unlabeled-model'],
  withInstance = false,
) {
  let active = structuredClone(initial);
  let draft = structuredClone(active);
  const storedKeys = new Map<string, string>();
  const draftKeys = new Map<string, string>();
  let releaseSecret: (() => void) | undefined;
  let releaseSave: (() => void) | undefined;
  let releaseList: (() => void) | undefined;
  let holdSecret = false;
  let holdSave = false;
  let holdList = false;
  let failSecret = false;
  let failSave = false;
  let loseSaveResponse = false;
  let publishes = 0;
  let tests = 0;
  const catalog = {
    async getModelRouterState() {
      return { active: structuredClone(active), draft: structuredClone(draft), loadError: '', hasDraftSecretChanges: draftKeys.size > 0 };
    },
    async saveModelRouterDraft(configuration: ModelRouterConfiguration) {
      if (holdSave) await new Promise<void>((resolve) => { releaseSave = resolve; });
      if (failSave) return { success: false, error: 'synthetic draft save failure' };
      draft = structuredClone(configuration);
      if (loseSaveResponse) throw new Error('synthetic lost save response');
      return { success: true, draft: structuredClone(draft), error: '' };
    },
    async setDraftEndpointSecret(endpointId: string, value: string) {
      assert.ok(draft.endpoints.some((endpoint) => endpoint.id === endpointId), 'secret was staged before its endpoint');
      if (holdSecret) await new Promise<void>((resolve) => { releaseSecret = resolve; });
      if (failSecret) return { success: false, configured: false, error: 'synthetic secret save failure' };
      draftKeys.set(endpointId, value);
      draft.endpoints.find((endpoint) => endpoint.id === endpointId)!.apiKeyConfigured = true;
      return { success: true, configured: true, error: '' };
    },
    async listUpstreamModels(endpointId: string) {
      if (holdList) await new Promise<void>((resolve) => { releaseList = resolve; });
      assert.equal(draftKeys.get(endpointId), 'synthetic-draft-key');
      assert.equal(draft.endpoints.find((endpoint) => endpoint.id === endpointId)?.baseUrl, 'https://provider.invalid/v1');
      return {
        models: upstreamModels,
        modelDetails: upstreamModels.map((id) => ({
          id,
          displayName: upstreamDisplayNames.get(id) ?? '',
        })),
        error: '',
      };
    },
    async inferModelCapabilities() { return { found: false, capabilities: [] }; },
    async testModel(modelId: string) {
      const model = draft.models.find((item) => item.id === modelId);
      assert.ok(model, 'preview could not see the unpublished model');
      assert.equal(draftKeys.get(model.endpointId) ?? storedKeys.get(model.endpointId), 'synthetic-draft-key', 'preview lost the configured key');
      tests++;
      return { success: true, content: 'Synthetic response', durationMs: 1n, error: '' };
    },
    async publishModelRouter() {
      active = structuredClone(draft);
      active.revision++;
      for (const [id, value] of draftKeys) storedKeys.set(id, value);
      draftKeys.clear();
      draft = structuredClone(active);
      publishes++;
      return { success: true, active: structuredClone(active), error: '' };
    },
  };
  type CatalogAPI = NonNullable<Parameters<typeof createModelRouterEditorAPI>[0]>;
  const routes = withInstance ? {
    async getModelRouterState() { return { active: create(ModelRouterConfigurationSchema, { version: 1 }), loadError: '' }; },
  } as CatalogAPI : undefined;
  const editor = () => createModelRouterEditorAPI(catalog as CatalogAPI, routes);
  const root = document.createElement('div');
  document.body.appendChild(root);
  let stop = mountModelRouterPage(root, editor());
  return {
    root, draftKeys, storedKeys,
    get draft() { return draft; },
    get publishes() { return publishes; },
    get tests() { return tests; },
    set holdSecret(value: boolean) { holdSecret = value; },
    set holdSave(value: boolean) { holdSave = value; },
    set holdList(value: boolean) { holdList = value; },
    set failSecret(value: boolean) { failSecret = value; },
    set failSave(value: boolean) { failSave = value; },
    set loseSaveResponse(value: boolean) { loseSaveResponse = value; },
    releaseSecret() { assert.ok(releaseSecret); releaseSecret(); },
    releaseSave() { assert.ok(releaseSave); releaseSave(); },
    releaseList() { assert.ok(releaseList); releaseList(); },
    advanceActiveRevision() { active.revision++; },
    remount() { stop(); stop = mountModelRouterPage(root, editor()); },
    dispose() { stop(); root.remove(); document.querySelectorAll('dialog').forEach((dialog) => dialog.remove()); },
  };
}

function fillEndpoint(root: HTMLElement) {
  click(root, '#add-endpoint');
  const dialog = document.querySelector<HTMLDialogElement>('dialog')!;
  dialog.querySelector<HTMLInputElement>('#endpoint-name')!.value = 'Draft provider';
  dialog.querySelector<HTMLInputElement>('#endpoint-url')!.value = 'https://provider.invalid';
  dialog.querySelector<HTMLInputElement>('#endpoint-key')!.value = 'synthetic-draft-key';
  return dialog;
}

try {
  {
    const f = fixture(create(ModelRouterConfigurationSchema, {
      version: 1,
      endpoints: [{ id: 'fixture-endpoint', displayName: 'Fixture provider', enabled: true, apiFormat: 'openai_chat_completions', baseUrl: 'https://provider.invalid/v1' }],
      models: [{ id: 'fixture-model', endpointId: 'fixture-endpoint', upstreamModel: 'qwen3.5-omni-plus', enabled: true, capabilities: [' STREAM '] }],
    }));
    await settle();
    assert.match(f.root.textContent ?? '', /官方模型路由器/);
    assert.equal(f.root.querySelector<HTMLButtonElement>('[data-action="test-model"]')!.disabled, true);
    click(f.root, '[data-action="edit-model"]');
    const dialog = document.querySelector<HTMLDialogElement>('dialog')!;
    await settle();
    assert.equal(dialog.querySelector<HTMLButtonElement>('#fetch-models')!.disabled, true);
    assert.equal(dialog.querySelector<HTMLInputElement>('.model-cap[value="stream"]')?.checked, true);
    dialog.querySelector<HTMLInputElement>('#model-name')!.value = 'Renamed fixture';
    click(dialog, '#model-confirm');
    await settle();
    assert.equal(dialog.isConnected, false);
    assert.equal(f.draft.models[0].displayName, 'Renamed fixture');
    assert.deepEqual(f.draft.models[0].capabilities, ['stream'], 'a display-name edit must keep the manual streaming opt-in');
    click(f.root, '#router-publish');
    await settle();
    assert.equal(f.publishes, 1, 'a catalog without an instance must remain editable');
    assert.equal(f.tests, 0);
    f.dispose();
  }

  {
    const upstreamModels = [
      'synthetic-model',
      'unlabeled-model',
      'same-name-model',
      ...Array.from({ length: 12 }, (_, index) => `synthetic-model-${index + 3}`),
    ];
    const f = fixture(undefined, upstreamModels, true);
    await settle();
    const endpointDialog = fillEndpoint(f.root);
    click(endpointDialog, '#endpoint-confirm');
    await settle();
    assert.equal(endpointDialog.isConnected, false);
    assert.equal(f.draftKeys.size, 1);
    assert.equal(f.storedKeys.size, 0, 'saving an endpoint must not publish its key');

    click(f.root, '[data-action="edit-endpoint"]');
    const editDialog = document.querySelector<HTMLDialogElement>('dialog')!;
    assert.equal(editDialog.querySelector<HTMLInputElement>('#endpoint-key')!.value, '', 'reopening must not reveal a staged key');
    editDialog.querySelector<HTMLInputElement>('#endpoint-url')!.value = 'https://provider.invalid/v1';
    click(editDialog, '#endpoint-confirm');
    await settle();
    assert.equal(f.draftKeys.size, 1, 'editing an unpublished endpoint with a blank key must preserve its staged key');

    click(f.root, '[data-action="add-model"]');
    const modelDialog = document.querySelector<HTMLDialogElement>('dialog')!;
    f.holdSave = true;
    f.holdList = true;
    click(modelDialog, '#fetch-models');
    await settle();
    click(modelDialog, '.dialog-close-btn');
    modelDialog.dispatchEvent(new dom.window.Event('cancel', { cancelable: true }));
    assert.equal(modelDialog.isConnected, true, 'the dialog must not expose the switch while its draft save is pending');
    f.holdSave = false;
    f.releaseSave();
    await settle();
    assert.equal(modelDialog.querySelector<HTMLButtonElement>('#model-confirm')!.disabled, true, 'model saving must wait for model-list draft synchronization');
    f.holdList = false;
    f.releaseList();
    await settle();
    assert.equal(modelDialog.querySelector<HTMLButtonElement>('#model-confirm')!.disabled, false);
    const upstreamInput = modelDialog.querySelector<HTMLInputElement>('#model-upstream')!;

    // jsdom has no layout or native popovers. Supply viewport geometry and check the applied CSS lengths.
    const picker = modelDialog.querySelector<HTMLButtonElement>('#upstream-model-picker')!;
    const options = modelDialog.querySelector<HTMLElement>('#upstream-model-options')!;
    const dialogBody = modelDialog.querySelector<HTMLElement>('.dialog-body')!;
    const zoom = 1.1;
    const { innerWidth, innerHeight } = dom.window;
    let pickerTop = 360;
    document.documentElement.style.zoom = String(zoom);
    dom.window.innerWidth = 1920;
    dom.window.innerHeight = 920;
    upstreamInput.getBoundingClientRect = () => new dom.window.DOMRect(650, pickerTop, 420, 40);
    picker.getBoundingClientRect = () => new dom.window.DOMRect(1086, pickerTop, 34, 40);
    dialogBody.getBoundingClientRect = () => new dom.window.DOMRect(620, 80, 600, dom.window.innerHeight - 120);
    options.matches = (selector) => selector === ':popover-open' && options.hasAttribute('data-test-open');
    options.showPopover = () => options.setAttribute('data-test-open', '');
    options.hidePopover = () => options.removeAttribute('data-test-open');
    const viewportLength = (length: string) => Math.round(Number.parseFloat(length) * zoom);
    picker.click();
    assert.equal(viewportLength(options.style.left), 650, 'CSS zoom must not shift the menu off the input');
    assert.equal(viewportLength(options.style.top), 404);
    assert.equal(viewportLength(options.style.width), 470);
    assert.equal(viewportLength(options.style.maxHeight), 320);

    pickerTop = 168;
    dom.window.innerHeight = 325;
    dom.window.dispatchEvent(new dom.window.Event('resize'));
    assert.equal(options.style.top, 'auto');
    assert.equal(viewportLength(options.style.bottom), 161, 'the menu should move above the picker when space below is tight');
    assert.equal(viewportLength(options.style.maxHeight), 156, 'the menu should fit above the picker');
    pickerTop = 24;
    dialogBody.dispatchEvent(new dom.window.Event('scroll'));
    assert.equal(options.matches(':popover-open'), false, 'scrolling the picker out of the dialog body must dismiss the menu');
    // Native Enter/Space activation dispatches a click; jsdom does not synthesize it.
    picker.click();
    assert.equal(options.matches(':popover-open'), false, 'activation must not reopen the menu while its picker is hidden');
    pickerTop = 168;
    picker.click();
    click(options, `[data-model-index="${upstreamModels.length - 1}"]`);
    assert.equal(upstreamInput.value, upstreamModels.at(-1));
    assert.equal(options.matches(':popover-open'), false);
    document.documentElement.style.removeProperty('zoom');
    dom.window.innerWidth = innerWidth;
    dom.window.innerHeight = innerHeight;

    const displayInput = modelDialog.querySelector<HTMLInputElement>('#model-name')!;
    const namedOption = '[data-model-index="0"]';
    assert.equal(modelDialog.querySelector(namedOption)?.textContent, 'Upstream <Label> (synthetic-model)');
    click(modelDialog, namedOption);
    assert.equal(upstreamInput.value, 'synthetic-model');
    assert.equal(displayInput.value, 'Upstream <Label>');
    click(modelDialog, '[data-model-index="1"]');
    assert.equal(upstreamInput.value, 'unlabeled-model');
    assert.equal(displayInput.value, '', 'an unlabeled model clears the automatic suggestion instead of copying its ID');
    click(modelDialog, '#model-confirm');
    assert.match(errors.at(-1) ?? '', /请填写显示名称/);
    assert.equal(f.draft.models.length, 0);

    displayInput.value = 'My model label';
    displayInput.dispatchEvent(new dom.window.Event('input'));
    click(modelDialog, namedOption);
    assert.equal(displayInput.value, 'My model label', 'selecting a model must not overwrite a hand-written label');
    displayInput.value = '';
    click(modelDialog, namedOption);
    click(modelDialog, '#model-confirm');
    await settle();
    assert.equal(modelDialog.isConnected, false);
    assert.equal(f.draft.models.length, 1, 'Model Save must retain the model with its unpublished endpoint and key');
    assert.equal(f.draft.models[0].upstreamModel, 'synthetic-model');
    assert.equal(f.draft.models[0].displayName, 'Upstream <Label>');
    assert.equal(f.publishes, 0, 'configuration was published before the explicit publish action');

    click(f.root, '[data-action="edit-model"]');
    const savedModelDialog = document.querySelector<HTMLDialogElement>('dialog')!;
    click(savedModelDialog, '#fetch-models');
    await settle();
    const sameNameOption = '[data-model-index="2"]';
    const savedDisplayInput = savedModelDialog.querySelector<HTMLInputElement>('#model-name')!;
    click(savedModelDialog, sameNameOption);
    assert.equal(savedDisplayInput.value, 'Upstream <Label>', 'selecting a model must not overwrite a saved label');
    savedDisplayInput.value = '';
    savedDisplayInput.dispatchEvent(new dom.window.Event('input'));
    click(savedModelDialog, sameNameOption);
    assert.equal(savedDisplayInput.value, 'same-name-model');
    click(savedModelDialog, '#model-confirm');
    await settle();
    assert.equal(savedModelDialog.isConnected, false);
    assert.equal(f.draft.models[0].upstreamModel, 'same-name-model');
    assert.equal(f.draft.models[0].displayName, 'same-name-model');

    f.remount();
    await settle();
    const switchSelector = '[data-endpoint-toggle]';
    const testSelector = '[data-action="test-model"]';
    f.holdSave = true;
    click(f.root, testSelector);
    await settle();
    assert.equal(f.root.querySelector<HTMLInputElement>(switchSelector)!.disabled, true, 'the endpoint switch must wait for preview draft synchronization');
    assert.equal(f.root.querySelector(testSelector)?.getAttribute('aria-busy'), 'true');
    f.holdSave = false;
    f.releaseSave();
    await settle();
    assert.equal(f.tests, 1);
    click(document.querySelector('dialog')!, '.dialog-close-btn');
    assert.equal(f.publishes, 0, 'testing must not publish the draft');

    const endpointSwitch = f.root.querySelector<HTMLInputElement>(switchSelector)!;
    assert.equal(endpointSwitch.checked, true);
    endpointSwitch.focus();
    endpointSwitch.click();
    const updatedSwitch = f.root.querySelector<HTMLInputElement>(switchSelector)!;
    assert.equal(updatedSwitch.checked, false);
    assert.equal(document.activeElement, updatedSwitch, 'keyboard focus must survive the draft update');
    assert.ok(f.root.querySelector('.router-unsaved-warning'));
    assert.equal(f.draft.endpoints[0].enabled, true, 'switching does not immediately sync or publish the endpoint');

    click(f.root, '#router-publish');
    await settle();
    assert.equal(f.publishes, 1);
    assert.equal(f.draft.endpoints[0].enabled, false, 'publishing must apply the endpoint switch');
    assert.equal(f.storedKeys.get(f.draft.endpoints[0].id), 'synthetic-draft-key');
    assert.equal(f.draftKeys.size, 0);
    assert.doesNotMatch(f.root.textContent ?? '', /synthetic-draft-key/);

    // A preview can leave the temporary value on the server even if its
    // save response is lost. Reverting locally must not hide that state.
    for (const loseResponse of [false, true]) {
      f.loseSaveResponse = loseResponse;
      f.root.querySelector<HTMLInputElement>(switchSelector)!.click();
      click(f.root, testSelector);
      await settle();
      if (loseResponse) assert.match(errors.at(-1) ?? '', /synthetic lost save response/);
      else click(document.querySelector('dialog')!, '.dialog-close-btn');
      f.loseSaveResponse = false;
      assert.equal(f.draft.endpoints[0].enabled, true);
      f.root.querySelector<HTMLInputElement>(switchSelector)!.click();
      assert.ok(f.root.querySelector('.router-unsaved-warning'));

      f.failSave = true;
      click(f.root, '#router-publish');
      await settle();
      assert.match(errors.at(-1) ?? '', /synthetic draft save failure/);
      assert.ok(f.root.querySelector('.router-unsaved-warning'), 'a failed reconciliation must keep the warning visible');
      f.failSave = false;
      click(f.root, '#router-publish');
      await settle();
      assert.equal(f.publishes, 1, 'a reverted preview must not publish a new catalog revision');
      assert.equal(f.root.querySelector('.router-unsaved-warning'), null);
      f.remount();
      await settle();
      assert.equal(f.root.querySelector<HTMLInputElement>(switchSelector)!.checked, false);
      assert.equal(f.root.querySelector('.router-unsaved-warning'), null);
    }

    f.advanceActiveRevision();
    f.remount();
    await settle();
    assert.equal(f.root.querySelector<HTMLInputElement>(switchSelector)!.disabled, true, 'stale drafts must be discarded before switching endpoints');
    assert.equal(f.root.querySelector<HTMLButtonElement>('#router-discard')!.disabled, false);
    f.dispose();
  }

  {
    const f = fixture();
    await settle();
    f.holdSecret = true;
    const dialog = fillEndpoint(f.root);
    click(dialog, '#endpoint-confirm');
    await settle();
    assert.equal(dialog.querySelector<HTMLInputElement>('#endpoint-key')!.disabled, true);
    assert.equal(dialog.querySelector<HTMLSelectElement>('#endpoint-key-storage')!.disabled, true);
    click(dialog, '.dialog-close-btn');
    assert.equal(dialog.isConnected, true, 'closing during key staging must wait for the save result');
    const cancel = new dom.window.Event('cancel', { cancelable: true });
    dialog.dispatchEvent(cancel);
    assert.equal(dialog.isConnected, true, 'Escape must not interrupt key staging');
    f.releaseSecret();
    await settle();
    assert.equal(dialog.isConnected, false);
    assert.equal(f.draftKeys.size, 1);
    assert.equal(f.publishes, 0);
    f.dispose();
  }

  {
    const f = fixture();
    await settle();
    click(fillEndpoint(f.root), '#endpoint-confirm');
    await settle();
    click(f.root, '[data-action="add-model"]');
    const dialog = document.querySelector<HTMLDialogElement>('dialog')!;
    dialog.querySelector<HTMLInputElement>('#model-upstream')!.value = 'synthetic-model';
    dialog.querySelector<HTMLInputElement>('#model-name')!.value = 'Synthetic';
    f.holdSave = true;
    click(dialog, '#model-confirm');
    await settle();
    assert.equal(dialog.querySelector<HTMLInputElement>('#model-upstream')!.disabled, true);
    dialog.dispatchEvent(new dom.window.Event('cancel', { cancelable: true }));
    assert.equal(dialog.isConnected, true, 'Escape must wait for model draft synchronization');
    assert.equal(f.draft.models.length, 0);
    f.releaseSave();
    await settle();
    assert.equal(dialog.isConnected, false);
    assert.equal(f.draft.models.length, 1);
    assert.equal(f.draftKeys.size, 1);
    assert.equal(f.publishes, 0);
    f.dispose();
  }

  {
    const f = fixture();
    await settle();
    f.failSecret = true;
    const dialog = fillEndpoint(f.root);
    click(dialog, '#endpoint-confirm');
    await settle();
    assert.equal(dialog.isConnected, true);
    assert.equal(dialog.querySelector<HTMLInputElement>('#endpoint-key')!.value, 'synthetic-draft-key');
    assert.equal(dialog.querySelector<HTMLInputElement>('#endpoint-key')!.disabled, false);
    assert.equal(dialog.querySelector<HTMLButtonElement>('#endpoint-confirm')!.disabled, false);
    assert.match(errors.at(-1) ?? '', /synthetic secret save failure/);
    f.failSecret = false;
    click(dialog, '#endpoint-confirm');
    await settle();
    assert.equal(dialog.isConnected, false);
    assert.equal(f.draftKeys.size, 1);
    click(f.root, '[data-action="add-model"]');
    const modelDialog = document.querySelector<HTMLDialogElement>('dialog')!;
    modelDialog.querySelector<HTMLInputElement>('#model-upstream')!.value = 'synthetic-model';
    modelDialog.querySelector<HTMLInputElement>('#model-name')!.value = 'Synthetic';
    f.failSave = true;
    click(modelDialog, '#model-confirm');
    await settle();
    assert.equal(modelDialog.isConnected, true, 'failed Model Save must remain retryable');
    assert.equal(modelDialog.querySelector<HTMLInputElement>('#model-upstream')!.disabled, false);
    assert.equal(f.draft.models.length, 0);
    f.failSave = false;
    click(modelDialog, '#model-confirm');
    await settle();
    assert.equal(modelDialog.isConnected, false);
    assert.equal(f.draft.models.length, 1);
    assert.equal(f.draftKeys.size, 1);
    f.dispose();
  }
  console.log('PASS: unpublished endpoint/key workflow survives model editing, previews, reopening, and save failures');
} finally {
  Object.assign(toast, previousToast);
  for (const [key, descriptor] of previousGlobals) {
    if (descriptor) Object.defineProperty(globalThis, key, descriptor);
    else Reflect.deleteProperty(globalThis, key);
  }
  dom.window.close();
}
