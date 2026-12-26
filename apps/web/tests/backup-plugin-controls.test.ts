import assert from 'node:assert/strict';
import { createTestDOM, query, settle } from './dom-fixture';
import { setControlToken } from '../src/api/control-auth';
import type {
  PluginDataOverview,
  PluginRestorePreview,
} from '../src/api/plugins';
import { instanceState } from '../src/instance-state';
import { mountBackupRestorePage } from '../src/pages/backup-restore';

const dom = createTestDOM();
try {
  const instance = {
    id: 'fixture-a',
    name: 'A',
    enabled: true,
    created_at: '',
  };
  const overview: PluginDataOverview = {
    instanceId: instance.id,
    usage: {
      instanceId: instance.id,
      instanceBytes: 128,
      instanceLimitBytes: 0,
      assetPhysicalBytes: 0,
      plugins: [],
    },
    limits: { instanceBytes: 0, pluginBytes: {} },
    owners: [
      {
        pluginId: 'residual-owner',
        storageVersion: 1,
        usage: {
          pluginId: 'residual-owner',
          databaseBytes: 64,
          kvBytes: 0,
          fileBytes: 0,
          assetBytes: 0,
          totalBytes: 64,
          limitBytes: 0,
        },
        limitBytes: 0,
        native: false,
      },
      {
        pluginId: 'installed-disabled',
        storageVersion: 1,
        usage: {
          pluginId: 'installed-disabled',
          databaseBytes: 64,
          kvBytes: 0,
          fileBytes: 0,
          assetBytes: 0,
          totalBytes: 64,
          limitBytes: 0,
        },
        limitBytes: 0,
        native: false,
        installed: true,
      },
    ],
    nativeBuiltins: [],
  };
  const previews: PluginRestorePreview[] = [
    {
      id: 'plugin-unsupported',
      version: '1.0.0',
      source: 'local',
      storageVersion: 1,
      targetStorageVersion: 1,
      downgrade: false,
      installed: true,
      enabledIntent: true,
      hasStorage: true,
      fileCount: 1,
      assetRefCount: 0,
      mergeSupported: false,
      defaultAction: 'overwrite',
    },
    {
      id: 'plugin-mergeable',
      version: '1.0.0',
      source: 'local',
      storageVersion: 1,
      targetStorageVersion: 1,
      downgrade: false,
      installed: true,
      enabledIntent: false,
      hasStorage: true,
      fileCount: 1,
      assetRefCount: 0,
      mergeSupported: true,
      mergeSupportedVersion: 1,
      defaultAction: 'overwrite',
    },
  ];
  const calls: { url: string; method?: string; size?: number }[] = [];
  const downloadedFiles: string[] = [];
  URL.createObjectURL = () => 'blob:synthetic-plugin-filter';
  URL.revokeObjectURL = () => {};
  dom.window.HTMLAnchorElement.prototype.click = function (
    this: HTMLAnchorElement,
  ) {
    downloadedFiles.push(this.download);
  };
  type PendingResponse = {
    url: string;
    resolve: (response: Response) => void;
  };
  const pendingPreviews: PendingResponse[] = [];
  const pendingRestores: PendingResponse[] = [];
  let holdNextPreview = false;
  let holdNextRestore = false;
  let failNextRestore = false;
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    let size: number | undefined;
    if (init?.body instanceof Blob) size = init.body.size;
    calls.push({ url, method: init?.method, size });
    if (url.includes('/backup?plugins=')) {
      return new Response(new Uint8Array([0x50, 0x4b, 0x03, 0x04]), {
        headers: { 'Content-Type': 'application/zip' },
      });
    }
    if (url.endsWith('/plugins/data')) return Response.json(overview);
    if (url.includes('/plugins/restore?dry_run=true')) {
      if (holdNextPreview) {
        holdNextPreview = false;
        return new Promise<Response>((resolve) =>
          pendingPreviews.push({ url, resolve }),
        );
      }
      return Response.json({ plugins: previews });
    }
    if (url.includes('/plugins/restore')) {
      if (holdNextRestore) {
        holdNextRestore = false;
        return new Promise<Response>((resolve) =>
          pendingRestores.push({ url, resolve }),
        );
      }
      if (failNextRestore) {
        failNextRestore = false;
        return Response.json(
          { error: 'synthetic restore failure' },
          { status: 500 },
        );
      }
      return Response.json({
        applied: ['plugin-mergeable'],
        skipped: ['plugin-unsupported'],
      });
    }
    return new Response('not found', { status: 404 });
  };
  const restoreCalls = () =>
    calls.filter(
      (call) =>
        call.url.includes('/plugins/restore') &&
        !call.url.includes('dry_run') &&
        call.method === 'POST',
    );
  const setInputFile = async (input: HTMLInputElement, file: File) => {
    Object.defineProperty(input, 'files', {
      configurable: true,
      value: [file],
    });
    input.dispatchEvent(new dom.window.Event('change', { bubbles: true }));
    await settle();
  };
  setControlToken('synthetic-token');
  instanceState.select(instance);
  const root = dom.root();
  const cleanup = mountBackupRestorePage(root);
  await settle();

  const boxes = Array.from(
    root.querySelectorAll<HTMLInputElement>('[name="plugin-backup-owner"]'),
  );
  assert.equal(
    boxes.length,
    2,
    'selective backup must list residual and installed owners',
  );
  const selectiveSection = query<HTMLElement>(root, '#plugin-selective-backup');
  const scopeWarning = query<HTMLElement>(
    root,
    '#plugin-selective-backup-warning',
  );
  assert.match(selectiveSection.querySelector('h3')!.textContent!, /实例 ZIP/);
  assert.match(scopeWarning.textContent!, /实例 ZIP/);
  assert.match(scopeWarning.textContent!, /(私有|私聊|记忆|设置|会话|贴图)/);
  assert.match(scopeWarning.textContent!, /仅.*插件|插件部分/);
  const download = query<HTMLButtonElement>(root, '#plugin-selective-download');
  assert.match(download.textContent!, /实例 ZIP/);
  assert.equal(download.disabled, true);
  boxes[0].click();
  await settle();
  assert.equal(download.disabled, false);
  const downloadsBefore = downloadedFiles.length;
  download.click();
  await settle();
  await settle();
  assert.equal(downloadedFiles.length, downloadsBefore + 1);
  assert.equal(
    downloadedFiles.at(-1),
    `frostagent-${instance.id}-instance-plugins-filtered.zip`,
  );
  assert.ok(
    calls.some(
      (call) =>
        call.method === 'POST' &&
        call.url.includes('/backup?plugins=residual-owner'),
    ),
  );
  boxes[0].click();
  await settle();
  assert.equal(download.disabled, true);

  const fileInput = query<HTMLInputElement>(root, '#plugin-restore-file');
  const file = new File([new Uint8Array([1, 2, 3])], 'backup.zip', {
    type: 'application/zip',
  });
  Object.defineProperty(fileInput, 'files', {
    configurable: true,
    value: [file],
  });
  fileInput.dispatchEvent(new dom.window.Event('change', { bubbles: true }));
  const previewButton = query<HTMLButtonElement>(
    root,
    '#plugin-restore-preview',
  );
  assert.equal(previewButton.disabled, false);
  previewButton.click();
  await settle();
  const unsupported = query<HTMLSelectElement>(
    root,
    '[data-plugin-choice="plugin-unsupported"]',
  );
  const mergeable = query<HTMLSelectElement>(
    root,
    '[data-plugin-choice="plugin-mergeable"]',
  );
  assert.equal(
    unsupported.querySelector('option[value="merge"]'),
    null,
    'unsupported merge option must not be shown',
  );
  const mergeOption = mergeable.querySelector<HTMLOptionElement>(
    'option[value="merge"]',
  );
  assert.ok(mergeOption, 'available merge capability must be offered');
  assert.match(mergeOption!.textContent!, /数据版本 ≤ 1/);
  unsupported.value = 'skip';
  mergeable.value = 'merge';
  const applyButton = query<HTMLButtonElement>(root, '#plugin-restore-apply');
  const choicesContainer = query<HTMLElement>(root, '#plugin-restore-choices');
  const errorPanel = query<HTMLElement>(root, '#plugin-restore-error');
  applyButton.click();
  await settle();
  const restoreCall = restoreCalls().at(-1)!;
  assert.equal(restoreCall.method, 'POST');
  assert.equal(restoreCall.size, 3);
  assert.ok(restoreCall.url.includes('choice=plugin-mergeable%3Dmerge'));
  assert.ok(restoreCall.url.includes('choice=plugin-unsupported%3Dskip'));
  assert.match(root.textContent!, /重新授权/);

  // A successful restore must invalidate the preview: repeated apply is refused.
  const restoresAfterSuccess = restoreCalls().length;
  applyButton.dispatchEvent(
    new dom.window.MouseEvent('click', { bubbles: true }),
  );
  await settle();
  assert.equal(
    restoreCalls().length,
    restoresAfterSuccess,
    'repeat apply after success must not send another restore',
  );
  assert.equal(
    applyButton.disabled,
    true,
    'apply must stay disabled until a fresh preview',
  );

  // Fresh preview for the same file must allow a new restore.
  assert.equal(previewButton.disabled, false);
  previewButton.click();
  await settle();
  assert.equal(applyButton.disabled, false, 'fresh preview must enable apply');

  // Incomplete choices must be rejected without issuing a restore.
  const restoresBeforeIncomplete = restoreCalls().length;
  choicesContainer
    .querySelector('[data-plugin-choice="plugin-mergeable"]')
    ?.remove();
  applyButton.dispatchEvent(
    new dom.window.MouseEvent('click', { bubbles: true }),
  );
  await settle();
  assert.equal(
    restoreCalls().length,
    restoresBeforeIncomplete,
    'apply must require complete choices matching the preview',
  );
  assert.equal(applyButton.disabled, true);

  // Re-preview after the invalid attempt, then check in-flight duplicate guard.
  previewButton.click();
  await settle();
  assert.equal(
    choicesContainer.querySelectorAll('[data-plugin-choice]').length,
    2,
  );
  query<HTMLSelectElement>(
    root,
    '[data-plugin-choice="plugin-unsupported"]',
  ).value = 'skip';
  query<HTMLSelectElement>(
    root,
    '[data-plugin-choice="plugin-mergeable"]',
  ).value = 'merge';
  holdNextRestore = true;
  applyButton.click();
  await settle();
  assert.equal(pendingRestores.length, 1);
  assert.equal(applyButton.disabled, true);
  const restoresBeforeDuplicate = restoreCalls().length;
  applyButton.dispatchEvent(
    new dom.window.MouseEvent('click', { bubbles: true }),
  );
  await settle();
  assert.equal(
    restoreCalls().length,
    restoresBeforeDuplicate,
    'duplicate apply while a restore is in flight must not submit again',
  );
  pendingRestores.shift()!.resolve(
    Response.json({
      applied: ['plugin-mergeable'],
      skipped: ['plugin-unsupported'],
    }),
  );
  await settle();
  assert.equal(applyButton.disabled, true);

  // A failed restore keeps the preview retryable.
  previewButton.click();
  await settle();
  query<HTMLSelectElement>(
    root,
    '[data-plugin-choice="plugin-unsupported"]',
  ).value = 'skip';
  query<HTMLSelectElement>(
    root,
    '[data-plugin-choice="plugin-mergeable"]',
  ).value = 'merge';
  const restoresBeforeFailure = restoreCalls().length;
  failNextRestore = true;
  applyButton.click();
  await settle();
  assert.equal(restoreCalls().length, restoresBeforeFailure + 1);
  assert.match(errorPanel.textContent!, /synthetic restore failure/);
  assert.equal(
    applyButton.disabled,
    false,
    'failed restore must remain safely retryable',
  );
  assert.equal(
    choicesContainer.querySelectorAll('[data-plugin-choice]').length,
    2,
  );
  applyButton.click();
  await settle();
  assert.equal(restoreCalls().length, restoresBeforeFailure + 2);
  assert.equal(applyButton.disabled, true);

  // A stale preview response after file change must not bind to the new file.
  const fileB = new File([new Uint8Array([4, 5, 6, 7])], 'backup-b.zip', {
    type: 'application/zip',
  });
  const fileC = new File([new Uint8Array([8, 9, 10, 11, 12])], 'backup-c.zip', {
    type: 'application/zip',
  });
  holdNextPreview = true;
  await setInputFile(fileInput, fileB);
  assert.equal(
    choicesContainer.querySelectorAll('[data-plugin-choice]').length,
    0,
  );
  assert.equal(applyButton.disabled, true);
  assert.equal(previewButton.disabled, false);
  previewButton.click();
  await settle();
  assert.equal(pendingPreviews.length, 1);
  const stalePreview = pendingPreviews.shift()!;
  await setInputFile(fileInput, fileC);
  stalePreview.resolve(Response.json({ plugins: previews }));
  await settle();
  assert.equal(
    choicesContainer.querySelectorAll('[data-plugin-choice]').length,
    0,
    'stale preview must not render choices for the new file',
  );
  assert.equal(
    applyButton.disabled,
    true,
    'stale preview must not enable apply for the new file',
  );
  previewButton.click();
  await settle();
  assert.equal(
    choicesContainer.querySelectorAll('[data-plugin-choice]').length,
    2,
  );
  query<HTMLSelectElement>(
    root,
    '[data-plugin-choice="plugin-unsupported"]',
  ).value = 'skip';
  query<HTMLSelectElement>(
    root,
    '[data-plugin-choice="plugin-mergeable"]',
  ).value = 'merge';
  applyButton.click();
  await settle();
  const restoreAfterFileChange = restoreCalls().at(-1)!;
  assert.equal(restoreAfterFileChange.size, fileC.size);
  assert.ok(
    restoreAfterFileChange.url.includes('choice=plugin-mergeable%3Dmerge'),
  );
  assert.ok(
    restoreAfterFileChange.url.includes('choice=plugin-unsupported%3Dskip'),
  );

  // Page abort must ignore a late preview response.
  const fileD = new File([new Uint8Array([13, 14, 15])], 'backup-d.zip', {
    type: 'application/zip',
  });
  holdNextPreview = true;
  await setInputFile(fileInput, fileD);
  previewButton.click();
  await settle();
  const abortedPagePreview = pendingPreviews.shift()!;
  cleanup();
  abortedPagePreview.resolve(Response.json({ plugins: previews }));
  await settle();
  assert.equal(
    choicesContainer.querySelectorAll('[data-plugin-choice]').length,
    0,
  );
  assert.equal(applyButton.disabled, true);
  assert.equal(errorPanel.hidden, true);

  // Selection change must also ignore a late preview response.
  const instanceB = {
    id: 'fixture-b',
    name: 'B',
    enabled: true,
    created_at: '',
  };
  const instanceC = {
    id: 'fixture-c',
    name: 'C',
    enabled: true,
    created_at: '',
  };
  instanceState.select(instanceB);
  const selectionRoot = dom.root();
  const selectionCleanup = mountBackupRestorePage(selectionRoot);
  await settle();
  const selectionInput = query<HTMLInputElement>(
    selectionRoot,
    '#plugin-restore-file',
  );
  await setInputFile(
    selectionInput,
    new File([new Uint8Array([16, 17])], 'backup-e.zip', {
      type: 'application/zip',
    }),
  );
  holdNextPreview = true;
  query<HTMLButtonElement>(selectionRoot, '#plugin-restore-preview').click();
  await settle();
  const abortedSelectionPreview = pendingPreviews.shift()!;
  instanceState.select(instanceC);
  abortedSelectionPreview.resolve(Response.json({ plugins: previews }));
  await settle();
  assert.equal(
    selectionRoot.querySelectorAll('[data-plugin-choice]').length,
    0,
  );
  assert.equal(
    query<HTMLButtonElement>(selectionRoot, '#plugin-restore-apply').disabled,
    true,
  );
  assert.equal(
    query<HTMLElement>(selectionRoot, '#plugin-restore-error').hidden,
    true,
  );
  selectionCleanup();
  cleanup();
  console.log(
    'Plugin selective backup and per-plugin restore controls checks passed.',
  );
} finally {
  instanceState.select(null);
  dom.cleanup();
}
