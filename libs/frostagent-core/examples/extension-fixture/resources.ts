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
