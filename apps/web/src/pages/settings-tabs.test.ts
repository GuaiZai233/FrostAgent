import assert from 'node:assert/strict';
import test from 'node:test';
import {
  DEFAULT_SETTINGS_TAB,
  SETTINGS_TABS,
  parseSettingsTabFromHash,
  resolveSettingsRedirect,
  resolveSettingsTabKey,
  settingsTabHash,
  settingsTabPath,
} from './settings-tabs.ts';

test('parseSettingsTabFromHash falls back to the first tab when tab query is absent or unknown', () => {
  assert.equal(DEFAULT_SETTINGS_TAB, SETTINGS_TABS[0].key);
  assert.equal(parseSettingsTabFromHash(''), 'storage');
  assert.equal(parseSettingsTabFromHash('#/settings'), 'storage');
  assert.equal(parseSettingsTabFromHash('#/settings?tab='), 'storage');
  assert.equal(parseSettingsTabFromHash('#/settings?tab=unknown-key'), 'storage');
  assert.equal(parseSettingsTabFromHash('#/settings?tab=constructor'), 'storage');
  assert.equal(parseSettingsTabFromHash('#/settings?tab=__proto__'), 'storage');
  assert.equal(parseSettingsTabFromHash('#/settings?tab=toString'), 'storage');
  assert.equal(parseSettingsTabFromHash('/settings?foo=bar'), 'storage');
  assert.equal(resolveSettingsTabKey('hasOwnProperty'), 'storage');
});

test('parseSettingsTabFromHash resolves all valid tabs, aliases, and surrounding query params', () => {
  for (const tab of SETTINGS_TABS) {
    assert.equal(parseSettingsTabFromHash(settingsTabHash(tab.key)), tab.key);
    assert.equal(parseSettingsTabFromHash(settingsTabPath(tab.key)), tab.key);
  }
  assert.equal(parseSettingsTabFromHash('#/settings?foo=1&tab=credentials&bar=2'), 'credentials');
  assert.equal(parseSettingsTabFromHash('#/settings?tab=behavior'), 'backend');
  assert.equal(resolveSettingsTabKey('  BACKUP '), 'backup');
  assert.equal(resolveSettingsTabKey('behavior'), 'backend');
});

test('resolveSettingsRedirect maps legacy /settings/* routes to /settings?tab=*', () => {
  assert.equal(resolveSettingsRedirect('#/settings/storage'), '/settings?tab=storage');
  assert.equal(resolveSettingsRedirect('#/settings/backup'), '/settings?tab=backup');
  assert.equal(resolveSettingsRedirect('#/settings/backend'), '/settings?tab=backend');
  assert.equal(resolveSettingsRedirect('#/settings/behavior'), '/settings?tab=backend');
  assert.equal(resolveSettingsRedirect('#/settings/frontend'), '/settings?tab=frontend');
  assert.equal(resolveSettingsRedirect('#/settings/credentials'), '/settings?tab=credentials');
  assert.equal(resolveSettingsRedirect('#/settings/commands'), '/settings?tab=commands');
  assert.equal(resolveSettingsRedirect('/settings/backup/'), '/settings?tab=backup');
  assert.equal(resolveSettingsRedirect('#/settings/credentials?from=notice'), '/settings?from=notice&tab=credentials');
});

test('resolveSettingsRedirect ignores non-subpath routes', () => {
  assert.equal(resolveSettingsRedirect('/settings'), null);
  assert.equal(resolveSettingsRedirect('#/settings?tab=backup'), null);
  assert.equal(resolveSettingsRedirect('#/overview'), null);
  assert.equal(resolveSettingsRedirect('#/security'), null);
  assert.equal(resolveSettingsRedirect('#/settings/a/b'), null);
});
