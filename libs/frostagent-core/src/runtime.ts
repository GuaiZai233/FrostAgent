import { Context, FiberState } from 'cordis';
import type { FrostAgentCore, Plugin, StickerCore, Tool } from './index';

declare module 'cordis' {
  interface Context {
    frostagent_core: Readonly<FrostAgentCore | StickerCore>;
  }
}

type Send = (wire: string) => string;

export function createDispatch(activate: Plugin) {
  let tool: Tool | undefined;
  let dispose: (() => Promise<void>) | undefined;

  async function start() {
    const root = new Context();
    const plugin = root.inject(['frostagent_core'], (ctx) => {
      ctx.effect(() =>
        activate(ctx.frostagent_core as Readonly<FrostAgentCore>),
      );
    });
    const core: FrostAgentCore = {
      tool(name, run) {
        if (name !== 'echo' || tool || typeof run !== 'function') throw Error();
        tool = run;
        return () => {
          tool = undefined;
        };
      },
    };
    const release = root.reflect.provide(
      'frostagent_core',
      Object.freeze(core),
    );
    dispose = async () => {
      try {
        await plugin.dispose();
      } finally {
        await release();
      }
      if (
        plugin.state !== FiberState.DISPOSED ||
        tool ||
        root.reflect.get('frostagent_core')
      )
        throw Error();
    };
    await plugin;
    if (plugin.state !== FiberState.ACTIVE || !tool) throw Error();
    return 'echo';
  }

  async function run(
    method: string,
    text: string,
    requestId: string,
    send: Send,
  ) {
    if (method === 'start' && !dispose) return start();
    if (method === 'stop' && dispose) {
      await dispose();
      dispose = undefined;
      return 'disposed';
    }
    if (method !== 'invoke' || !tool) throw Error();

    let available = true;
    async function call(method: 'demo.echo' | 'demo.count', payload: string) {
      if (!available || typeof payload !== 'string') throw Error();
      available = false;
      const reply = JSON.parse(
        send(
          JSON.stringify({ protocolVersion: 1, requestId, method, payload }),
        ),
      );
      if (
        reply.protocolVersion !== 1 ||
        reply.requestId !== requestId ||
        reply.ok !== true ||
        typeof reply.data !== 'string' ||
        (method === 'demo.count' && !/^[1-9][0-9]*$/.test(reply.data))
      )
        throw Error();
      return reply.data as string;
    }
    try {
      return await tool(
        Object.freeze({ text }),
        Object.freeze({
          echo: (value: string) => call('demo.echo', value),
          count: () => call('demo.count', ''),
        }),
      );
    } finally {
      available = false;
    }
  }

  return async function dispatch(wire: string, send: Send) {
    let requestId = '';
    try {
      const request = JSON.parse(wire);
      if (typeof request.requestId !== 'string' || !request.requestId)
        throw Error();
      requestId = request.requestId;
      if (request.protocolVersion !== 1 || typeof request.payload !== 'string')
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
