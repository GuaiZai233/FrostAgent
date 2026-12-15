import { Context, FiberState } from 'cordis';
import { activate } from './example';
import type { FrostAgentCore, Tool } from './frostagent_core';

declare module 'cordis' {
  interface Context {
    frostagent_core: FrostAgentCore;
  }
}

type Request = {
  protocolVersion: 1;
  requestId: string;
  method: 'start' | 'invoke' | 'stop';
  payload: string;
};
type Send = (wire: string) => string;

let tool: Tool | undefined;
let dispose: (() => Promise<void>) | undefined;

async function start() {
  const root = new Context();
  const plugin = root.inject(['frostagent_core'], (ctx) => {
    ctx.effect(() => activate(ctx.frostagent_core));
  });
  if (tool) throw Error(); // inject must wait for the service
  const core: FrostAgentCore = {
    tool(name, run) {
      if (name !== 'echo' || tool) throw Error();
      tool = run;
      return () => {
        tool = undefined;
      };
    },
  };
  const release = root.reflect.provide('frostagent_core', Object.freeze(core));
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

async function run(request: Request, send: Send) {
  const { method, payload, protocolVersion, requestId } = request;
  if (protocolVersion !== 1 || !requestId || typeof payload !== 'string')
    throw Error();
  if (method === 'start' && !dispose) return start();
  if (method === 'stop' && dispose) {
    await dispose();
    dispose = undefined;
    return 'disposed';
  }
  if (method !== 'invoke' || !tool) throw Error();
  return tool(
    Object.freeze({ text: payload }),
    Object.freeze({
      async echo(text: string) {
        const result = JSON.parse(
          send(
            JSON.stringify({
              protocolVersion,
              requestId,
              method: 'demo.echo',
              payload: text,
            }),
          ),
        );
        if (
          result.protocolVersion !== 1 ||
          result.requestId !== requestId ||
          result.ok !== true ||
          typeof result.data !== 'string'
        )
          throw Error();
        return result.data;
      },
    }),
  );
}

export async function dispatch(wire: string, send: Send) {
  const request: Request = JSON.parse(wire);
  const header = { protocolVersion: 1, requestId: request.requestId };
  try {
    return JSON.stringify({
      ...header,
      ok: true,
      data: await run(request, send),
    });
  } catch {
    return JSON.stringify({
      ...header,
      ok: false,
      error: {
        code: 'runtime_failed',
        message: 'Runtime failed',
        retryable: false,
      },
    });
  }
}
