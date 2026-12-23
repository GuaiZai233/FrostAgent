import {
  utf8Prefix,
  type FrostAgentCore,
  type ToolCall,
  type ToolInput,
} from 'frostagent_core';
import type {
  StickerCall,
  StickerEvent,
  StickerRegistration,
  StickerTool,
} from './types';

function invoke(
  tool: StickerTool,
  input: Readonly<ToolInput>,
  call: Readonly<ToolCall>,
) {
  const { name, args, activity, confirm } = input;
  if (typeof activity !== 'string' || typeof confirm !== 'boolean')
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
    return call.invoke(method, payload);
  }
  const adapted: StickerCall = {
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
    const result = tool.run(
      Object.freeze({ name, args, activity, confirm }),
      Object.freeze(adapted),
    );
    return typeof result === 'string' ? result : 'error:' + result.error;
  } catch (error) {
    if (error === tooLong)
      return 'error:invalid args: sticker reference is too long';
    throw error;
  } finally {
    available = false;
  }
}

/** Keep the sticker Bridge rules local to the sticker example. */
export function register(
  core: Readonly<FrostAgentCore>,
  registration: StickerRegistration,
): () => void {
  const { tools, guidance, resumeSummaries } = registration;
  const disposers = [
    ...tools.map((tool) =>
      core.tool({
        name: tool.name,
        description: tool.description,
        parameters: tool.parameters,
        run: (input, call) => invoke(tool, input, call),
      }),
    ),
    core.subscribe('policy', (event) =>
      registration.policy(event as unknown as Readonly<StickerEvent>),
    ),
    core.subscribe('observe', ({ sample }) => {
      if (typeof sample !== 'number' || sample < 0 || sample >= 1)
        throw Error();
      return registration.observe(sample);
    }),
    core.subscribe('collected', ({ id, message_id, duplicate }) => {
      if (
        typeof id !== 'string' ||
        !id ||
        typeof message_id !== 'string' ||
        !message_id ||
        typeof duplicate !== 'boolean'
      )
        throw Error();
      return registration.collected({ id, message_id, duplicate });
    }),
    core.metadata({ guidance, resumeSummaries }),
  ];
  return () => disposers.forEach((dispose) => dispose());
}
