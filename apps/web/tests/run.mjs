import { Buffer } from 'node:buffer';
import { createRequire } from 'node:module';
import { dirname, resolve } from 'node:path';
const require = createRequire(import.meta.url);
const esbuildPath = require.resolve('esbuild', {
  paths: [dirname(require.resolve('vite'))],
});
const { build } = require(esbuildPath);
for (const testFile of [
  'dom-fixture.test.ts',
  'instance-api.test.ts',
  'instance-selection.test.ts',
  'error-lookup-page.test.ts',
  'logs-copy.test.ts',
  'chat-navigation.test.ts',
  'overview-enhancements.test.ts',
  'token-usage.test.ts',
  'storage-usage.test.ts',
  'overview-page.test.ts',
  'balance-query-page.test.ts',
  'qq-extend-config.test.ts',
  'time-sleep-config.test.ts',
  'empty-instance-pages.test.ts',
  'stickers-page.test.ts',
  'frontend-editors.test.ts',
  'actionscat-disabled.test.ts',
  'actionscat-page.test.ts',
  'model-router-editor.test.ts',
  'endpoint-formats.test.ts',
  'model-router-draft-flow.test.ts',
  'model-capability-policy.test.ts',
  'mcp-presets-page.test.ts',
  'prompt-merge.test.ts',
  'message-time.test.ts',
  'tool-activity.test.ts',
  'group-model-config.test.ts',
  'prompt-page.test.ts',
  'session-history.test.ts',
  'dialogue-page.test.ts',
  'skills.test.ts',
  'plugins-page.test.ts',
  'native-plugins-management.test.ts',
  'plugin-data-management.test.ts',
  'sticker-plugin.test.ts',
  'scheduled-tasks-page.test.ts',
  'backend-settings-page.test.ts',
  'group-compact-whitelist-card.test.ts',
  'awareness-settings.test.ts',
  'connections-page.test.ts',
  'command-settings-page.test.ts',
  'bot-user-id-list.test.ts',
  'control-auth.test.ts',
  'backup-download.test.ts',
  'backup-plugin-controls.test.ts',
  'storage-settings-page.test.ts',
  'authenticated-resources.test.ts',
  'access-credentials-page.test.ts',
  'management-auth-notice.test.ts',
  'settings-page.test.ts',
]) {
  const result = await build({
    entryPoints: [resolve('tests', testFile)],
    bundle: true,
    platform: 'node',
    format: 'esm',
    write: false,
    loader: { '.css': 'empty', '.png': 'empty' },
    alias: {
      '@frostagent/proto': resolve('../../libs/frostagent-proto/src/index.ts'),
    },
  });
  await import(
    'data:text/javascript;base64,' +
      Buffer.from(result.outputFiles[0].contents).toString('base64')
  );
}
await import('./layout.test.mjs');
