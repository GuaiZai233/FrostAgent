import { Context, FiberState } from 'cordis';
import { utf8Prefix } from './index';
import type {
  Plugin,
  StickerCall,
  StickerCore,
  StickerRegistration,
} from './index';

type Send = (wire: string) => string;

// This Bridge profile is selected by the Host's verified package, never by a
// manifest flag or tool argument. Keep demo packages on their one-call profile.
function invoke(
  registration: StickerRegistration,
  payload: string,
  requestId: string,
  send: Send,
) {
  const input = JSON.parse(payload);
  const tool = registration.tools.find(({ name }) => name === input.name);
  if (
    !tool ||
    typeof input.args !== 'string' ||
    typeof input.activity !== 'string' ||
    typeof input.confirm !== 'boolean'
  )
    throw Error();

  const tooLong = Error();
  let available = true;
  function fitsBridge(payload: string) {
    return utf8Prefix(payload, 4096).end === payload.length;
  }
  function bridge(method: string, value: object) {
    if (!available) throw Error();
    if (method !== 'stickers.read') available = false;
    const payload = JSON.stringify(value);
    // Model-supplied IDs may exceed the native Bridge's 4 KiB limit even
    // when the original tool input fits. Reject before issuing any request.
    if (!fitsBridge(payload)) throw tooLong;
    const reply = JSON.parse(
      send(JSON.stringify({ protocolVersion: 1, requestId, method, payload })),
    );
    if (
      reply.protocolVersion !== 1 ||
      reply.requestId !== requestId ||
      reply.ok !== true ||
      typeof reply.data !== 'string'
    )
      throw Error();
    return reply.data as string;
  }
  const call: StickerCall = {
    read(offset) {
      if (
        tool.name !== 'send_sticker' ||
        !Number.isSafeInteger(offset) ||
        offset < 0
      )
        throw Error();
      const page = JSON.parse(bridge('stickers.read', { offset }));
      if (
        !Array.isArray(page.entries) ||
        typeof page.more !== 'boolean' ||
        (page.large
          ? page.entries.length ||
            (page.large.id !== null && typeof page.large.id !== 'string') ||
            !Number.isSafeInteger(page.large.keywords) ||
            page.large.keywords < 0
          : page.more && !page.entries.length)
      )
        throw Error();
      return page;
    },
    readPart(offset, part) {
      if (
        tool.name !== 'send_sticker' ||
        !Number.isSafeInteger(offset) ||
        offset < 0 ||
        !Number.isSafeInteger(part) ||
        part < 0
      )
        throw Error();
      const chunk = JSON.parse(bridge('stickers.read', { offset, part }));
      if (
        typeof chunk.text !== 'string' ||
        !Array.isArray(chunk.keywords) ||
        typeof chunk.more !== 'boolean' ||
        typeof chunk.continued !== 'boolean' ||
        (chunk.continued && (!chunk.more || !chunk.keywords.length)) ||
        (chunk.more && !chunk.text && !chunk.keywords.length)
      )
        throw Error();
      return chunk;
    },
    send(id, offset) {
      if (tool.name !== 'send_sticker') throw Error();
      if (id && fitsBridge(JSON.stringify({ id })))
        return bridge('messages.send', { id });
      if (offset !== undefined) {
        if (!Number.isSafeInteger(offset) || offset < 0) throw Error();
        return bridge('messages.send', { offset });
      }
      // A previous preview's offset is not valid in this call. Only the
      // exact ID in this invocation may use the Host's argument reference.
      if (!id || JSON.parse(input.args)?.id?.trim() !== id) throw tooLong;
      return bridge('messages.send', { argument: true });
    },
    collect(message_id, sticker_index, { increment, summarize }) {
      if (
        tool.name !== 'steal_sticker' ||
        bridge('stickers.collect', {
          message_id,
          sticker_index,
          increment,
          summarize,
        }) !== ''
      )
        throw Error();
    },
  };
  try {
    const result = tool.run(Object.freeze(input), Object.freeze(call));
    return typeof result === 'string' ? result : 'error:' + result.error;
  } catch (error) {
    if (error === tooLong)
      return 'error:invalid args: sticker reference is too long';
    throw error;
  } finally {
    available = false;
  }
}

export function createDispatch(activate: Plugin<StickerCore>) {
  let registration: StickerRegistration | undefined;
  let dispose: (() => Promise<void>) | undefined;

  async function start() {
    const root = new Context();
    const plugin = root.inject(['frostagent_core'], (ctx) => {
      ctx.effect(() => activate(ctx.frostagent_core as Readonly<StickerCore>));
    });
    const core: StickerCore = {
      register(value) {
        if (
          registration ||
          value.tools.length !== 2 ||
          value.tools[0].name !== 'send_sticker' ||
          value.tools[1].name !== 'steal_sticker'
        )
          throw Error();
        registration = value;
        return () => {
          registration = undefined;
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
        registration ||
        root.reflect.get('frostagent_core')
      )
        throw Error();
    };
    await plugin;
    if (plugin.state !== FiberState.ACTIVE || !registration) throw Error();
    const { tools, guidance, resumeSummaries } = registration;
    return JSON.stringify({
      tools: tools.map(({ name, description, parameters }) => ({
        name,
        description,
        parameters,
      })),
      guidance,
      resumeSummaries,
    });
  }

  async function run(
    method: string,
    payload: string,
    requestId: string,
    send: Send,
  ) {
    if (method === 'start' && !dispose) return start();
    if (method === 'stop' && dispose) {
      await dispose();
      dispose = undefined;
      return 'disposed';
    }
    if (!registration) throw Error();
    if (method === 'invoke')
      return invoke(registration, payload, requestId, send);
    const event = JSON.parse(payload);
    switch (method) {
      case 'policy':
        return JSON.stringify(registration.policy(event));
      case 'observe':
        if (
          typeof event.sample !== 'number' ||
          event.sample < 0 ||
          event.sample >= 1
        )
          throw Error();
        return JSON.stringify(registration.observe(event.sample));
      case 'collected':
        if (
          typeof event.id !== 'string' ||
          !event.id ||
          typeof event.message_id !== 'string' ||
          !event.message_id ||
          typeof event.duplicate !== 'boolean'
        )
          throw Error();
        return registration.collected(event);
      default:
        throw Error();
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
