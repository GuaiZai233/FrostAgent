import { definePlugin } from 'frostagent_core';
import { register as registerSticker } from './adapter';
import { activityPolicy, level } from './activity';
import { search, type Strategy } from './selection';
import type { StickerTool } from './types';

const guidance =
  'When sticker confirmation is enabled, first call send_sticker(query) alone in its own tool-call batch; this only retrieves candidates and sends nothing. After reviewing the candidates, if text should accompany the sticker, use a later tool-call batch with send_message (plain) immediately followed by send_sticker(id). Never pair send_message with the query-only call. If no text is needed, call send_sticker(id) alone. When confirmation is disabled, send_sticker(query) sends immediately, so text and sticker should use send_message (plain) immediately followed by send_sticker in the same batch. After successful delivery, do not repeat the sent text in the final response.';
const collection = { increment: true, summarize: true };

function parse(args: string): Record<string, unknown> | undefined {
  try {
    const value = JSON.parse(args);
    if (value === null) return {};
    if (typeof value === 'object' && !Array.isArray(value)) return value;
  } catch {
    // Do not echo raw model arguments or a parser exception.
  }
}

function sendSticker(strategy: Strategy): StickerTool {
  return {
    name: 'send_sticker',
    description:
      'Search and send a sticker/meme image from the collected sticker library. Searches by emotion/context keywords (e.g. 开心, 生气, 无语, 嘲讽). Returns the selected sticker as an image message. 你被鼓励在合适的日常对话中使用贴纸增强情感表达。 ' +
      guidance,
    parameters: {
      type: 'object',
      properties: {
        query: {
          type: 'string',
          description:
            "Emotion or context keyword to search for (e.g. '开心', '生气', '无语', '嘲讽'). Supports fuzzy matching. In confirmation mode, call this alone in its own batch to retrieve candidates without sending; send any accompanying text only in the later ID-confirmation batch.",
        },
        id: {
          type: 'string',
          description:
            'Specific sticker ID to select and send. Required in confirmation mode after reviewing candidate stickers.',
        },
      },
    },
    run({ args, activity, confirm }, call) {
      if (!level(activity))
        return '{"error":"表情包发送功能已被禁用，请管理员在 FrostAgent 后端启用此功能。"}';
      const input = parse(args);
      const query = input?.query ?? '';
      const id = input?.id ?? '';
      if (!input || typeof query !== 'string' || typeof id !== 'string')
        return {
          error: 'invalid args: expected a JSON object with string query or id',
        };
      if (id.trim()) return call.send(id.trim());
      if (!query.trim()) return { error: 'query cannot be empty' };
      return search(call, query.trim(), confirm, strategy);
    },
  };
}

const stealSticker: StickerTool = {
  name: 'steal_sticker',
  description:
    'Explicitly collect a QQ sticker from the trusted current-session message context. Only use this when the current user explicitly asks to collect/steal the sticker and is a configured administrator. Use message_id to select a current, replied-to, or recent message shown in trusted context. If message_id is omitted, the latest sticker-bearing message is selected. sticker_index is zero-based within that message.',
  parameters: {
    type: 'object',
    properties: {
      message_id: {
        type: 'string',
        description:
          'Message ID from system_context, reply_context, or recent_group_messages. Omit to use the latest sticker-bearing message.',
      },
      sticker_index: {
        type: 'integer',
        minimum: 0,
        description:
          'Zero-based index of the sticker attachment within the selected message. Defaults to 0.',
      },
    },
    additionalProperties: false,
  },
  run({ args }, call) {
    const input = parse(args.trim() || '{}');
    const message = input?.message_id ?? '';
    const index = input?.sticker_index ?? 0;
    if (
      !input ||
      typeof message !== 'string' ||
      typeof index !== 'number' ||
      !Number.isSafeInteger(index)
    )
      return { error: 'steal_sticker 参数不是合法 JSON' };
    if (
      Object.keys(input).some(
        (key) => key !== 'message_id' && key !== 'sticker_index',
      )
    )
      return { error: 'steal_sticker 参数不是合法 JSON: unknown field' };
    if (index < 0) return { error: 'sticker_index 不能小于 0' };
    call.collect(message.trim(), index, collection);
    return '';
  },
};

export function stickerPlugin(strategy: Strategy) {
  return definePlugin((core) =>
    registerSticker(core, {
      tools: [sendSticker(strategy), stealSticker],
      guidance,
      resumeSummaries: true,
      policy: activityPolicy(),
      observe(sample) {
        return { collect: sample <= 0.25, ...collection };
      },
      collected({ id, message_id, duplicate }) {
        return {
          success: true,
          sticker_id: id,
          message_id,
          duplicate,
          message: duplicate
            ? 'sticker already existed; weight incremented'
            : 'sticker collected and queued for summary',
        };
      },
    }),
  );
}
