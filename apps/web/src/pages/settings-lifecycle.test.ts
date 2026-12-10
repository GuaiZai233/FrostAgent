import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { backendSettingGroups, dedicatedSettingKeys, settingFields } from './backend-setting-fields.ts';

type LifecycleEntry = {
  key: string;
  scope: string;
  catalog: string;
  instanceRestart: boolean;
  controlRestart: boolean;
  sqlHot: boolean;
  frontend: string;
  seed: string | null;
};

test('frontend lifecycle metadata matches the reviewed backend inventory', () => {
  const rows: LifecycleEntry[] = JSON.parse(readFileSync(
    new URL('../../../../internal/settingscontract/testdata/lifecycle.json', import.meta.url), 'utf8',
  ));
  assert.ok(Array.isArray(rows) && rows.length > 0, 'lifecycle inventory must contain entries');
  const entries = new Map<string, string>();
  const hiddenRegisteredKeys = new Set([
    'ACTIONSCAT_DISPATCH_TOKEN',
    'ACTIONSCAT_ENABLED',
    'ACTIONSCAT_ENDPOINT',
    'ACTIONSCAT_MANAGEMENT_TOKEN',
    'LOG_STORAGE_MIB',
  ]);
  for (const row of rows) {
    const { key, frontend: expected } = row;
    assert.deepEqual(Object.keys(row).sort(), [
      'catalog', 'controlRestart', 'frontend', 'instanceRestart', 'key', 'scope', 'seed', 'sqlHot',
    ], `${key}: lifecycle inventory schema drift`);
    assert.ok(typeof key === 'string' && key.length > 0 && !entries.has(key), `${key}: empty or duplicate inventory key`);
    assert.ok(['instance', 'global', 'shared'].includes(row.scope), `${key}: invalid scope`);
    assert.ok(['absent', 'live', 'restart'].includes(row.catalog), `${key}: invalid catalog state`);
    assert.ok(['hot', 'reload', 'dedicated', 'hidden'].includes(expected), `${key}: invalid frontend state`);
    for (const field of ['instanceRestart', 'controlRestart', 'sqlHot'] as const) {
      assert.equal(typeof row[field], 'boolean', `${key}: invalid ${field}`);
    }
    assert.ok(row.seed === null || typeof row.seed === 'string', `${key}: invalid seed`);
    entries.set(key, expected);
    const expectedRegistration = expected === 'hot' || expected === 'reload' || hiddenRegisteredKeys.has(key);
    assert.equal(Object.hasOwn(settingFields, key), expectedRegistration, `${key}: unexpected settingFields registration`);
    const field = settingFields[key];
    const visible = field && backendSettingGroups.includes(field.group);
    const actual = dedicatedSettingKeys.has(key) ? 'dedicated' : visible ? (field.hot ? 'hot' : 'reload') : 'hidden';
    assert.equal(actual, expected, `${key}: frontend lifecycle=${actual}, inventory=${expected}`);
    if (field) {
      assert.equal(field.hot === true, row.sqlHot, `${key}: frontend instance lifecycle differs from SQL`);
      assert.equal(Boolean(field.controlPlaneHint), row.controlRestart, `${key}: frontend Control Plane hint disagrees with inventory`);
    }
  }
  for (const key of [...Object.keys(settingFields), ...dedicatedSettingKeys]) {
    assert.ok(entries.has(key), `${key}: frontend field has no lifecycle inventory entry`);
  }
});
