import { Context, FiberState } from 'cordis';
import type { FrostAgentCore, Plugin, Tool, ToolCall } from './index';

declare module 'cordis' {
  interface Context {
    frostagent_core: Readonly<FrostAgentCore>;
  }
}

type Send = (wire: string) => string;
type Subscriber = Parameters<FrostAgentCore['subscribe']>[1];

function isObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

export function createDispatch(activate: Plugin) {
  const tools = new Map<string, Tool>();
  const subscriptions = new Map<string, { handler: Subscriber }>();
  let metadata: Record<string, unknown> | undefined;
  let dispose: (() => Promise<void>) | undefined;
  let active = false;

  async function start() {
    const root = new Context();
    let retired = false;
    const plugin = root.inject(['frostagent_core'], (ctx) => {
      ctx.effect(() => activate(ctx.frostagent_core));
    });
    const core: FrostAgentCore = {
      tool(tool) {
        const { name, description, parameters, run } = tool;
        if (
          retired ||
          typeof name !== 'string' ||
          !/^[a-z][a-z0-9_]{0,63}$/.test(name) ||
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
      subscribe(name, handler) {
        if (
          retired ||
          typeof name !== 'string' ||
          !/^[a-z][a-z0-9_.]{0,63}$/.test(name) ||
          name === 'invoke' ||
          subscriptions.has(name) ||
          typeof handler !== 'function'
        )
          throw Error();
        const registered = { handler };
        subscriptions.set(name, registered);
        return () => {
          if (subscriptions.get(name) === registered)
            subscriptions.delete(name);
        };
      },
      metadata(value) {
        if (retired || metadata || !isObject(value)) throw Error();
        const registered = { ...value };
        metadata = registered;
        return () => {
          if (metadata === registered) metadata = undefined;
        };
      },
    };
    const release = root.reflect.provide(
      'frostagent_core',
      Object.freeze(core),
    );
    dispose = async () => {
      retired = true;
      try {
        await plugin.dispose();
      } finally {
        await release();
      }
      if (
        plugin.state !== FiberState.DISPOSED ||
        root.reflect.get('frostagent_core')
      )
        throw Error();
    };
    try {
      await plugin;
      if (
        plugin.state !== FiberState.ACTIVE ||
        (!tools.size && !subscriptions.size)
      )
        throw Error();
      const declaration = JSON.stringify({
        tools: [...tools.values()].map(({ name, description, parameters }) => ({
          name,
          description,
          parameters,
        })),
        subscriptions: [...subscriptions.keys()],
        metadata,
      });
      active = true;
      return declaration;
    } catch (error) {
      try {
        await dispose();
      } finally {
        // Activation may have failed before returning its cleanup function.
        tools.clear();
        subscriptions.clear();
        metadata = undefined;
        dispose = undefined;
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
      await dispose();
      if (tools.size || subscriptions.size || metadata) throw Error();
      dispose = undefined;
      return 'disposed';
    }
    if (!active || (method !== 'invoke' && method !== 'subscribe'))
      throw Error();
    const input: unknown = JSON.parse(payload);
    if (!isObject(input) || typeof input.name !== 'string') throw Error();
    if (method === 'subscribe') {
      const handler = subscriptions.get(input.name)?.handler;
      if (!handler || !isObject(input.event)) throw Error();
      return JSON.stringify(
        (await handler(Object.freeze(input.event))) ?? null,
      );
    }
    const tool = tools.get(input.name);
    if (!tool || typeof input.args !== 'string') throw Error();
    let available = true;
    const call: ToolCall = Object.freeze({
      invoke(capability: string, args: string) {
        if (
          !active ||
          !available ||
          typeof capability !== 'string' ||
          typeof args !== 'string'
        )
          throw Error();
        const wire = send(
          JSON.stringify({
            protocolVersion: 1,
            requestId,
            method: capability,
            payload: args,
          }),
        );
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
        return reply.data;
      },
    });
    try {
      return await tool.run(
        Object.freeze({ ...input, name: input.name, args: input.args }),
        call,
      );
    } finally {
      available = false;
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
