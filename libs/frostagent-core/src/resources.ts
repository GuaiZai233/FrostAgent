/**
 * Controlled Phase 3B resource SDK. It speaks only the public `files`,
 * `assets` and `cache` service operations over the host bridge; owner identity
 * is always supplied by the Host and quotas can only be changed by trusted Host
 * code, never by guest scripts.
 */

export interface ResourceCall {
  call(operation: string, input?: unknown): unknown;
}

export interface ResourceBytes {
  put(operation: string, input: unknown, bytes: Uint8Array): unknown;
  get(operation: string, input: unknown): Uint8Array;
}

function checkedBytes(value: unknown): Uint8Array {
  if (!(value instanceof Uint8Array)) throw Error();
  return value;
}

export interface FileEntry {
  name: string;
  path: string;
  dir: boolean;
  size: number;
}

export interface FilesApi {
  mkdir(path: string): boolean;
  write(path: string, bytes: Uint8Array): number;
  read(path: string): Uint8Array;
  list(path?: string): FileEntry[];
  move(from: string, to: string): boolean;
  remove(path: string): boolean;
}

export interface AssetsApi {
  put(bytes: Uint8Array): string;
  get(ref: string): Uint8Array;
  remove(ref: string): boolean;
}

export interface CacheApi {
  set(key: string, value: unknown, ttlMilliseconds?: number): boolean;
  get(key: string): unknown;
  delete(key: string): boolean;
  clear(): number;
}

const alphabet =
  'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/';

export function bytesToBase64(bytes: Uint8Array): string {
  let out = '';
  for (let i = 0; i < bytes.length; i += 3) {
    const a = bytes[i]!;
    const b = i + 1 < bytes.length ? bytes[i + 1]! : 0;
    const c = i + 2 < bytes.length ? bytes[i + 2]! : 0;
    out += alphabet[a >> 2];
    out += alphabet[((a & 3) << 4) | (b >> 4)];
    out += i + 1 < bytes.length ? alphabet[((b & 15) << 2) | (c >> 6)] : '=';
    out += i + 2 < bytes.length ? alphabet[c & 63] : '=';
  }
  return out;
}

export function base64ToBytes(text: string): Uint8Array {
  if (typeof text !== 'string') throw Error();
  while (text.endsWith('=')) text = text.slice(0, -1);
  const bytes: number[] = [];
  let buffer = 0;
  let bits = 0;
  for (const char of text) {
    const value = alphabet.indexOf(char);
    if (value < 0) throw Error();
    buffer = (buffer << 6) | value;
    bits += 6;
    if (bits >= 8) {
      bits -= 8;
      bytes.push((buffer >> bits) & 255);
    }
  }
  return Uint8Array.from(bytes);
}

export function createFiles(
  service: ResourceCall,
  bytes?: ResourceBytes,
): FilesApi {
  const call = (operation: string, input: unknown = {}) =>
    service.call(operation, input);
  return Object.freeze({
    mkdir(path: string) {
      return call('mkdir', { path }) === true;
    },
    write(path: string, data: Uint8Array) {
      const value = checkedBytes(data);
      if (bytes) {
        const size = bytes.put('write', { path }, value);
        if (typeof size !== 'number') throw Error();
        return size;
      }
      const size = call('write', { path, dataBase64: bytesToBase64(value) });
      if (typeof size !== 'number') throw Error();
      return size;
    },
    read(path: string) {
      if (bytes) return checkedBytes(bytes.get('read', { path }));
      const value = call('read', { path });
      if (typeof value !== 'string') throw Error();
      return base64ToBytes(value);
    },
    list(path = '') {
      const value = call('list', { path });
      if (!Array.isArray(value)) throw Error();
      return value as FileEntry[];
    },
    move(from: string, to: string) {
      return call('move', { from, to }) === true;
    },
    remove(path: string) {
      return call('remove', { path }) === true;
    },
  });
}

export function createAssets(
  service: ResourceCall,
  bytes?: ResourceBytes,
): AssetsApi {
  const call = (operation: string, input: unknown = {}) =>
    service.call(operation, input);
  return Object.freeze({
    put(data: Uint8Array) {
      const value = checkedBytes(data);
      if (bytes) {
        const ref = bytes.put('put', {}, value);
        if (typeof ref !== 'string') throw Error();
        return ref;
      }
      const ref = call('put', { dataBase64: bytesToBase64(value) });
      if (typeof ref !== 'string') throw Error();
      return ref;
    },
    get(ref: string) {
      if (bytes) return checkedBytes(bytes.get('get', { ref }));
      const value = call('get', { ref });
      if (typeof value !== 'string') throw Error();
      return base64ToBytes(value);
    },
    remove(ref: string) {
      return call('remove', { ref }) === true;
    },
  });
}

export function createCache(service: ResourceCall): CacheApi {
  const call = (operation: string, input: unknown) =>
    service.call(operation, input);
  return Object.freeze({
    set(key: string, value: unknown, ttlMilliseconds = 0) {
      return call('set', { key, value, ttlMilliseconds }) === true;
    },
    get(key: string) {
      return call('get', { key });
    },
    delete(key: string) {
      return call('delete', { key }) === true;
    },
    clear() {
      const count = call('clear', {});
      if (typeof count !== 'number') throw Error();
      return count;
    },
  });
}
