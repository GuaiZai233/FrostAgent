import { Context, FiberState } from 'cordis';
import {
  createStorage,
  type StorageApi,
  type StorageDeclaration,
} from './storage';
import {
  createAssets,
  createCache,
  createFiles,
  type AssetsApi,
  type CacheApi,
  type FilesApi,
} from './resources';

/**
 * Experimental extension boundary used only by controlled fixtures. It is not
 * a stable third-party SDK, does not change the existing P7 artifact format and
 * grants no authority by itself: the Host verifies the script digest, validates
 * the declaration and authorizes every bridge request.
 */
export interface ExtensionCall {
  service(name: string, operation: string, input?: unknown): unknown;
  capability(name: string, operation: string, input?: unknown): unknown;
}

export interface ExtensionToolInput {
  name: string;
  args: string;
  [field: string]: unknown;
}

export interface ExtensionTool {
  name: string;
  description: string;
  parameters: Record<string, unknown>;
  run(
    input: Readonly<ExtensionToolInput>,
    call: Readonly<ExtensionCall>,
  ): string | Promise<string>;
}

export type ExtensionServiceHandler = (
  input: unknown,
  call: Readonly<ExtensionCall>,
) => unknown;

export type ExtensionNext = (value?: unknown) => unknown;

export type ExtensionEventHandler = (
  event: unknown,
  next: ExtensionNext | undefined,
  call: Readonly<ExtensionCall>,
) => unknown;

export interface ExtensionServiceHandle {
  call(operation: string, input?: unknown): unknown;
}

export interface ExtensionRequireOptions {
  optional?: boolean;
}

export interface ExtensionEventOptions {
  middleware?: boolean;
  prepend?: boolean;
}

export interface ExtensionCore {
  /** Declare and implement one provided public service. */
  service(
    name: string,
    operations: Record<string, ExtensionServiceHandler>,
  ): () => void;
  /** Declare and address one required or optional public service dependency. */
  require(
    name: string,
    options?: ExtensionRequireOptions,
  ): ExtensionServiceHandle;
  /** Declare one event listener; middleware handlers may call next once. */
  on(
    name: string,
    handler: ExtensionEventHandler,
    options?: ExtensionEventOptions,
  ): () => void;
  /** Declare and address one narrow host capability. */
  capability(name: string): ExtensionServiceHandle;
  /** Register one ordinary tool definition for a host adapter to publish. */
  tool(tool: ExtensionTool): () => void;
  /**
   * Declarative storage bound to this extension's own plugin owner via the
   * public `storage` service. Accessing it declares the required service.
   */
  readonly storage: StorageApi;
  /**
   * Private virtual file roots (`data/`, `cache/`, `temp/`) bound to this
   * extension's own plugin owner via the public `files` service.
   */
  readonly files: FilesApi;
  /** Opaque per-owner asset references via the public `assets` service. */
  readonly assets: AssetsApi;
  /** Caller-scoped in-memory JSON cache via the public `cache` service. */
  readonly cache: CacheApi;
}

export type ExtensionPlugin = (core: Readonly<ExtensionCore>) => () => void;

export function defineExtension(activate: ExtensionPlugin): ExtensionPlugin {
  return activate;
}

declare module 'cordis' {
  interface Context {
    frostagent_extension: Readonly<ExtensionCore>;
  }
}

type Send = (wire: string, bytes?: Uint8Array) => string | Uint8Array;

interface ServiceRegistration {
  operations: Map<string, ExtensionServiceHandler>;
}

interface EventRegistration {
  handler: ExtensionEventHandler;
  middleware: boolean;
  prepend: boolean;
}

interface ActiveRequest {
  requestId: string;
  send: Send;
}

const serviceName = /^[a-z][a-z0-9_.-]{0,63}$/;
const operationName = /^[a-z][a-z0-9_]{0,63}$/;
const eventName = /^[a-z][a-z0-9_./-]{0,63}$/;
const capabilityName = /^[a-z][a-z0-9_.-]{0,63}$/;
const toolName = /^[a-z][a-z0-9_]{0,63}$/;

function isObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

export function createExtensionDispatch(activate: ExtensionPlugin) {
  const services = new Map<string, ServiceRegistration>();
  const requires = new Map<string, { optional: boolean }>();
  const events = new Map<string, EventRegistration>();
  const capabilities = new Map<string, true>();
  const tools = new Map<string, ExtensionTool>();
  let current: ActiveRequest | undefined;
  let sealed = false;
  let dispose: (() => Promise<void>) | undefined;
  let active = false;

  function decodeReply(wire: unknown, requestId: string): unknown {
    if (typeof wire !== 'string') throw Error();
    const reply: unknown = JSON.parse(wire);
    if (
      !isObject(reply) ||
      reply.protocolVersion !== 1 ||
      reply.requestId !== requestId ||
      reply.ok !== true ||
      typeof reply.data !== 'string'
    )
      throw Error();
    return JSON.parse(reply.data);
  }

  function requestWire(
    method: string,
    payload: unknown,
  ): [ActiveRequest, string] {
    const request = current;
    if (!request) throw Error();
    return [
      request,
      JSON.stringify({
        protocolVersion: 1,
        requestId: request.requestId,
        method,
        payload: JSON.stringify(payload),
      }),
    ];
  }

  function bridge(method: string, payload: unknown): unknown {
    const [request, wire] = requestWire(method, payload);
    return decodeReply(request.send(wire), request.requestId);
  }

  function serviceDependency(name: string, operation: string) {
    if (!serviceName.test(name) || !operationName.test(operation))
      throw Error();
    if (!requires.get(name)) throw Error();
  }

  function callService(name: string, operation: string, input?: unknown) {
    serviceDependency(name, operation);
    return bridge('service.call', {
      service: name,
      operation,
      input: JSON.stringify(input === undefined ? null : input),
    });
  }

  function callServicePutBytes(
    name: string,
    operation: string,
    input: unknown,
    bytes: Uint8Array,
  ) {
    serviceDependency(name, operation);
    if (!(bytes instanceof Uint8Array)) throw Error();
    const [request, wire] = requestWire('service.putBytes', {
      service: name,
      operation,
      input: JSON.stringify(input === undefined ? null : input),
    });
    return decodeReply(request.send(wire, bytes), request.requestId);
  }

  function callServiceGetBytes(
    name: string,
    operation: string,
    input: unknown,
  ): Uint8Array {
    serviceDependency(name, operation);
    const [request, wire] = requestWire('service.getBytes', {
      service: name,
      operation,
      input: JSON.stringify(input === undefined ? null : input),
    });
    const result = request.send(wire);
    if (result instanceof Uint8Array) return result;
    if (typeof result === 'string') decodeReply(result, request.requestId);
    throw Error();
  }

  function callCapability(name: string, operation: string, input?: unknown) {
    if (!capabilityName.test(name) || !operationName.test(operation))
      throw Error();
    if (!capabilities.has(name)) throw Error();
    return bridge('host.call', {
      capability: name,
      operation,
      input: JSON.stringify(input === undefined ? null : input),
    });
  }

  function makeCall(): Readonly<ExtensionCall> {
    return Object.freeze({
      service(name: string, operation: string, input?: unknown) {
        return callService(name, operation, input);
      },
      capability(name: string, operation: string, input?: unknown) {
        return callCapability(name, operation, input);
      },
    });
  }

  function clearRegistrations() {
    services.clear();
    requires.clear();
    events.clear();
    capabilities.clear();
    tools.clear();
  }

  async function start() {
    if (sealed || active || dispose) throw Error();
    const root = new Context();
    let retired = false;
    const check = () => {
      if (retired || sealed) throw Error();
    };
    const plugin = root.inject(['frostagent_extension'], (ctx) => {
      ctx.effect(() => activate(ctx.frostagent_extension));
    });
    function requireService(
      name: string,
      options?: ExtensionRequireOptions,
    ): ExtensionServiceHandle {
      check();
      if (typeof name !== 'string' || !serviceName.test(name)) throw Error();
      if (options !== undefined && !isObject(options)) throw Error();
      if (options && Object.keys(options).some((key) => key !== 'optional'))
        throw Error();
      const optional = options?.optional === true;
      const existing = requires.get(name);
      if (existing) {
        if (existing.optional !== optional) throw Error();
      } else {
        requires.set(name, { optional });
      }
      return Object.freeze({
        call(operation: string, input?: unknown) {
          return callService(name, operation, input);
        },
      });
    }

    let storage: StorageApi | undefined;
    let storageDeclaration: StorageDeclaration | undefined;
    let files: FilesApi | undefined;
    let assets: AssetsApi | undefined;
    let cache: CacheApi | undefined;
    const core: ExtensionCore = {
      service(name, operations) {
        check();
        if (
          typeof name !== 'string' ||
          !serviceName.test(name) ||
          services.has(name) ||
          !isObject(operations)
        )
          throw Error();
        const entries = Object.entries(operations);
        if (!entries.length) throw Error();
        const registered: ServiceRegistration = { operations: new Map() };
        for (const [operation, handler] of entries) {
          if (
            !operationName.test(operation) ||
            typeof handler !== 'function' ||
            registered.operations.has(operation)
          )
            throw Error();
          registered.operations.set(operation, handler);
        }
        services.set(name, registered);
        return () => {
          if (services.get(name) === registered) services.delete(name);
        };
      },
      require: requireService,
      on(name, handler, options) {
        check();
        if (
          typeof name !== 'string' ||
          !eventName.test(name) ||
          name === 'invoke' ||
          events.has(name) ||
          typeof handler !== 'function'
        )
          throw Error();
        if (options !== undefined && !isObject(options)) throw Error();
        if (
          options &&
          Object.keys(options).some(
            (key) => key !== 'middleware' && key !== 'prepend',
          )
        )
          throw Error();
        const registered: EventRegistration = {
          handler,
          middleware: options?.middleware === true,
          prepend: options?.prepend === true,
        };
        events.set(name, registered);
        return () => {
          if (events.get(name) === registered) events.delete(name);
        };
      },
      capability(name) {
        check();
        if (typeof name !== 'string' || !capabilityName.test(name))
          throw Error();
        capabilities.set(name, true);
        return Object.freeze({
          call(operation: string, input?: unknown) {
            return callCapability(name, operation, input);
          },
        });
      },
      tool(tool) {
        check();
        const { name, description, parameters, run } = tool;
        if (
          typeof name !== 'string' ||
          !toolName.test(name) ||
          tools.has(name) ||
          typeof description !== 'string' ||
          !description.trim() ||
          !isObject(parameters) ||
          parameters.type !== 'object' ||
          typeof run !== 'function'
        )
          throw Error();
        const registered = { name, description, parameters, run };
        tools.set(name, registered);
        return () => {
          if (tools.get(name) === registered) tools.delete(name);
        };
      },
      get storage() {
        check();
        if (!storage) {
          storage = createStorage(requireService('storage'), (declaration) => {
            check();
            if (storageDeclaration !== undefined) throw Error();
            storageDeclaration = declaration;
          });
        }
        return storage;
      },
      get files() {
        check();
        if (!files) {
          files = createFiles(requireService('files'), {
            put(operation, input, bytes) {
              return callServicePutBytes('files', operation, input, bytes);
            },
            get(operation, input) {
              return callServiceGetBytes('files', operation, input);
            },
          });
        }
        return files;
      },
      get assets() {
        check();
        if (!assets) {
          assets = createAssets(requireService('assets'), {
            put(operation, input, bytes) {
              return callServicePutBytes('assets', operation, input, bytes);
            },
            get(operation, input) {
              return callServiceGetBytes('assets', operation, input);
            },
          });
        }
        return assets;
      },
      get cache() {
        check();
        if (!cache) cache = createCache(requireService('cache'));
        return cache;
      },
    };
    const release = root.reflect.provide(
      'frostagent_extension',
      Object.freeze(core),
    );
    dispose = async () => {
      retired = true;
      try {
        await plugin.dispose();
      } finally {
        await release();
        requires.clear();
        capabilities.clear();
      }
      if (
        plugin.state !== FiberState.DISPOSED ||
        root.reflect.get('frostagent_extension')
      )
        throw Error();
    };
    try {
      await plugin;
      if (
        plugin.state !== FiberState.ACTIVE ||
        (!services.size &&
          !requires.size &&
          !events.size &&
          !capabilities.size &&
          !tools.size)
      )
        throw Error();
      sealed = true;
      const declaration = JSON.stringify({
        services: [...services].map(([name, registration]) => ({
          name,
          operations: [...registration.operations.keys()],
        })),
        requires: [...requires].map(([name, options]) => ({
          name,
          optional: options.optional,
        })),
        events: [...events].map(([name, registration]) => ({
          name,
          middleware: registration.middleware,
          prepend: registration.prepend,
        })),
        tools: [...tools.values()].map(({ name, description, parameters }) => ({
          name,
          description,
          parameters,
        })),
        capabilities: [...capabilities.keys()],
        ...(storageDeclaration === undefined
          ? {}
          : { storage: storageDeclaration }),
      });
      active = true;
      return declaration;
    } catch (error) {
      try {
        await dispose();
      } finally {
        clearRegistrations();
        dispose = undefined;
        sealed = false;
      }
      throw error;
    }
  }

  async function run(
    method: string,
    payload: string,
    requestId: string,
    send: Send,
  ) {
    if (method === 'start' && !dispose) return start();
    if (method === 'stop' && active && dispose) {
      active = false;
      sealed = true;
      await dispose();
      if (
        services.size ||
        requires.size ||
        events.size ||
        capabilities.size ||
        tools.size
      )
        throw Error();
      dispose = undefined;
      return 'disposed';
    }
    if (
      !active ||
      (method !== 'service' && method !== 'event' && method !== 'tool')
    )
      throw Error();
    const input: unknown = JSON.parse(payload);
    if (!isObject(input)) throw Error();
    const previous = current;
    current = { requestId, send };
    try {
      if (method === 'service') {
        const { service: serviceId, operation, input: rawInput } = input;
        if (
          typeof serviceId !== 'string' ||
          typeof operation !== 'string' ||
          typeof rawInput !== 'string'
        )
          throw Error();
        const handler = services.get(serviceId)?.operations.get(operation);
        if (!handler) throw Error();
        const value: unknown = JSON.parse(rawInput);
        const result = await handler(value, makeCall());
        return JSON.stringify(result === undefined ? null : result);
      }
      if (method === 'event') {
        const { name, event: rawEvent, canNext } = input;
        if (
          typeof name !== 'string' ||
          typeof rawEvent !== 'string' ||
          typeof input.mode !== 'string' ||
          typeof canNext !== 'boolean'
        )
          throw Error();
        const registration = events.get(name);
        if (!registration) throw Error();
        if (canNext && (input.mode !== 'waterfall' || !registration.middleware))
          throw Error();
        const eventValue: unknown = JSON.parse(rawEvent);
        let nexted = false;
        const next: ExtensionNext | undefined = canNext
          ? (...args: unknown[]) => {
              if (nexted || args.length > 1) throw Error();
              nexted = true;
              return bridge('event.next', {
                value: args.length === 1 ? args[0] : eventValue,
              });
            }
          : undefined;
        const result = await registration.handler(eventValue, next, makeCall());
        return JSON.stringify(result === undefined ? null : result);
      }
      const { name, args } = input;
      if (typeof name !== 'string' || typeof args !== 'string') throw Error();
      const tool = tools.get(name);
      if (!tool) throw Error();
      const result = await tool.run(Object.freeze({ name, args }), makeCall());
      if (typeof result !== 'string') throw Error();
      return result;
    } finally {
      current = previous;
    }
  }

  return async function dispatch(wire: string, send: Send) {
    let requestId = '';
    try {
      const request: unknown = JSON.parse(wire);
      if (
        !isObject(request) ||
        typeof request.requestId !== 'string' ||
        !request.requestId
      )
        throw Error();
      requestId = request.requestId;
      if (
        request.protocolVersion !== 1 ||
        typeof request.method !== 'string' ||
        typeof request.payload !== 'string'
      )
        throw Error();
      const data = await run(request.method, request.payload, requestId, send);
      if (typeof data !== 'string') throw Error();
      return JSON.stringify({ protocolVersion: 1, requestId, ok: true, data });
    } catch {
      return JSON.stringify({
        protocolVersion: 1,
        requestId,
        ok: false,
        error: {
          code: 'runtime_failed',
          message: 'Runtime failed',
          retryable: false,
        },
      });
    }
  };
}
