import { readFile, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { argv, stdout } from 'node:process';
import { fileURLToPath } from 'node:url';
import { build } from 'esbuild';

// Only reviewed fixture entries are built. These files are not Host artifacts
// and never enter internal/plugins/artifacts or its trust list.
const fixtures = {
  'extension-provider': { name: 'provider', source: 'plugin' },
  'extension-consumer': { name: 'consumer', source: 'plugin' },
  'extension-storage': { name: 'storage', source: 'storage' },
  'extension-storage-fail': { name: 'storageFail', source: 'storage-fail' },
  'extension-resources': { name: 'resources', source: 'resources' },
  'extension-model': { name: 'model', source: 'model' },
  'extension-model-consumer': { name: 'modelConsumer', source: 'model-consumer' },
  'extension-agent': { name: 'agent', source: 'agent' },
  'extension-dialogue-agent': { name: 'dialogueAgent', source: 'dialogue-agent' },
};

export async function assembleExtensionFixtures() {
  const packages = {};
  for (const [id, { name, source }] of Object.entries(fixtures)) {
    const result = await build({
      absWorkingDir: import.meta.dirname,
      stdin: {
        contents: `import { createExtensionDispatch } from './src/extension';
          import { ${name} } from './examples/extension-fixture/${source}';
          export const dispatch = createExtensionDispatch(${name});`,
        resolveDir: import.meta.dirname,
      },
      bundle: true,
      write: false,
      format: 'iife',
      globalName: 'FrostExtension',
      platform: 'neutral',
      target: 'es2022',
      minifyWhitespace: true,
    });
    const js = result.outputFiles[0].text.replaceAll('\r\n', '\n');
    packages[id] = { fixture: id, script: js };
  }
  return packages;
}

export function fixturePath(id) {
  return join(import.meta.dirname, 'fixtures', `${id}.bundle`);
}

if (argv[1] === fileURLToPath(import.meta.url)) {
  if (argv[2] !== '--write' || argv.length !== 3) {
    throw Error('usage: node extension-fixture.mjs --write');
  }
  const packages = await assembleExtensionFixtures();
  for (const [id, pkg] of Object.entries(packages)) {
    await writeFile(fixturePath(id), pkg.script);
  }
  stdout.write(
    `wrote ${Object.keys(packages).length} controlled extension fixtures\n`,
  );
}

export async function verifyExtensionFixtures() {
  const packages = await assembleExtensionFixtures();
  for (const [id, pkg] of Object.entries(packages)) {
    const checkedIn = await readFile(fixturePath(id), 'utf8');
    if (checkedIn !== pkg.script) {
      throw Error(
        `fixture ${id} differs from its controlled TypeScript source`,
      );
    }
  }
  return packages;
}
