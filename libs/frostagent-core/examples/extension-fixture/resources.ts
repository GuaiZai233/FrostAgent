import { defineExtension } from '../../src/extension';
import { base64ToBytes, bytesToBase64 } from '../../src/resources';

function record(value: unknown): Record<string, unknown> {
  if (value === null || typeof value !== 'object' || Array.isArray(value))
    throw Error();
  return value as Record<string, unknown>;
}

function text(value: unknown): string {
  if (typeof value !== 'string') throw Error();
  return value;
}

function size(value: unknown): number {
  if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < 0)
    throw Error();
  return value;
}

function seed(value: unknown): number {
  if (value === undefined) return 0;
  if (
    typeof value !== 'number' ||
    !Number.isSafeInteger(value) ||
    value < 0 ||
    value > 0x7fffffff
  )
    throw Error();
  return value;
}

const patternBlockBytes = 768;

function byteAt(index: number, value: number): number {
  return ((index * 37) ^ (index >>> 7) ^ (index >>> 17) ^ (value * 53)) & 255;
}

function patternBlock(value: number): Uint8Array {
  const block = new Uint8Array(patternBlockBytes);
  for (let index = 0; index < patternBlockBytes; index++)
    block[index] = byteAt(index, value);
  return block;
}

function fillGenerated(target: Uint8Array, value: number) {
  const block = patternBlock(value);
  for (let offset = 0; offset < target.length; offset += patternBlockBytes) {
    const count = Math.min(patternBlockBytes, target.length - offset);
    target.set(
      count === patternBlockBytes ? block : block.subarray(0, count),
      offset,
    );
  }
}

function generated(count: number, value: number): Uint8Array {
  const bytes = new Uint8Array(count);
  fillGenerated(bytes, value);
  return bytes;
}

function generatedView(count: number, value: number): Uint8Array {
  const backing = new Uint8Array(count + 17);
  backing.fill(0xa5);
  const bytes = new Uint8Array(backing.buffer, 5, count);
  fillGenerated(bytes, value);
  return bytes;
}

function matches(bytes: Uint8Array, count: number, value: number): boolean {
  if (!(bytes instanceof Uint8Array) || bytes.length !== count) return false;
  const expected = generated(count, value);
  const toBase64 = (bytes as Uint8Array & { toBase64?: () => string }).toBase64;
  if (typeof toBase64 === 'function')
    return toBase64.call(bytes) === toBase64.call(expected);
  for (let index = 0; index < count; index++)
    if (bytes[index] !== expected[index]) return false;
  return true;
}

/** Controlled resource fixture: files, assets and cache public services. */
export const resources = defineExtension((core) => {
  const files = core.files;
  const assets = core.assets;
  const cache = core.cache;

  const tool = core.tool({
    name: 'fixture_resources',
    description: 'Run one controlled files, assets or cache operation.',
    parameters: {
      type: 'object',
      properties: {
        service: { type: 'string' },
        op: { type: 'string' },
        path: { type: 'string' },
        from: { type: 'string' },
        to: { type: 'string' },
        dataBase64: { type: 'string' },
        ref: { type: 'string' },
        key: { type: 'string' },
        value: {},
        ttlMilliseconds: { type: 'number' },
        size: { type: 'number' },
        seed: { type: 'number' },
      },
      required: ['service', 'op'],
      additionalProperties: false,
    },
    run({ args }) {
      const input = record(JSON.parse(args));
      const service = text(input.service);
      const op = text(input.op);
      if (service === 'files') {
        switch (op) {
          case 'mkdir':
            return JSON.stringify(files.mkdir(text(input.path)));
          case 'write':
            return JSON.stringify(
              files.write(
                text(input.path),
                base64ToBytes(text(input.dataBase64)),
              ),
            );
          case 'read':
            return JSON.stringify(bytesToBase64(files.read(text(input.path))));
          case 'writeGenerated':
            return JSON.stringify(
              files.write(
                text(input.path),
                generatedView(size(input.size), seed(input.seed)),
              ),
            );
          case 'verifyGenerated':
            return JSON.stringify(
              matches(
                files.read(text(input.path)),
                size(input.size),
                seed(input.seed),
              ),
            );
          case 'list':
            return JSON.stringify(files.list(input.path as string));
          case 'move':
            return JSON.stringify(files.move(text(input.from), text(input.to)));
          case 'remove':
            return JSON.stringify(files.remove(text(input.path)));
          default:
            throw Error();
        }
      }
      if (service === 'assets') {
        switch (op) {
          case 'put':
            return JSON.stringify(
              assets.put(base64ToBytes(text(input.dataBase64))),
            );
          case 'get':
            return JSON.stringify(bytesToBase64(assets.get(text(input.ref))));
          case 'putGenerated':
            return JSON.stringify(
              assets.put(generated(size(input.size), seed(input.seed))),
            );
          case 'verifyGenerated':
            return JSON.stringify(
              matches(
                assets.get(text(input.ref)),
                size(input.size),
                seed(input.seed),
              ),
            );
          case 'remove':
            return JSON.stringify(assets.remove(text(input.ref)));
          default:
            throw Error();
        }
      }
      if (service === 'cache') {
        switch (op) {
          case 'set':
            return JSON.stringify(
              cache.set(
                text(input.key),
                input.value,
                typeof input.ttlMilliseconds === 'number'
                  ? input.ttlMilliseconds
                  : 0,
              ),
            );
          case 'get':
            return JSON.stringify(cache.get(text(input.key)));
          case 'delete':
            return JSON.stringify(cache.delete(text(input.key)));
          case 'clear':
            return JSON.stringify(cache.clear());
          default:
            throw Error();
        }
      }
      throw Error();
    },
  });

  return () => {
    tool();
  };
});
