import { strict as assert } from 'node:assert';
import { readFile } from 'node:fs/promises';
import process from 'node:process';
import { URL } from 'node:url';

const main = await readFile(new URL('../src/main.ts', import.meta.url), 'utf8');
const base = await readFile(
  new URL('../src/styles/base.css', import.meta.url),
  'utf8',
);
const layout = await readFile(
  new URL('../src/styles/layout.css', import.meta.url),
  'utf8',
);
const overview = await readFile(
  new URL('../src/pages/overview.ts', import.meta.url),
  'utf8',
);
const connections = await readFile(
  new URL('../src/pages/connections.ts', import.meta.url),
  'utf8',
);
const versionControl = await readFile(new URL('../src/components/version-panel.ts', import.meta.url), 'utf8');
assert.match(versionControl, /version.textContent = build.display \|\| 'unknown'/, 'version control must render the backend build identity without adding a version prefix');
assert.doesNotMatch(versionControl, /仅查询 GitHub 仓库|检查结果缓存/, 'update dialog must not include the removed explanatory copy');
assert.doesNotMatch(versionControl, /icon\('refresh|animate-spin|spinner/, 'update control must not use a circular refresh or spinning icon');
const chat = await readFile(
  new URL('../src/pages/chat.ts', import.meta.url),
  'utf8',
);
const promptPage = await readFile(
  new URL('../src/pages/prompt.ts', import.meta.url),
  'utf8',
);
const backendSettings = await readFile(
  new URL('../src/pages/backend-settings.ts', import.meta.url),
  'utf8',
);
const backupRestore = await readFile(
  new URL('../src/pages/backup-restore.ts', import.meta.url),
  'utf8',
);
const apiClient = await readFile(
  new URL('../src/api/client.ts', import.meta.url),
  'utf8',
);
const backendSettingsForm = await readFile(
  new URL('../src/pages/backend-settings-form.ts', import.meta.url),
  'utf8',
);
const settingFields = await readFile(
  new URL('../src/pages/backend-setting-fields.ts', import.meta.url),
  'utf8',
);
const settingsService = await readFile(
  new URL('../../../internal/service/settings/service.go', import.meta.url),
  'utf8',
);
const dialoguePage = await readFile(
  new URL('../src/pages/dialogue.ts', import.meta.url),
  'utf8',
);
assert.doesNotMatch(backendSettings, /edit-env-secret-cb/, 'setting secrecy is fixed by the server registry');
const components = await readFile(
  new URL('../src/styles/components.css', import.meta.url),
  'utf8',
);

const desktopFooter = main.match(
  /<div class="sidebar-footer">([\s\S]*?)<\/div>\s*<\/aside>/,
)?.[1];
assert.ok(desktopFooter, 'desktop sidebar footer is missing');
const instanceIndex = desktopFooter.indexOf('instance-manager-btn');
assert.ok(instanceIndex >= 0, 'desktop instance management control is missing');
assert.equal(
  main.includes('theme-toggle-desktop'),
  false,
  'desktop theme shortcut must not be rendered in the app shell',
);
assert.ok(
  main.includes('theme-toggle-mobile'),
  'mobile theme control was removed with the desktop shortcut',
);

assert.match(base, /--ui-zoom:\s*1\.1/);
assert.match(
  base,
  /html,\s*body\s*{[^}]*min-height:\s*calc\(100dvh \/ var\(--ui-zoom\)\);/,
);
assert.doesNotMatch(layout, /--ui-scale/);
assert.match(
  layout,
  /\.app-layout\s*{[^}]*min-height:\s*calc\(100dvh \/ var\(--ui-zoom\)\);/,
);
assert.match(
  layout,
  /\.desktop-sidebar\s*{[^}]*height:\s*calc\(100dvh \/ var\(--ui-zoom\)\);/,
);
assert.match(
  layout,
  /\.main-content\s*{[^}]*min-height:\s*calc\(100dvh \/ var\(--ui-zoom\)\);/,
);
assert.match(layout, /\.sidebar-nav\s*{[\s\S]*?min-height:\s*0;/);
assert.match(
  layout,
  /\.instance-selected-label\s*{[\s\S]*?text-overflow:\s*ellipsis;[\s\S]*?white-space:\s*nowrap;/,
);

assert.doesNotMatch(overview, /instanceWebSocketURL|copyToClipboard|data-copy-url/, 'connection addresses belong on the connection page');
assert.match(main, /path: '\/overview'[^\n]+\n\s*\{ path: '\/connections', label: '连接'/, 'connection navigation must immediately follow overview');
const settingsTabs = await readFile(
  new URL('../src/pages/settings-tabs.ts', import.meta.url),
  'utf8',
);
const guardedPaths = main.match(/const guardedPaths = \[([\s\S]*?)\];/)?.[1] || '';
for (const path of ['/connections', '/dialogue', '/mcp']) {
  assert.ok(guardedPaths.includes(`'${path}'`), `${path} must require a selected instance`);
}
assert.match(settingsTabs, /key:\s*'backend'[^}]*requiresInstance:\s*true/);
assert.match(settingsTabs, /key:\s*'commands'[^}]*requiresInstance:\s*true/);
assert.match(settingsTabs, /key:\s*'backup'[^}]*requiresInstance:\s*false/);
assert.equal(main.includes('/actionscat'), false, 'ActionsCat entry must stay hidden in the frontend');
for (const path of ['/overview', '/prompt', '/sessions', '/memory', '/stickers', '/chat']) {
  assert.ok(!guardedPaths.includes(`'${path}'`), `${path} must retain its framework without an instance`);
}
assert.match(overview, /mountInstanceRequired\(content\)/, 'overview must keep instance selection guidance alongside the version control');
assert.match(connections, /<option value="forward">正向 WebSocket（FrostAgent 作为客户端）<\/option>/);
assert.match(connections, /<option value="reverse">反向 WebSocket（FrostAgent 作为服务端）<\/option>/);
assert.match(connections, /id="\$\{adapter.id\}-enabled" type="checkbox"/, 'each adapter needs its own enable checkbox');
assert.match(connections, /copyToClipboard\(address\)/, 'connection addresses must be copyable');

assert.match(
  chat,
  /<h1 class="page-title">直接对话<\/h1>/,
  'direct chat must render its page title',
);
assert.equal(
  chat.includes('同一实例切页保留对话；切换实例、刷新或关闭页面后清除，不写入历史记录。'),
  false,
  'direct chat must not render the removed ephemeral-mode subtitle',
);
assert.equal(
  chat.includes('断电全丢模式 (Mock Adapter)'),
  false,
  'direct chat must not render the redundant ephemeral-mode info card',
);
assert.match(
  chat,
  /id="chat-empty-state"[\s\S]*?id="btn-connect-ws"[\s\S]*?点击连接 WebSocket/,
  'direct chat must render the centered connect WebSocket button inside the empty chat area',
);
assert.match(
  components,
  /\.btn-primary:disabled,\s*\.btn-primary:disabled:hover\s*{[^}]*background-color:\s*var\(--muted\);/,
  'disabled primary buttons must render in muted gray without hover override',
);
assert.match(
  components,
  /\.input:disabled,\s*\.select:disabled,\s*\.textarea:disabled\s*{[^}]*background-color:\s*var\(--muted\);/,
  'disabled textareas must render in muted gray',
);

for (const removedSampleToken of [
  'SAMPLE_GROUP_PROMPT',
  'prompt-load-sample-btn',
  'prompt-empty-load-sample-btn',
  '示例 Prompt',
  'brand-icon',
]) {
  assert.equal(
    promptPage.includes(removedSampleToken),
    false,
    `prompt page must not retain sample UI: ${removedSampleToken}`,
  );
}
assert.match(
  promptPage,
  /<h3 class="text-sm font-semibold text-foreground mb-1">请选择会话<\/h3>\s*<p class="text-xs max-w-sm mb-4">从左侧选择/,
  'prompt page empty state must retain its session-selection guidance',
);

const globalSettings = backendSettings.match(
  /const globalKeys = new Set\(\[([\s\S]*?)\]\);/,
)?.[1];
assert.ok(globalSettings?.includes("'SANDBOX_ENABLED'"));
assert.doesNotMatch(
  backendSettings,
  /controlPlaneRestartKeys|restartRequired/,
  'the SQL settings page must not show manual restart state',
);
assert.equal(
  globalSettings?.includes("'SYSTEM_PROMPT'"),
  false,
  'SYSTEM_PROMPT must be an instance-level setting, not in globalKeys',
);
assert.match(main, /path: '\/dialogue', label: '人格设定'/);
assert.match(dialoguePage, /<h1 class="page-title">人格设定<\/h1>/);
assert.match(dialoguePage, /id="system-prompt-edit-btn"[^>]*title="编辑系统提示词"/);
assert.match(dialoguePage, /id="system-prompt-display" class="[^"]*bg-muted[^"]*text-muted/);
assert.match(backendSettings, /id="settings-form"/);
assert.match(backendSettings, /额外 env 注入/);
assert.match(backendSettings, /id="sticker-activity-number"[^>]*type="number"|type="number" id="sticker-activity-number"/);
for (const id of ['group-mention-cb', 'group-at-cb', 'group-reply-cb']) {
  assert.match(backendSettings, new RegExp(`id="${id}" role="switch"`));
}
assert.match(backendSettingsForm, /class="toggle-switch"/);
assert.match(backendSettingsForm, /kind === 'number' \? 'number'/);
assert.doesNotMatch(backendSettings, /<table class="table env-table">|<p[^>]*>GROUP_REPLY_ON_MENTION<\/p>/);
assert.match(dialoguePage, /id="persona-bot-name"/);
assert.match(dialoguePage, /id="persona-bot-aliases"/);
assert.doesNotMatch(settingFields, /BOT_NAME: \{|BOT_ALIASES: \{|CODER_API_KEY: \{|UPSTREAM_API_KEY: \{|MAX_CONTEXT_CHARS: \{|ALLOW_REMOTE_MCP_MANAGEMENT: \{|ENABLE_ONEBOT_ADAPTER: \{|ENABLE_ASTRBOT_ADAPTER: \{/);
assert.match(settingFields, /MAX_CONTEXT_MESSAGES: \{[^\n]*min: 4,/);
assert.match(backupRestore, /globalSettingsAPI\.download\(\)/);
assert.match(backupRestore, /globalSettingsAPI\.import\(/);
assert.doesNotMatch(backupRestore, /<a href="\/api\/instances\/global\/backup\/settings"/);
assert.match(apiClient, /globalSettingsRequest[\s\S]*Authorization[\s\S]*globalSettingsAPI/);
const knownSettings = settingsService.match(/var knownEnvVars = map\[string\]envEntry\{([\s\S]*?)\n\}/)?.[1] ?? '';
assert.doesNotMatch(knownSettings, /^\s*"(?:CODER_API_KEY|UPSTREAM_API_KEY|MAX_CONTEXT_CHARS|ALLOW_REMOTE_MCP_MANAGEMENT|ENABLE_ONEBOT_ADAPTER|ENABLE_ASTRBOT_ADAPTER|BRAIN_PATH|DIALOGUE_PATH|ONEBOT_WS_PATH|ASTRBOT_WS_PATH)":/m);
const dedicatedSettings = settingFields.match(/export const dedicatedSettingKeys = new Set\(\[([\s\S]*?)\]\);/)?.[1] ?? '';
for (const [, key] of knownSettings.matchAll(/^\s*"([A-Z_]+)":/gm)) {
  // Retained for config compatibility, but cannot disable HTTP authentication.
  if (key === 'MCP_ENFORCE_LOCAL_TOKEN') {
    assert.doesNotMatch(settingFields, /MCP_ENFORCE_LOCAL_TOKEN: \{/);
    continue;
  }
  if (['DIALOGUE_PATH', 'BRAIN_PATH', 'ONEBOT_WS_PATH', 'ASTRBOT_WS_PATH'].includes(key)) continue;
  assert.ok(
    new RegExp(`\\b${key}: \\{`).test(settingFields) || dedicatedSettings.includes(`'${key}'`),
    `missing Chinese setting field or dedicated control for ${key}`,
  );
}
for (const key of ['BOT_NAME', 'BOT_ALIASES']) {
  assert.ok(dedicatedSettings.includes(`'${key}'`), `${key} belongs on the persona page`);
}
assert.match(backendSettings, /当前更改尚未保存，离开将丢弃。/);
assert.match(components, /\.settings-draft-banner\s*{[^}]*position: sticky;/);
assert.doesNotMatch(backendSettingsForm, /data-setting-save/);
assert.doesNotMatch(backendSettings, /bot-loop-save-btn|extra-env-save|\.updateEnvVar\(/);
assert.match(backendSettings, /启用群聊对话回复/);
assert.doesNotMatch(backendSettings, /被 @ 时触发回复|永远不触发自动回复|强制 Bot 对话轮次|全部轮次/);
assert.match(settingFields, /100 单位＝1 雪花＝0.01 元/);
assert.match(settingFields, /BILLING_PROMPT_PRICE_PER_MILLION: \{[^\n]*step: 1/);
assert.match(settingFields, /BILLING_SAFETY_MULTIPLIER: \{[^\n]*positive: true/);
assert.match(backendSettingsForm, /placeholder="\$\{escapeHtml\(item.resetHint/);
assert.doesNotMatch(backendSettingsForm, /data-setting-clear|删除自定义配置|恢复默认值|撤销删除|\brequired\b/);
assert.doesNotMatch(backendSettings, /删除自定义配置|回退提示按已保存配置计算|\brequired\b/);
assert.match(components, /\.settings-default-input::placeholder\s*{[^}]*color: var\(--muted-foreground\)/);

assert.match(
  backendSettings,
  /id="proactive-reply-cb"\s+role="switch"\s+aria-label="主动回复"/,
  'proactive reply control must use an accessible switch',
);
assert.match(
  backendSettings,
  /id="proactive-whitelist-cb"\s+role="switch"\s+aria-label="群聊白名单模式"/,
  'proactive whitelist control must use an accessible switch',
);
assert.match(
  components,
  /\.toggle-switch span\s*{[^}]*border-radius:\s*2rem;/,
  'toggle switch track must use a rounded pill shape',
);
for (const removedText of [
  '未被唤醒的入站群聊消息先 roll 概率；触发后由模型研判值得插嘴则回复，否则调用 stay_silent 静默',
  '精度 0.01 ~ 1.00，开启后最低 0.01，支持滑块或手动输入',
  '(ENABLE_PROACTIVE_REPLY_WHITELIST)',
  '已启用',
  '已停用',
]) {
  assert.equal(
    backendSettings.includes(removedText),
    false,
    `backend settings must not render removed text: ${removedText}`,
  );
}

process.stdout.write(
  'PASS: sidebar controls remain inside the scaled viewport\n',
);
