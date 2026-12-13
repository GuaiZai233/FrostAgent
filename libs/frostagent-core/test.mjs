import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { cp, mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { execPath } from 'node:process';
import test from 'node:test';
import { runInNewContext } from 'node:vm';
import { assemble, manifest } from './artifact.mjs';

const { packages } = await assemble();
const trustPath = join(
  import.meta.dirname,
  '../../internal/plugins/artifacts/trust.json',
);
const trust = JSON.parse(await readFile(trustPath, 'utf8'));

test('full UTF-8 packages match the reviewed digests', () => {
  assert.deepEqual(Object.keys(packages), [
    'bundled.json',
    'local.json',
    'local-upgrade.json',
    'sticker.json',
    'sticker-upgrade.json',
  ]);
  for (const [name, bytes] of Object.entries(packages)) {
    assert.equal(createHash('sha256').update(bytes).digest('hex'), trust[name]);
    assert(!bytes.includes('\r'));
    assert(!bytes.includes(import.meta.dirname));
  }
});

test('a relocated CRLF checkout rebuilds identically; normal build never blesses changed code', async (t) => {
  const root = await mkdtemp(join(import.meta.dirname, '.build-test-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const sdk = join(root, 'libs/frostagent-core');
  const output = join(root, 'internal/plugins/artifacts');
  await mkdir(output, { recursive: true });
  await mkdir(sdk, { recursive: true });
  for (const path of [
    'package.json',
    'tsconfig.json',
    'artifact.mjs',
    'build.mjs',
    'src',
    'examples',
  ]) {
    await cp(join(import.meta.dirname, path), join(sdk, path), {
      recursive: true,
    });
  }
  const entry = join(sdk, 'examples/local/main.ts');
  const original = (await readFile(entry, 'utf8')).replaceAll(/\r?\n/g, '\r\n');
  await writeFile(entry, original);
  const pinned = join(output, 'trust.json');
  await cp(trustPath, pinned);
  const build = () =>
    execFileSync(execPath, [join(sdk, 'build.mjs')], { stdio: 'pipe' });
  build();
  for (const [name, bytes] of Object.entries(packages)) {
    assert.equal(await readFile(join(output, name), 'utf8'), bytes);
  }
  await writeFile(
    entry,
    original.replace('call.echo(text)', "call.echo('changed')"),
  );
  assert.throws(build, /Artifact digests differ/);
  assert.deepEqual(await readFile(pinned), await readFile(trustPath));
  assert.equal(
    await readFile(join(output, 'local.json'), 'utf8'),
    packages['local.json'],
  );
});

test('manifest conversion rejects duplicates, undeclared fields, invalid versions and scope', () => {
  const metadata =
    'name: builtin\nversion: 1.0.0\napi_version: ^1.0.0\nmain: main.js\n';
  const permissions = 'permissions:\n  - name: demo.echo\n    reason: echo\n';
  for (const invalid of ['name: builtin', 'source: local', 'unknown: true']) {
    assert.throws(() => manifest('bundled', metadata + invalid, permissions));
  }
  for (const invalid of ['*', '^2.0.0', '1']) {
    assert.throws(() =>
      manifest('bundled', metadata.replace('^1.0.0', invalid), permissions),
    );
  }
  for (const invalid of [
    permissions + '    scope: all',
    permissions + '  - name: demo.echo\n    reason: duplicate',
    permissions.replace('demo.echo', 'demo.count'),
    permissions.replace('reason: echo', 'reason: " "'),
  ]) {
    assert.throws(() => manifest('bundled', metadata, invalid));
  }
});

function load(filename) {
  const js = JSON.parse(packages[filename])['main.js'];
  const dispatch = runInNewContext(`${js}\nP7.dispatch;`);
  return async (method, send, extra = {}) => {
    const wire = JSON.stringify({
      protocolVersion: 1,
      requestId: 'r',
      method,
      payload: 'Hi 雪',
      ...extra,
    });
    return JSON.parse(await dispatch(wire, send));
  };
}

const header = { protocolVersion: 1, requestId: 'r' };
const success = (data) => ({ ...header, ok: true, data });
const failure = {
  ...header,
  ok: false,
  error: {
    code: 'runtime_failed',
    message: 'Runtime failed',
    retryable: false,
  },
};

for (const name of ['bundled.json', 'local.json', 'local-upgrade.json']) {
  test(`${name}: Cordis lifecycle, denied and successful one-shot Bridge calls`, async () => {
    const run = load(name);
    const upgrade = name === 'local-upgrade.json';
    const calls = [];
    const respond = (reply) => (wire) => {
      calls.push(JSON.parse(wire));
      return JSON.stringify(reply);
    };
    assert.deepEqual(await run('invoke', respond(success('early'))), failure);
    assert.deepEqual(await run('start'), success('echo'));
    assert.deepEqual(await run('start'), failure);
    assert.deepEqual(
      await run(
        'invoke',
        respond({ ...header, ok: false, error: { code: 'permission_denied' } }),
      ),
      failure,
    );
    assert.deepEqual(
      await run('invoke', respond(success(upgrade ? '42' : 'Host reply'))),
      success(upgrade ? 'Hi 雪 #42' : 'Host reply'),
    );
    assert.deepEqual(await run('stop'), success('disposed'));
    assert.deepEqual(await run('invoke', respond(success('late'))), failure);
    const expected = {
      ...header,
      method: upgrade ? 'demo.count' : 'demo.echo',
      payload: upgrade ? '' : 'Hi 雪',
    };
    assert.deepEqual(calls, [expected, expected]);
  });
}

test('invalid requests never reach Host; mismatched or malformed replies fail closed', async () => {
  const run = load('local-upgrade.json');
  assert.deepEqual(await run('start'), success('echo'));
  let calls = 0;
  for (const extra of [
    { protocolVersion: 2 },
    { payload: null },
    { method: 'unknown' },
  ]) {
    assert.deepEqual(await run('invoke', () => ++calls, extra), failure);
  }
  assert.equal(calls, 0);
  for (const reply of [
    '{',
    JSON.stringify({ ...success('1'), requestId: 'another' }),
    JSON.stringify({ ...success('1'), protocolVersion: 2 }),
    JSON.stringify(success(1)),
    JSON.stringify(success('1.5')),
    JSON.stringify(success('0')),
  ]) {
    assert.deepEqual(await run('invoke', () => reply), failure);
  }
  assert.deepEqual(await run('stop'), success('disposed'));
});
