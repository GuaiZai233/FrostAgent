import assert from 'node:assert/strict';
import { readFile, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { argv } from 'node:process';
import { assemble } from './artifact.mjs';

const output = join(import.meta.dirname, '../../internal/plugins/artifacts');
const trustFile = join(output, 'trust.json');
const { packages, trust } = await assemble();
if (argv.length === 3 && argv[2] === '--update-trust') {
  await writeFile(trustFile, JSON.stringify(trust, null, 2) + '\n');
} else {
  assert.equal(argv.length, 2, 'unexpected build argument');
  assert.deepEqual(
    trust,
    JSON.parse(await readFile(trustFile, 'utf8')),
    'Artifact digests differ from the reviewed trust.json',
  );
}
for (const [name, bytes] of Object.entries(packages)) {
  await writeFile(join(output, name), bytes);
}
