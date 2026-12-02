export type SettingsTabKey =
  | 'storage'
  | 'backup'
  | 'backend'
  | 'frontend'
  | 'credentials'
  | 'commands';

export interface SettingsTabMeta {
  key: SettingsTabKey;
  label: string;
  iconName: string;
  requiresInstance: boolean;
}

export const SETTINGS_TABS: readonly SettingsTabMeta[] = [
  { key: 'storage', label: '数据库设置', iconName: 'database', requiresInstance: false },
  { key: 'backup', label: '备份与还原', iconName: 'download', requiresInstance: false },
  { key: 'backend', label: 'Bot 服务端设置', iconName: 'server', requiresInstance: true },
  { key: 'frontend', label: '网页端外观设置', iconName: 'palette', requiresInstance: false },
  { key: 'credentials', label: '访问凭据', iconName: 'lock', requiresInstance: false },
  { key: 'commands', label: '指令设置', iconName: 'terminal', requiresInstance: true },
];

export const DEFAULT_SETTINGS_TAB: SettingsTabKey = SETTINGS_TABS[0].key;

const SETTINGS_TAB_ALIASES = new Map<string, SettingsTabKey>([
  ['behavior', 'backend'],
]);

const VALID_TAB_KEYS = new Set<string>(SETTINGS_TABS.map((tab) => tab.key));

export function resolveSettingsTabKey(rawTab: string | null | undefined): SettingsTabKey {
  const normalized = rawTab?.trim().toLowerCase() ?? '';
  if (!normalized) return DEFAULT_SETTINGS_TAB;
  const aliased = SETTINGS_TAB_ALIASES.get(normalized);
  if (aliased) {
    return aliased;
  }
  if (VALID_TAB_KEYS.has(normalized)) {
    return normalized as SettingsTabKey;
  }
  return DEFAULT_SETTINGS_TAB;
}

export function getSettingsTabMeta(key: SettingsTabKey): SettingsTabMeta {
  return SETTINGS_TABS.find((tab) => tab.key === key) ?? SETTINGS_TABS[0];
}

export function parseSettingsTabFromHash(hash: string): SettingsTabKey {
  const stripped = hash.startsWith('#') ? hash.slice(1) : hash;
  const queryIndex = stripped.indexOf('?');
  if (queryIndex < 0) return DEFAULT_SETTINGS_TAB;
  const params = new URLSearchParams(stripped.slice(queryIndex + 1));
  return resolveSettingsTabKey(params.get('tab'));
}

export function settingsTabPath(key: SettingsTabKey): string {
  return `/settings?tab=${key}`;
}

export function settingsTabHash(key: SettingsTabKey): string {
  return `#${settingsTabPath(key)}`;
}

export function resolveSettingsRedirect(hashOrPath: string): string | null {
  const stripped = hashOrPath.startsWith('#') ? hashOrPath.slice(1) : hashOrPath;
  const normalized = stripped.startsWith('/') ? stripped : `/${stripped}`;
  const queryIndex = normalized.indexOf('?');
  const rawPath = (queryIndex >= 0 ? normalized.slice(0, queryIndex) : normalized).replace(/\/+$/, '');
  const rawQuery = queryIndex >= 0 ? normalized.slice(queryIndex + 1) : '';
  const match = /^\/settings\/([^/]+)$/.exec(rawPath);
  if (!match) return null;

  const params = new URLSearchParams(rawQuery);
  params.set('tab', resolveSettingsTabKey(match[1]));
  return `/settings?${params.toString()}`;
}
