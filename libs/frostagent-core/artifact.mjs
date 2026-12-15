import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { join } from 'node:path';
import { build } from 'esbuild';
import { parseDocument } from 'yaml';

// Only the reviewed repository fixtures are build inputs. No directory discovery.
const stickerPermissions = [
  'agent.tools.register',
  'agent.plugin_context.modify',
  'stickers.read',
  'stickers.collect',
  'stickers.summarize',
  'messages.send',
];
const examples = {
  bundled: ['builtin', '1.0.0', ['demo.echo']],
  local: ['localdemo', '1.0.0', ['demo.echo']],
  'local-upgrade': ['localdemo', '1.1.0', ['demo.echo', 'demo.count']],
  sticker: ['sticker', '1.0.0', stickerPermissions],
  'sticker-upgrade': ['sticker', '1.1.0', stickerPermissions],
};

function yaml(source) {
  const document = parseDocument(source);
  for (const issue of [...document.errors, ...document.warnings]) throw issue;
  return document.toJS({ maxAliasCount: 0 });
}

export function manifest(id, metadataSource, permissionsSource) {
  const [name, version, expected] = examples[id];
  const metadata = yaml(metadataSource);
  assert.deepEqual(metadata, {
    name,
    version,
    api_version: name === 'sticker' ? '^1.1.0' : '^1.0.0',
    main: 'main.js',
  });
  const declaration = yaml(permissionsSource);
  assert.deepEqual(Object.keys(declaration), ['permissions']);
  const permissions = declaration.permissions.map((item) => {
    assert.deepEqual(Object.keys(item).sort(), ['name', 'reason']);
    assert(typeof item.reason === 'string' && item.reason.trim());
    return item.name;
  });
  assert.deepEqual(permissions, expected);
  return {
    metadata: {
      name,
      version,
      api_version: metadata.api_version,
      main: metadata.main,
    },
    permissions,
  };
}

export async function assemble() {
  const packages = {};
  const trust = {};
  for (const id of Object.keys(examples)) {
    const directory = join(import.meta.dirname, 'examples', id);
    const info = manifest(
      id,
      await readFile(join(directory, 'metadata.yml'), 'utf8'),
      await readFile(join(directory, 'permissions.yml'), 'utf8'),
    );
    const sticker = info.metadata.name === 'sticker';
    const result = await build({
      absWorkingDir: import.meta.dirname,
      stdin: {
        contents: `import { createDispatch } from './src/${sticker ? 'sticker-runtime' : 'runtime'}';
          import activate from './examples/${id}/main';
          export const dispatch = createDispatch(activate);`,
        resolveDir: import.meta.dirname,
      },
      bundle: true,
      write: false,
      format: 'iife',
      globalName: sticker ? 'P8' : 'P7',
      platform: 'neutral',
      target: 'es2022',
      // Omit generated source-path comments, not identifiers or JS semantics.
      minifyWhitespace: true,
    });
    const filename = `${id}.json`;
    const js = result.outputFiles[0].text.replaceAll('\r\n', '\n');
    const bytes = JSON.stringify({ ...info, 'main.js': js }) + '\n';
    packages[filename] = bytes;
    trust[filename] = createHash('sha256').update(bytes).digest('hex');
  }
  return { packages, trust };
}
