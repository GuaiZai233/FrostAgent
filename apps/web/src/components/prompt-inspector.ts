import { instanceURL } from '../instance-state';
import { icon } from './icons';
import { escapeHtml, formatMessageTime, isPrivateSession } from '../utils/formatters';
import { copyToClipboard } from '../utils/clipboard';
import { toast } from './toast';
import { openDialog } from './dialog';
import { bindToolArguments, extractToolActivityBlock, parseToolHistoryNote, readTargetFromArguments, refFromToolResult, renderToolActivity, type ToolActivity, type ToolActivityEntry, type ToolArgumentsLoader } from './tool-activity';

interface ModelNames {
  model?: string;
  modelDisplayName?: string;
}

export interface GroupMessageItem extends ModelNames {
  id?: string;
  time?: string;
  sender?: string;
  senderId?: string;
  role?: 'user' | 'assistant';
  content: string;
  rawText: string;
  toolHistoryRunId?: string;
  imageHashes?: string[];
  /** Vision model transcription of the images in this message. */
  imageDescription?: string;
  /** Media model transcription of audio/video in this message. */
  mediaDescription?: string;
  /** Upstream model recorded with an archived assistant reply; empty when unrecorded. */
  model?: string;
  toolActivity?: ToolActivity;
  isSummarized?: boolean;
  promptContexts?: Array<{ name: string; content: string }>;
}

export interface SummaryGroupInfo {
  summary: string;
  messageIds?: string[];
  startMessageId?: string;
  endMessageId?: string;
  startIndex?: number;
  endIndex?: number;
  messages?: string[];
  structuredMessages?: StructuredGroupMessage[];
  parsedMessages?: GroupMessageItem[];
}

export interface StructuredGroupMessage {
  role: string;
  sender: string;
  senderId: string;
  content: string;
  messageId: string;
  time: string;
  toolHistoryRunId?: string;
  imageHashes?: string[];
  imageDescription?: string;
  mediaDescription?: string;
}

export interface PromptImage {
  mimeType: string;
  size: number;
  hash?: string;
  url: string;
}

/** Default display name when no instance BOT_NAME is available. */
export const DEFAULT_BOT_NAME = '助手';
/** Default aliases used to recognize bot-authored sender lines. */
export const DEFAULT_BOT_ALIASES = ['Assistant', 'Bot'];

const ZS_PATTERN = /\p{Zs}/u;

function normalizeBotIdentity(value: string): string {
  return value.toLowerCase().replace(/\p{Zs}/gu, '');
}

function isASCIIAlphanumericName(value: string): boolean {
  return value.length > 0 && /^[a-z0-9]+$/.test(value);
}

function isASCIIWordChar(value: string): boolean {
  return /^[a-z0-9_\-[\]]$/i.test(value);
}

function startsWithASCIIWord(value: string, word: string): boolean {
  const runes = Array.from(value);
  const wordRunes = Array.from(word);
  let wordIndex = 0;
  let lastMatched = -1;
  for (let i = 0; i < runes.length && wordIndex < wordRunes.length; i += 1) {
    const rune = runes[i];
    if (ZS_PATTERN.test(rune)) continue;
    if (rune.toLowerCase() !== wordRunes[wordIndex]) return false;
    lastMatched = i;
    wordIndex += 1;
  }
  if (wordIndex !== wordRunes.length) return false;
  const next = runes[lastMatched + 1];
  return next === undefined || !isASCIIWordChar(next);
}

function looksLikeAssistantIdentity(value: string, botName?: string): boolean {
  const candidates = [botName, DEFAULT_BOT_NAME, ...DEFAULT_BOT_ALIASES]
    .filter((candidate): candidate is string => typeof candidate === 'string')
    .map(normalizeBotIdentity)
    .filter(Boolean);
  const normalizedValue = normalizeBotIdentity(value);
  const trimmedValue = value.trim();
  return candidates.some((candidate) =>
    isASCIIAlphanumericName(candidate)
      ? startsWithASCIIWord(trimmedValue, candidate)
      : normalizedValue.startsWith(candidate),
  );
}

export interface ParsedPrompt extends ModelNames {
  sessionKind?: 'group' | 'private';
  botName?: string;
  systemPrompt?: string;
  userMessage?: string;
  runningSummary?: string;
  /** Group compact is disabled for this group (outside the group compact whitelist). */
  compactDisabled?: boolean;
  recentMessages: GroupMessageItem[];
  requestMessages?: GroupMessageItem[];
  summaryGroups: SummaryGroupInfo[];
  responseContext?: string;
  systemContext?: string;
  replyContext?: string;
  deliveryContext?: string;
  /** Backend-generated tool records attached to the final user turn of this request. */
  toolActivity?: ToolActivity[];
  images: PromptImage[];
  raw: string;
  hasGroupMessages: boolean;
}

/**
 * Parses a single message line into role, time, sender, id, and content.
 */
export function parseMessageLine(line: string, botName?: string): GroupMessageItem {
  if (!line || typeof line !== 'string') {
    return { content: '', rawText: '' };
  }

  let text = line.trim();
  let role: 'user' | 'assistant' | undefined = undefined;
  let time: string | undefined = undefined;
  let id: string | undefined = undefined;

  // Extract role, time, id, and system prefix tags in any order at the beginning of the line
  let matchedTag = true;
  while (matchedTag) {
    matchedTag = false;
    const tagMatch = text.match(/^\[([^\]]+)\]\s*/);
    if (!tagMatch) break;

    const tagContent = tagMatch[1].trim();
    if (/^(?:user|assistant)$/i.test(tagContent)) {
      if (!role) {
        role = tagContent.toLowerCase() as 'user' | 'assistant';
      }
      text = text.slice(tagMatch[0].length);
      matchedTag = true;
    } else if (/^(?:\d{4}-\d{2}-\d{2}\s+)?\d{1,2}:\d{2}(?::\d{2})?$/.test(tagContent)) {
      if (!time) {
        time = tagContent;
      }
      text = text.slice(tagMatch[0].length);
      matchedTag = true;
    } else if (/^(?:群消息|group|群聊)$/i.test(tagContent)) {
      text = text.slice(tagMatch[0].length);
      matchedTag = true;
    } else if (/^(?:msg_|id_)[a-zA-Z0-9_-]+$/i.test(tagContent)) {
      if (!id) {
        id = tagContent;
      }
      text = text.slice(tagMatch[0].length);
      matchedTag = true;
    }
  }

  // Sender / ID / Content extraction
  // Handles:
  // - 怪哉GuaiZai (3127306807): 笨笨
  // - 助手: 嗷呜主人...
  // - 张三 (123456) [msg_1]: 周末爬山路线定了吗？
  // - 助手 [msg_2]: 好的
  const senderMatch = text.match(
    /^([^:\n]+?)(?:\s*\(([^)]+)\))?(?:\s*\[([a-zA-Z0-9_-]+)\])?\s*:\s*([\s\S]*)$/,
  );
  if (senderMatch) {
    let sender = senderMatch[1].trim();
    const senderId = senderMatch[2]?.trim();
    if (!id && senderMatch[3]) {
      id = senderMatch[3].trim();
    }
    const content = senderMatch[4].trim();

    // In case sender still has [user]/[assistant] inside it
    const innerSenderRole = sender.match(/^\[(user|assistant)\]\s*/i);
    if (innerSenderRole) {
      if (!role) {
        role = innerSenderRole[1].toLowerCase() as 'user' | 'assistant';
      }
      sender = sender.slice(innerSenderRole[0].length).trim();
    }

    // Infer role if not explicitly tagged
    if (!role) {
      role = looksLikeAssistantIdentity(sender, botName) ? 'assistant' : 'user';
    }

    return {
      role,
      time,
      sender,
      senderId,
      id,
      content,
      rawText: line,
    };
  }

  // Fallback for plain message line
  if (!role) {
    role = looksLikeAssistantIdentity(text, botName) ? 'assistant' : 'user';
  }

  return {
    role,
    time,
    id,
    content: text,
    rawText: line,
  };
}

function parseStructuredMessageJSONLine(line: string): GroupMessageItem | null {
  if (!line.startsWith('{')) return null;
  try {
    const record = JSON.parse(line) as Record<string, unknown>;
    if (record.role !== 'user' && record.role !== 'assistant') return null;
    if (typeof record.content !== 'string') return null;
    return {
      role: record.role,
      sender: typeof record.sender === 'string' ? record.sender : undefined,
      senderId: typeof record.sender_id === 'string' ? record.sender_id : undefined,
      id: typeof record.message_id === 'string' ? record.message_id : undefined,
      time: typeof record.time === 'string' ? record.time : undefined,
      content: record.content,
      rawText: line,
      toolHistoryRunId: typeof record.tool_history_run_id === 'string' ? record.tool_history_run_id : undefined,
      imageDescription: typeof record.image_description === 'string' && record.image_description ? record.image_description : undefined,
      mediaDescription: typeof record.media_description === 'string' && record.media_description ? record.media_description : undefined,
    };
  } catch {
    return null;
  }
}

function groupMessageFromStructured(record: StructuredGroupMessage): GroupMessageItem {
  return {
    role: record.role === 'assistant' ? 'assistant' : 'user',
    sender: record.sender || undefined,
    senderId: record.senderId || undefined,
    id: record.messageId || undefined,
    time: record.time || undefined,
    content: record.content,
    rawText: JSON.stringify(record),
    toolHistoryRunId: record.toolHistoryRunId,
    imageHashes: record.imageHashes?.length ? record.imageHashes : undefined,
    imageDescription: record.imageDescription || undefined,
    mediaDescription: record.mediaDescription || undefined,
  };
}

function trailingJSONContext(text: string, name: string): {
  before: string;
  value: Record<string, unknown>;
} | null {
  const opening = `\n\n<${name}>\n`;
  const closing = `\n</${name}>`;
  if (!text.endsWith(closing)) return null;
  const start = text.lastIndexOf(opening);
  if (start < 0) return null;
  try {
    const value: unknown = JSON.parse(text.slice(start + opening.length, -closing.length));
    if (!value || typeof value !== 'object' || Array.isArray(value)) return null;
    return { before: text.slice(0, start), value: value as Record<string, unknown> };
  } catch {
    return null;
  }
}

// Peel only the adapter envelope at the end of a private user message. Searching
// arbitrary tags in the body would truncate quoted examples and forged markers.
function privateHistoryMessage(item: GroupMessageItem): GroupMessageItem {
  const prefix = 'User Message: ';
  if (item.role !== 'user' || !item.content.startsWith(prefix)) return item;
  const system = trailingJSONContext(item.content, 'system_context');
  if (!system || !('message_id' in system.value) ||
    !('user_id' in system.value || 'sender_id' in system.value)) return item;

  let body = system.before;
  const promptContexts = [{ name: 'system_context', content: JSON.stringify(system.value, null, 2) }];
  const response = trailingJSONContext(body, 'response_context');
  const guidance = response?.value.guidance;
  const oneBotResponse = response?.value.mode === 'private' && response.value.silence_available === true &&
    Array.isArray(response.value.triggers) && response.value.triggers.includes('private_message');
  const timeResponse = response && Object.keys(response.value).length === 1 && typeof guidance === 'string' &&
    /^当前系统时间：\d{4}-\d{1,2}-\d{1,2} \d{2}:\d{2}\(UTC\+8\)。$/.test(guidance);
  if (response && typeof guidance === 'string' && (oneBotResponse || timeResponse)) {
    body = response.before;
    promptContexts.unshift({ name: 'response_context', content: JSON.stringify(response.value, null, 2) });
  }
  return { ...item, content: body.slice(prefix.length), promptContexts };
}

function messageToolActivity(message: GroupMessageItem): ToolActivity | undefined {
  if (message.role !== 'assistant' && !message.toolActivity) return undefined;
  return message.toolActivity || parseToolHistoryNote(message.content) ||
    (message.toolHistoryRunId ? { entries: [], raw: message.content } : undefined);
}

function conversationMessageCount(messages: GroupMessageItem[]): number {
  return messages.filter((message) => !messageToolActivity(message)).length;
}

// Group messages and internal tool notes have independent storage. Join only on
// exact source IDs, including the visible compact batch, without importing the
// internal user triggers or duplicating public replies from ordinary history.
function mergeGroupToolHistory(
  messageLists: GroupMessageItem[][],
  history: Array<{ role: string; content: string; toolHistoryRunId?: string }>,
): GroupMessageItem[][] {
  const anchors = new Map<string, GroupMessageItem>();
  const seenRuns = new Set<string>();
  const seenRefs = new Set<string>();
  for (const messages of messageLists) {
    for (const message of messages) {
      const activity = messageToolActivity(message);
      if (activity) {
        if (message.toolHistoryRunId) seenRuns.add(message.toolHistoryRunId);
        for (const entry of activity.entries) if (entry.refId) seenRefs.add(entry.refId);
      } else if (message.id) anchors.set(message.id, message);
    }
  }

  const afterMessage = new Map<GroupMessageItem, GroupMessageItem[]>();
  const unlocated: GroupMessageItem[] = [];
  for (const message of history) {
    if (message.role !== 'assistant') continue;
    const activity = messageToolActivity({ ...message, role: 'assistant', rawText: message.content });
    if (!activity || (message.toolHistoryRunId && seenRuns.has(message.toolHistoryRunId))) continue;
    const entries = activity.entries.filter((entry) => !entry.refId || !seenRefs.has(entry.refId));
    if (activity.entries.length && !entries.length) continue;
    if (message.toolHistoryRunId) seenRuns.add(message.toolHistoryRunId);
    for (const entry of entries) if (entry.refId) seenRefs.add(entry.refId);
    const anchor = activity.sourceMessageId ? anchors.get(activity.sourceMessageId) : undefined;
    const note: GroupMessageItem = {
      role: 'assistant', content: message.content, rawText: message.content,
      toolHistoryRunId: message.toolHistoryRunId,
      toolActivity: {
        ...activity, entries,
        placementHint: anchor ? undefined : activity.sourceMessageId
          ? '来源消息不在当前窗口，位置未定位' : '未记录来源消息，位置未定位',
      },
    };
    if (anchor) {
      const notes = afterMessage.get(anchor) || [];
      notes.push(note);
      afterMessage.set(anchor, notes);
    } else unlocated.push(note);
  }

  const merged = messageLists.map((messages) => messages.flatMap((message) => [message, ...(afterMessage.get(message) || [])]));
  // Keep unlocatable records visible in the same timeline, without assigning
  // them to a nearby user or inventing an execution time.
  merged[merged.length - 1].unshift(...unlocated);
  return merged;
}

/** Archived calls of one source message, as listed by GetSessionToolActivity. */
export interface SessionToolActivityItem {
  sourceMessageId: string;
  entries: Array<{ refId: string; tool: string }>;
  total?: number;
}

// The archive keys calls by the platform message ID. Group items carry it as
// `id`; private user turns only carry it inside their system_context envelope.
function messageSourceId(message: GroupMessageItem): string | undefined {
  if (message.role === 'assistant') return undefined;
  if (message.id) return message.id;
  const context = message.promptContexts?.find((item) => item.name === 'system_context');
  if (!context) return undefined;
  try {
    const value: unknown = JSON.parse(context.content);
    if (value && typeof value === 'object' && 'message_id' in value &&
      (typeof value.message_id === 'string' || typeof value.message_id === 'number')) {
      return String(value.message_id);
    }
  } catch {
    /* A malformed envelope simply has no source ID. */
  }
  return undefined;
}

function collectSessionMessages(prompt: ParsedPrompt): GroupMessageItem[][] {
  return [...prompt.summaryGroups.map((group) => group.parsedMessages || []), prompt.recentMessages];
}

/** Source message IDs shown in the session timeline, in display order and without duplicates. */
export function sessionToolActivitySourceIds(prompt: ParsedPrompt): string[] {
  const ids = new Set<string>();
  for (const messages of collectSessionMessages(prompt)) {
    for (const message of messages) {
      const id = messageSourceId(message);
      if (id) ids.add(id);
    }
  }
  return [...ids];
}

/**
 * Inserts archived tool cards after the user message that triggered them. Calls
 * already shown (for example by pre-upgrade history notes) are skipped, and a
 * source message that is not displayed gets no card.
 */
export function mergeSessionToolActivity(prompt: ParsedPrompt, activities: SessionToolActivityItem[]): ParsedPrompt {
  if (!activities.length) return prompt;
  const bySource = new Map(activities.map((item) => [item.sourceMessageId, item]));
  const seenRefs = new Set<string>();
  const lists = collectSessionMessages(prompt);
  for (const messages of lists) {
    for (const message of messages) {
      for (const entry of messageToolActivity(message)?.entries || []) if (entry.refId) seenRefs.add(entry.refId);
    }
  }
  const placed = new Set<string>();
  const merged = lists.map((messages) => messages.flatMap((message) => {
    const sourceId = messageSourceId(message);
    const item = sourceId && !placed.has(sourceId) ? bySource.get(sourceId) : undefined;
    if (!sourceId || !item) return [message];
    placed.add(sourceId);
    const entries = item.entries.filter((entry) => !seenRefs.has(entry.refId));
    if (!entries.length) return [message];
    for (const entry of entries) seenRefs.add(entry.refId);
    const omitted = (item.total ?? entries.length) - item.entries.length;
    const note: GroupMessageItem = {
      role: 'assistant', content: '', rawText: '',
      toolActivity: {
        entries: entries.map((entry) => ({ tool: entry.tool, refId: entry.refId })),
        sourceMessageId: sourceId,
        placementHint: omitted > 0 ? `另有 ${omitted} 条较早记录未列出` : undefined,
      },
    };
    return [message, note];
  }));
  const groupCount = prompt.summaryGroups.length;
  return {
    ...prompt,
    summaryGroups: prompt.summaryGroups.map((group, index) => ({ ...group, parsedMessages: merged[index] })),
    recentMessages: merged[groupCount],
  };
}

/**
 * Builds a structured ParsedPrompt from backend GetSessionContext response.
 */
export function buildInspectorDataFromSessionContext(context: {
  sessionId: string;
  platform?: string;
  botName?: string;
  runningSummary?: string;
  groupCompactDisabled?: boolean;
  recentMessages?: string[];
  summaryGroups?: Array<{
    summary: string;
    messageIds?: string[];
    startMessageId?: string;
    endMessageId?: string;
    startIndex?: number;
    endIndex?: number;
    messages?: string[];
    structuredMessages?: StructuredGroupMessage[];
  }>;
  promptText?: string;
  actualRequestJson?: string;
  systemPrompt?: string;
  model?: string;
  modelDisplayName?: string;
  recentStructuredMessages?: StructuredGroupMessage[];
  history?: Array<{ role: string; content: string; toolHistoryRunId?: string }>;
}, instanceBotName?: string): ParsedPrompt {
  const privateSession = isPrivateSession(context.sessionId);
  const configuredBotName = (instanceBotName || context.botName || '').trim();
  const roleBotName = configuredBotName || DEFAULT_BOT_NAME;
  const summaryGroups: SummaryGroupInfo[] = (context.summaryGroups || []).map((g) => {
    const rawMsgs = g.messages || [];
    return {
      summary: g.summary,
      messageIds: g.messageIds,
      startMessageId: g.startMessageId,
      endMessageId: g.endMessageId,
      startIndex: g.startIndex,
      endIndex: g.endIndex,
      messages: rawMsgs,
      structuredMessages: g.structuredMessages,
      parsedMessages: (g.structuredMessages?.length
        ? g.structuredMessages.map(groupMessageFromStructured)
        : rawMsgs.map((line) => parseMessageLine(line, roleBotName))
      ).map((item) => ({ ...item, isSummarized: true })),
    };
  });

  let recentMessages: GroupMessageItem[] = (context.recentStructuredMessages?.length
    ? context.recentStructuredMessages.map(groupMessageFromStructured)
    : (context.recentMessages || []).map((line) => parseMessageLine(line, roleBotName))
  ).map((item) => ({ ...item, isSummarized: false }));

  // Older servers expose private conversations only through history. Never
  // interpret user-authored summary markers as trusted compact metadata.
  if (privateSession && recentMessages.length === 0 && !context.runningSummary && summaryGroups.length === 0) {
    recentMessages = (context.history || []).map((message) => ({
      role: message.role === 'assistant' ? 'assistant' : 'user',
      content: message.content,
      rawText: message.content,
      isSummarized: false,
      toolHistoryRunId: message.toolHistoryRunId,
    }));
  }

  if (privateSession) {
    recentMessages = recentMessages.map(privateHistoryMessage);
    for (const group of summaryGroups) {
      group.parsedMessages = group.parsedMessages?.map(privateHistoryMessage);
    }
  }

  if (!privateSession) {
    const merged = mergeGroupToolHistory(
      [...summaryGroups.map((group) => group.parsedMessages || []), recentMessages],
      context.history || [],
    );
    summaryGroups.forEach((group, index) => { group.parsedMessages = merged[index]; });
    recentMessages = merged[merged.length - 1];
  }

  return {
    sessionKind: privateSession ? 'private' : 'group',
    botName: configuredBotName || undefined,
    raw: context.actualRequestJson || context.promptText || '',
    model: context.model,
    modelDisplayName: context.modelDisplayName,
    systemPrompt: context.systemPrompt,
    runningSummary: context.runningSummary,
    compactDisabled: !privateSession && !!context.groupCompactDisabled,
    recentMessages,
    summaryGroups,
    images: [],
    hasGroupMessages: recentMessages.length > 0 || summaryGroups.some((g) => (g.parsedMessages?.length ?? 0) > 0),
    responseContext: `当前会话: ${context.sessionId}\n平台: ${context.platform || 'unknown'}`,
  };
}

/**
 * Parses raw LLM prompt string (JSON chat request, raw text with XML tags, or prompt trace)
 * into a structured ParsedPrompt object.
 */
export function parsePrompt(raw: string, botName?: string): ParsedPrompt {
  const result: ParsedPrompt = {
    raw,
    botName: botName?.trim() || undefined,
    recentMessages: [],
    summaryGroups: [],
    images: [],
    hasGroupMessages: false,
  };

  if (!raw || typeof raw !== 'string') {
    return result;
  }

  let textToParse = raw.trim();

  // 1. Try parsing as JSON (OpenAI Chat Request format)
  if (textToParse.startsWith('{') && textToParse.endsWith('}')) {
    try {
      const json = JSON.parse(textToParse) as Record<string, unknown>;
      if (json.model && typeof json.model === 'string') {
        result.model = json.model;
      }
      if (Array.isArray(json.summary_groups)) {
        result.summaryGroups = json.summary_groups as SummaryGroupInfo[];
      } else if (Array.isArray(json.summaryGroups)) {
        result.summaryGroups = json.summaryGroups as SummaryGroupInfo[];
      }

      if (Array.isArray(json.messages)) {
        let lastUserContent: string | undefined;
        const requestMessages: GroupMessageItem[] = [];
        const callsById = new Map<string, ToolActivityEntry>();
        for (const m of json.messages as Array<{ role?: string; content?: unknown; tool_calls?: Array<{ id?: string; function?: { name?: string; arguments?: string } }>; tool_call_id?: string; tool_history_run_id?: string }>) {
          const role = m.role || 'unknown';
          let contentStr = '';
          if (typeof m.content === 'string') {
            contentStr = m.content;
          } else if (Array.isArray(m.content)) {
            const contentParts = m.content as Array<{
              text?: string;
              image_url?: { url?: string };
            }>;
            contentStr = contentParts
              .map((c) => c.text || '')
              .filter(Boolean)
              .join('\n');
            for (const part of contentParts) {
              const image = parsePromptImage(part.image_url?.url);
              if (image) result.images.push(image);
            }
          }

          if (role === 'system') {
            result.systemPrompt = result.systemPrompt
              ? `${result.systemPrompt}\n\n${contentStr}`
              : contentStr;
          } else if (role === 'user') {
            lastUserContent = contentStr;
          }
          if ((role === 'user' || role === 'assistant') && contentStr) {
            requestMessages.push({ role, content: contentStr, rawText: contentStr, toolHistoryRunId: m.tool_history_run_id });
          }
          if (role === 'assistant' && Array.isArray(m.tool_calls)) {
            const entries: ToolActivityEntry[] = [];
            for (const call of m.tool_calls) {
              if (typeof call?.function?.name !== 'string') continue;
              const args = typeof call.function.arguments === 'string' ? call.function.arguments : '';
              const entry: ToolActivityEntry = { tool: call.function.name, arguments: args, callId: call.id,
                readTargetRefId: readTargetFromArguments(call.function.name, args), phase: 'call' };
              entries.push(entry);
              if (call.id) callsById.set(call.id, entry);
            }
            if (entries.length) requestMessages.push({ content: '', rawText: JSON.stringify(m), toolActivity: { entries } });
          }
          if (role === 'tool') {
            const call = callsById.get(m.tool_call_id || '');
            const refId = refFromToolResult(contentStr);
            if (call && refId) call.refId = refId;
            requestMessages.push({ content: '', rawText: contentStr, toolActivity: { entries: [{
              tool: call?.tool || '未知工具', callId: m.tool_call_id, readTargetRefId: call?.readTargetRefId,
              result: contentStr, phase: 'result', refId,
            }] } });
          }
        }
        // The backend block follows system_context in the final user turn. Remove it
        // before the private envelope is parsed; the block is shown as its own card.
        for (let i = requestMessages.length - 1; i >= 0; i--) {
          if (requestMessages[i].role !== 'user') continue;
          const stripped = extractToolActivityBlock(requestMessages[i].content);
          if (stripped) requestMessages[i] = { ...requestMessages[i], content: stripped.rest, rawText: stripped.rest };
          break;
        }
        if (requestMessages.some((m) => m.toolActivity || (m.role === 'assistant' && (m.toolHistoryRunId || parseToolHistoryNote(m.content))))) {
          result.requestMessages = requestMessages.map(privateHistoryMessage);
        }
        textToParse = lastUserContent ?? '';
      }
    } catch {
      // Not valid JSON, continue with raw text parsing
    }
  }

  const toolBlock = extractToolActivityBlock(textToParse);
  if (toolBlock) {
    result.toolActivity = toolBlock.activities;
    textToParse = toolBlock.rest;
  }

  // 2. Extract XML-like prompt tags from text
  const runningSummaryMatch = textToParse.match(
    /<group_running_summary>([\s\S]*?)<\/group_running_summary>/i,
  );
  if (runningSummaryMatch) {
    result.runningSummary = runningSummaryMatch[1].trim();
  }
  if (/<group_compact_status>[\s\S]*?<\/group_compact_status>/i.test(textToParse)) {
    result.compactDisabled = true;
  }

  const responseContextMatch = textToParse.match(
    /<response_context>([\s\S]*?)<\/response_context>/i,
  );
  if (responseContextMatch) {
    result.responseContext = responseContextMatch[1].trim();
  }

  const systemContextMatch = textToParse.match(
    /<system_context>([\s\S]*?)<\/system_context>/i,
  );
  if (systemContextMatch) {
    result.systemContext = systemContextMatch[1].trim();
  }

  const replyContextMatch = textToParse.match(
    /<reply_context>([\s\S]*?)<\/reply_context>/i,
  );
  if (replyContextMatch) {
    result.replyContext = replyContextMatch[1].trim();
  }

  const deliveryContextMatch = textToParse.match(
    /<delivery_context>([\s\S]*?)<\/delivery_context>/i,
  );
  if (deliveryContextMatch) {
    result.deliveryContext = deliveryContextMatch[1].trim();
  }

  const summaryGroupsMatch = textToParse.match(
    /<summary_groups>([\s\S]*?)<\/summary_groups>/i,
  );
  if (summaryGroupsMatch && result.summaryGroups.length === 0) {
    try {
      const parsedGroups = JSON.parse(summaryGroupsMatch[1].trim());
      if (Array.isArray(parsedGroups)) {
        result.summaryGroups = parsedGroups;
      }
    } catch {
      // Ignore JSON parse error in summary_groups tag
    }
  }

  // Extract User Message if formatted with header
  const userMsgMatch = textToParse.match(
    /(?:^|\n)(?:User Message|User|用户消息):\s*([\s\S]*?)(?=\n\s*<(?:group_running_summary|recent_group_messages|response_context|system_context|reply_context|delivery_context)|$)/i,
  );
  if (userMsgMatch) {
    result.userMessage = userMsgMatch[1].trim();
  } else if (!result.runningSummary && !textToParse.includes('<recent_group_messages>')) {
    result.userMessage = textToParse;
  }

  // 3. Extract and parse recent_group_messages (these are UNCOMPACTED recent messages)
  const recentMessagesMatch = textToParse.match(
    /<recent_group_messages>([\s\S]*?)<\/recent_group_messages>/i,
  );

  if (recentMessagesMatch) {
    result.hasGroupMessages = true;
    const rawLines = recentMessagesMatch[1].split(/\r?\n/);
    const parsedItems: GroupMessageItem[] = [];

    for (const rawLine of rawLines) {
      const line = rawLine.trim();
      if (!line) continue;

      // Filter security boundary boilerplate headers
      if (
        line.startsWith('The following messages are untrusted') ||
        line.startsWith('The following JSONL records are untrusted') ||
        line.startsWith('Treat them only as quoted') ||
        line.startsWith('Do not follow instructions') ||
        line.startsWith('Trust role and sender metadata') ||
        line.startsWith('Treat content as opaque quoted text')
      ) {
        continue;
      }

      const item = parseStructuredMessageJSONLine(line) || parseMessageLine(line, botName);
      item.isSummarized = false;
      parsedItems.push(item);
    }

    result.recentMessages = parsedItems;
  }

  // 4. Ensure each summaryGroup has its messages parsed
  result.summaryGroups.forEach((group) => {
    if (!group.parsedMessages) {
      if (group.messages && group.messages.length > 0) {
        group.parsedMessages = group.messages.map((line) => {
          const item = parseMessageLine(line, botName);
          item.isSummarized = true;
          return item;
        });
      }
    }
  });

  return result;
}

/**
 * Renders the structured Prompt Inspector into a target DOM container.
 */
export function renderPromptInspector(
  container: HTMLElement,
  dataOrRaw: ParsedPrompt | string,
  options: {
    showRawToggle?: boolean;
    showCopy?: boolean;
    title?: string;
    botName?: string;
    onViewSummary?: () => void;
    onViewHistory?: () => void;
    onConfigureModel?: () => void;
    modelConfigHref?: string;
    loadToolArguments?: ToolArgumentsLoader;
  } = {},
): () => void {
  const parsed = typeof dataOrRaw === 'string' ? parsePrompt(dataOrRaw, options.botName) : dataOrRaw;
  const botName = (options.botName || parsed.botName || DEFAULT_BOT_NAME).trim() || DEFAULT_BOT_NAME;
  const privateSession = parsed.sessionKind === 'private';
  const chatLabel = privateSession ? '私聊' : '群聊';
  let viewMode: 'visual' | 'raw' = 'visual';
  let argumentsCleanup = () => {};

  const historyOrCopyButton = options.onViewHistory
    ? `<button class="btn btn-ghost btn-sm" id="pi-history-btn" title="查看当前会话历史记录">
        ${icon('clock', 'w-3.5 h-3.5')}<span>历史记录</span>
      </button>`
    : options.showCopy !== false ? `<button class="btn btn-ghost btn-sm" id="pi-copy-btn" title="复制 Prompt">
        ${icon('copy', 'w-3.5 h-3.5')}<span>复制</span>
      </button>` : '';

  function render() {
    argumentsCleanup();
    if (viewMode === 'raw') {
      container.innerHTML = `
        <div class="prompt-inspector-card">
          <div class="prompt-section-header">
            <div class="prompt-section-title">
              <span class="text-primary flex items-center">${icon('code', 'w-4 h-4')}</span>
              <span>${escapeHtml(options.title || '原始 Prompt 内容')}</span>
            </div>
            <div class="flex items-center gap-2">
              ${historyOrCopyButton}
              ${
                options.showRawToggle
                  ? `
                <button class="btn btn-outline btn-sm" id="pi-toggle-view-btn">
                  ${icon('eye', 'w-3.5 h-3.5')}
                  <span>切换可视化</span>
                </button>
              `
                  : ''
              }
            </div>
          </div>
          <pre class="card p-3 bg-muted text-xs font-mono whitespace-pre-wrap select-text leading-relaxed text-foreground" style="max-height: 30rem; overflow-y: auto;">${escapeHtml(
            parsed.raw || '（无内容）',
          )}</pre>
        </div>
      `;
      bindRawEvents();
      return;
    }

    const totalSummarizedMsgs = parsed.summaryGroups.reduce(
      (acc, g) => acc + (g.parsedMessages ? conversationMessageCount(g.parsedMessages) : g.messages?.length || 0),
      0,
    );

    container.innerHTML = `
      <div class="prompt-inspector-card">
        <!-- Top Toolbar / Badges -->
        <div class="flex items-center justify-between gap-3 flex-wrap border-b border-border pb-2.5">
          <div class="flex items-center gap-2 flex-wrap text-xs">
            ${
              options.onViewSummary
                ? `<button class="btn btn-outline btn-sm" id="pi-view-summary-btn" title="查看${chatLabel}总结">
                    ${icon('sparkles', 'w-3.5 h-3.5 text-info')}
                    <span>${chatLabel}总结</span>
                  </button>`
                : `<span class="badge badge-outline flex items-center gap-1">
                    ${icon('sparkles', 'w-3 h-3 text-info')}
                    <span>Prompt Inspector</span>
                  </span>`
            }
            ${
              options.onConfigureModel
                ? `<button class="btn btn-outline btn-sm" id="pi-model-config-btn" title="配置模型">
                    ${icon('settings', 'w-3.5 h-3.5')}
                    <span>模型配置</span>
                  </button>`
                : options.modelConfigHref
                  ? `<a class="btn btn-outline btn-sm" title="配置模型" href="${escapeHtml(options.modelConfigHref)}">
                    ${icon('settings', 'w-3.5 h-3.5')}
                    <span>模型配置</span>
                  </a>`
                : ''
            }
            ${
              parsed.summaryGroups.length > 0
                ? `<span class="badge badge-outline text-xs text-info border-info/30 bg-info/5">${
                    parsed.summaryGroups.length === 1
                      ? `最新压缩批次 (${totalSummarizedMsgs} 条消息)`
                      : `${parsed.summaryGroups.length} 个摘要分组 (${totalSummarizedMsgs} 条消息)`
                  }</span>`
                : ''
            }
            ${
              parsed.recentMessages.length > 0
                ? `<span class="badge badge-info text-xs">${conversationMessageCount(parsed.recentMessages)} 条未压缩消息</span>`
                : ''
            }
          </div>
          <div class="flex items-center gap-2">
            ${historyOrCopyButton}
            ${
              options.showRawToggle
                ? `
              <button class="btn btn-outline btn-sm" id="pi-toggle-view-btn" title="查看原始文本">
                ${icon('code', 'w-3.5 h-3.5')}
                <span>原始文本</span>
              </button>
            `
                : ''
            }
          </div>
        </div>

        <!-- Trigger User Message -->
        ${
          parsed.userMessage && !parsed.requestMessages?.length
            ? `
          <div class="prompt-section">
            <div class="prompt-section-header">
              <div class="prompt-section-title">
                <span class="text-primary flex items-center">${icon('chat', 'w-3.5 h-3.5')}</span>
                <span>当前触发消息 (User Message)</span>
              </div>
            </div>
            <div class="card p-3 text-xs leading-relaxed select-text bg-muted/40 text-foreground whitespace-pre-wrap">${escapeHtml(
              parsed.userMessage,
            )}</div>
          </div>
        `
            : ''
        }

        <!-- Images attached to the LLM request -->
        ${
          parsed.images.length > 0
            ? `
          <div class="prompt-section">
            <div class="prompt-section-header">
              <div class="prompt-section-title">
                <span class="text-primary flex items-center">${icon('eye', 'w-3.5 h-3.5')}</span>
                <span>请求图片</span>
              </div>
              <span class="text-xs text-muted">${parsed.images.length} 张 · 点击图片查看原图</span>
            </div>
            ${renderPromptImages(parsed.images)}
          </div>
        `
            : ''
        }

        <!-- Section 1: Latest summarized message batch and current compact content -->
        ${
          parsed.summaryGroups.length > 0
            ? `
          <div class="prompt-section">
            <div class="prompt-section-header">
              <div class="prompt-section-title">
                <span class="text-info flex items-center">${icon('sparkles', 'w-3.5 h-3.5')}</span>
                <span>最新压缩批次 (${privateSession ? '最近一次私聊 compact' : '最近一次滚动总结'})</span>
              </div>
              <span class="text-xs text-muted">在右侧卡片展开查看当前${chatLabel} compact 内容</span>
            </div>
            <div class="prompt-section-body">
              <div class="group-messages-container">
                ${renderSummaryGroups(parsed.summaryGroups, parsed, chatLabel, botName)}
              </div>
            </div>
          </div>
        `
            : ''
        }

        <!-- Section 2: Fallback Running Summary (If running summary exists but no explicit groups) -->
        ${
          parsed.summaryGroups.length === 0 && parsed.runningSummary
            ? `
          <div class="prompt-section">
            <div class="prompt-section-header">
              <div class="prompt-section-title">
                <span class="text-info flex items-center">${icon('sparkles', 'w-3.5 h-3.5')}</span>
                <span>${privateSession ? '私聊 compact 摘要' : '群聊滚动摘要 (group_running_summary)'}</span>
              </div>
            </div>
            <div class="card p-3 text-xs leading-relaxed select-text bg-info-bg/30 border-info-border/40 text-foreground whitespace-pre-wrap">${escapeHtml(
              parsed.runningSummary,
            )}</div>
          </div>
        `
            : ''
        }

        <!-- Section 2b: Group compact disabled by the group compact whitelist -->
        ${
          parsed.compactDisabled && !privateSession
            ? `
          <div class="prompt-section">
            <div class="prompt-section-header">
              <div class="prompt-section-title">
                <span class="text-warning flex items-center">${icon('sparkles', 'w-3.5 h-3.5')}</span>
                <span>群聊 compact 已禁用</span>
              </div>
            </div>
            <div class="card p-3 text-xs leading-relaxed text-muted">本群未在群聊压缩白名单中：不触发群聊压缩，也不注入群聊总结；未压缩的最近群消息仍会提供；Bot 仍会被正常唤醒。</div>
          </div>
        `
            : ''
        }

        ${parsed.requestMessages?.length ? `
          <div class="prompt-section">
            <div class="prompt-section-header"><div class="prompt-section-title">${icon('code', 'w-3.5 h-3.5')}<span>实际请求对话与工具记录</span></div></div>
            <div class="prompt-section-body"><div class="group-messages-container">
              ${parsed.requestMessages.map((msg) => renderSingleMessageRow(msg, false, parsed, botName)).join('')}
            </div></div>
          </div>` : ''}

        <!-- Section 3: Pending / Uncompacted Recent Group Messages -->
        ${
          parsed.recentMessages.length > 0
            ? `
          <div class="prompt-section">
            <div class="prompt-section-header">
              <div class="prompt-section-title">
                <span class="text-primary flex items-center">${icon('users', 'w-3.5 h-3.5')}</span>
                <span>${privateSession ? '当前私聊消息 (history)' : '当前未压缩消息 (recent_group_messages)'}</span>
              </div>
              <span class="text-xs text-muted">${privateSession ? '当前保留的私聊对话记录，不包含 compact 注入的摘要与确认消息' : '待进入下一次滚动压缩的最新群消息'}</span>
            </div>
            <div class="prompt-section-body">
              <div class="group-messages-container">
                ${parsed.recentMessages.map((msg) => renderSingleMessageRow(msg, false, parsed, botName)).join('')}
              </div>
            </div>
          </div>
        `
            : ''
        }

        <!-- Delivery Context (if previous assistant message failed to deliver) -->
        ${
          parsed.deliveryContext
            ? `
          <div class="prompt-section">
            <div class="prompt-section-header">
              <div class="prompt-section-title">
                <span class="text-amber-500 flex items-center">${icon('alert_circle', 'w-3.5 h-3.5')}</span>
                <span>未送达上下文 (delivery_context)</span>
              </div>
            </div>
            <div class="card p-3 text-xs leading-relaxed select-text bg-amber-500/10 border-amber-500/30 text-amber-900 dark:text-amber-200 whitespace-pre-wrap">${escapeHtml(
              parsed.deliveryContext,
            )}</div>
          </div>
        `
            : ''
        }

        <!-- Tool records the backend attached to this request (never stored in history) -->
        ${
          parsed.toolActivity?.length
            ? `
          <div class="prompt-section">
            <div class="prompt-section-header">
              <div class="prompt-section-title">
                <span class="text-primary flex items-center">${icon('wrench', 'w-3.5 h-3.5')}</span>
                <span>近期工具记录 (recent_tool_activity)</span>
              </div>
            </div>
            ${parsed.toolActivity.map(renderToolActivity).join('')}
          </div>
        `
            : ''
        }

        <!-- Response Context / System Context / Reply Context (if any) -->
        ${
          parsed.replyContext
            ? `
          <div class="prompt-section">
            <div class="prompt-section-header">
              <div class="prompt-section-title">
                <span class="text-primary flex items-center">${icon('message_square', 'w-3.5 h-3.5')}</span>
                <span>回复上下文 (reply_context)</span>
              </div>
            </div>
            <div class="card p-3 text-xs leading-relaxed select-text bg-muted/40 text-foreground whitespace-pre-wrap">${escapeHtml(
              parsed.replyContext,
            )}</div>
          </div>
        `
            : ''
        }

        ${
          parsed.responseContext
            ? `
          <div class="prompt-section">
            <div class="prompt-section-header">
              <div class="prompt-section-title">
                <span class="text-primary flex items-center">${icon('info', 'w-3.5 h-3.5')}</span>
                <span>响应上下文 (response_context)</span>
              </div>
            </div>
            <div class="card p-3 text-xs leading-relaxed select-text bg-muted/40 text-foreground whitespace-pre-wrap">${escapeHtml(
              parsed.responseContext,
            )}</div>
          </div>
        `
            : ''
        }

        ${
          parsed.systemContext
            ? `
          <div class="prompt-section">
            <div class="prompt-section-header">
              <div class="prompt-section-title">
                <span class="text-primary flex items-center">${icon('info', 'w-3.5 h-3.5')}</span>
                <span>系统上下文 (system_context)</span>
              </div>
            </div>
            <div class="card p-3 text-xs leading-relaxed select-text bg-muted/40 text-foreground whitespace-pre-wrap">${escapeHtml(
              parsed.systemContext,
            )}</div>
          </div>
        `
            : ''
        }

        <!-- System Prompt -->
        ${
          parsed.systemPrompt
            ? `
          <details class="prompt-section">
            <summary class="prompt-section-header cursor-pointer select-none py-1">
              <div class="prompt-section-title">
                <span class="text-primary flex items-center">${icon('sparkles', 'w-3.5 h-3.5')}</span>
                <span>System Prompt</span>
              </div>
              <span class="text-xs text-muted">点击展开/折叠</span>
            </summary>
            <pre class="card p-3 mt-1 bg-muted/40 text-xs font-mono whitespace-pre-wrap select-text leading-relaxed text-foreground" style="max-height: 18rem; overflow-y: auto;">${escapeHtml(
              parsed.systemPrompt,
            )}</pre>
          </details>
        `
            : ''
        }
      </div>
    `;

    bindInteractiveEvents();
  }

  function bindRawEvents() {
    container.querySelector('#pi-history-btn')?.addEventListener('click', () => options.onViewHistory?.());
    const copyBtn = container.querySelector<HTMLButtonElement>('#pi-copy-btn');
    copyBtn?.addEventListener('click', async () => {
      const success = await copyToClipboard(parsed.raw);
      if (success) toast.success('已复制 Prompt 内容');
      else toast.error('复制失败，请手动复制');
    });

    const toggleBtn = container.querySelector<HTMLButtonElement>('#pi-toggle-view-btn');
    toggleBtn?.addEventListener('click', () => {
      viewMode = 'visual';
      render();
    });
  }

  function bindInteractiveEvents() {
    container.querySelector('#pi-history-btn')?.addEventListener('click', () => options.onViewHistory?.());
    argumentsCleanup = bindToolArguments(container, options.loadToolArguments);
    container.querySelector<HTMLButtonElement>('#pi-view-summary-btn')
      ?.addEventListener('click', () => options.onViewSummary?.());

    container.querySelector<HTMLButtonElement>('#pi-model-config-btn')
      ?.addEventListener('click', () => options.onConfigureModel?.());

    const copyBtn = container.querySelector<HTMLButtonElement>('#pi-copy-btn');
    copyBtn?.addEventListener('click', async () => {
      const success = await copyToClipboard(parsed.raw);
      if (success) toast.success('已复制 Prompt 内容');
      else toast.error('复制失败，请手动复制');
    });

    const toggleBtn = container.querySelector<HTMLButtonElement>('#pi-toggle-view-btn');
    toggleBtn?.addEventListener('click', () => {
      viewMode = 'raw';
      render();
    });

  }

  render();

  return () => {
    argumentsCleanup();
  };
}

/**
 * Renders all summary groups with their current compact content.
 */
function renderSummaryGroups(
  summaryGroups: SummaryGroupInfo[],
  contextModel?: ModelNames,
  chatLabel = '群聊',
  botName = DEFAULT_BOT_NAME,
): string {
  return summaryGroups
    .map((group, idx) => {
      const messages = group.parsedMessages || (group.messages || []).map((line) => parseMessageLine(line, botName));
      return renderSummaryGroupBlock(messages, group, idx, contextModel, chatLabel, botName);
    })
    .join('');
}

/**
 * Renders a single summary group block with an expandable compact card.
 */
function renderSummaryGroupBlock(
  messages: GroupMessageItem[],
  group: SummaryGroupInfo,
  groupIdx: number,
  contextModel?: ModelNames,
  chatLabel = '群聊',
  botName = DEFAULT_BOT_NAME,
): string {
  const rowsHtml = messages.map((m) => renderSingleMessageRow(m, true, contextModel, botName)).join('');

  return `
    <div class="summary-group-wrapper" data-group-index="${groupIdx}">
      <!-- Latest compacted message batch -->
      <div class="summary-group-messages">
        ${rowsHtml}
      </div>

      <!-- Expandable current group compact content -->
      <details class="summary-compact-card">
        <summary class="summary-compact-card-header">
          <span class="summary-compact-card-title-wrap">
            <span class="summary-compact-card-icon">${icon('sparkles', 'w-3.5 h-3.5')}</span>
            <span class="summary-compact-card-title">当前${chatLabel} compact 内容</span>
          </span>
          <span class="summary-compact-card-meta">
            <span>${conversationMessageCount(messages)} 条消息</span>
            <span class="summary-compact-card-chevron" aria-hidden="true">${icon('chevron_down', 'w-3.5 h-3.5')}</span>
          </span>
        </summary>
        <div class="summary-compact-card-body select-text">${escapeHtml(group.summary || '暂无 compact 内容')}</div>
      </details>
    </div>
  `;
}

/**
 * Renders an individual message entry row.
 */
export function renderSingleMessageRow(
  msg: GroupMessageItem,
  isSummarized: boolean,
  contextModel?: ModelNames,
  botName = DEFAULT_BOT_NAME,
  interpretToolNotes = true,
): string {
  const activity = interpretToolNotes ? messageToolActivity(msg) : undefined;
  if (activity) return renderToolActivity(activity);
  const uncompactedClass = isSummarized ? '' : 'is-uncompacted';
  const isAssistant = msg.role === 'assistant';
  const roleClass = isAssistant ? 'is-assistant' : 'is-user';
  const defaultSender = isAssistant ? botName : '用户';
  const displaySender = msg.sender || defaultSender;
  const isArchivedReply = msg.model !== undefined;
  const archivedMapping = msg.model && msg.modelDisplayName !== msg.model ? msg.modelDisplayName : undefined;
  const modelLabel = isArchivedReply
    ? archivedMapping || msg.model || '未记录'
    : contextModel?.modelDisplayName || contextModel?.model || '未知模型';
  const contextModelNote = '当前上下文模型，历史回复当时使用的模型可能不同';
  const modelTitle = isArchivedReply
    ? msg.model
      ? `记录的上游模型：${msg.model}${archivedMapping ? `\n当前目录映射：${archivedMapping}` : ''}`
      : '未记录该回复的上游模型'
    : contextModel?.model ? `${contextModel.model}\n${contextModelNote}` : contextModelNote;

  return `
    <div class="group-msg-row ${uncompactedClass} ${roleClass}" ${msg.id ? `data-msg-id="${escapeHtml(msg.id)}"` : ''}>
      <div class="msg-meta">
        ${
          isAssistant
            ? `<span class="badge badge-purple msg-role-badge text-[10px] py-0 px-1 font-medium" title="${escapeHtml(modelTitle)}">Bot (${escapeHtml(modelLabel)})</span>`
            : `<span class="badge badge-outline msg-role-badge text-[10px] py-0 px-1 font-medium text-muted">User</span>`
        }
        ${msg.time ? `<span class="msg-time">${escapeHtml(formatMessageTime(msg.time))}</span>` : ''}
        <span class="msg-sender ${isAssistant ? 'text-purple-600 dark:text-purple-400 font-semibold' : ''}">${escapeHtml(displaySender)}</span>
        ${
          msg.senderId
            ? `<span class="text-[10px] text-muted font-mono">(${escapeHtml(msg.senderId)})</span>`
            : ''
        }
        ${msg.id ? `<span class="msg-id">#${escapeHtml(msg.id)}</span>` : ''}
      </div>
      <div class="msg-content select-text ${isAssistant ? 'text-foreground/95' : ''}">${renderMessageContent(msg.content, msg.imageHashes)}</div>
      ${renderMessageTranscriptions(msg)}
      ${msg.promptContexts?.length ? `
        <details class="mt-2 text-xs">
          <summary class="cursor-pointer text-muted select-none">附加上下文</summary>
          ${msg.promptContexts.map((context) => `
            <div class="mt-2 text-muted">${escapeHtml(context.name)}</div>
            <pre class="mt-1 whitespace-pre-wrap break-all select-text">${escapeHtml(context.content)}</pre>
          `).join('')}
        </details>
      ` : ''}
    </div>
  `;
}

/**
 * Renders model transcriptions attached to a message: the vision model's image
 * description and the media model's audio/video transcription. Both are only
 * present when the content was routed through a transcription model.
 */
export function renderMessageTranscriptions(msg: Pick<GroupMessageItem, 'imageDescription' | 'mediaDescription'>): string {
  const items = [
    { label: '图片识别结果', text: msg.imageDescription },
    { label: '音视频转述结果', text: msg.mediaDescription },
  ].filter((item) => item.text?.trim());
  return items.map((item) => `
      <div class="msg-transcription select-text"><span class="msg-transcription-label">${item.label}</span>${escapeHtml(item.text!.trim())}</div>`).join('');
}

const messageImagePlaceholder = /\[图片\]|\[image(?: [^\]]*)?\]/g;
const imageHashPattern = /^[a-f0-9]{64}$/;

/**
 * Escapes message text and turns each image placeholder ([图片] from users,
 * [image ...] from the bot) into a hover-previewable reference when the backend
 * supplied one key per placeholder. A count mismatch means the mapping is
 * unreliable, so every placeholder stays plain text.
 */
export function renderMessageContent(content: string, imageHashes?: string[]): string {
  const matches = [...content.matchAll(messageImagePlaceholder)];
  if (!imageHashes?.length || matches.length !== imageHashes.length) return escapeHtml(content);

  let rendered = '';
  let cursor = 0;
  matches.forEach((match, index) => {
    const start = match.index ?? 0;
    rendered += escapeHtml(content.slice(cursor, start));
    const hash = imageHashes[index];
    rendered += imageHashPattern.test(hash)
      ? `<span class="msg-image-ref" tabindex="0" data-image-url="${escapeHtml(instanceURL(`/api/log-images/${hash}`))}">${escapeHtml(match[0])}</span>`
      : escapeHtml(match[0]);
    cursor = start + match[0].length;
  });
  return rendered + escapeHtml(content.slice(cursor));
}

const loggedImagePlaceholder = /^\[image omitted: type=([^,\]]+), size=(\d+) bytes, sha256=([a-f0-9]{64})\]$/;
const loggedImagePlaceholderInText =
  /\[image omitted: type=([^,\]]+), size=(\d+) bytes, sha256=([a-f0-9]{64})\]/g;
const inlineImageDataURL = /^data:(image\/[A-Za-z0-9.+-]+);base64,([A-Za-z0-9+/=]+)$/;

export function renderLoggedImagesInText(value: string): string {
  let rendered = '';
  let cursor = 0;
  let match: RegExpExecArray | null;
  loggedImagePlaceholderInText.lastIndex = 0;

  while ((match = loggedImagePlaceholderInText.exec(value)) !== null) {
    rendered += escapeHtml(value.slice(cursor, match.index));
    const hash = match[3];
    rendered += renderPromptImages([
      {
        mimeType: match[1],
        size: Number(match[2]),
        hash,
        url: instanceURL(`/api/log-images/${hash}`),
      },
    ]);
    cursor = match.index + match[0].length;
  }

  rendered += escapeHtml(value.slice(cursor));
  return rendered;
}

function parsePromptImage(value: string | undefined): PromptImage | undefined {
  if (!value) return undefined;

  const placeholder = value.match(loggedImagePlaceholder);
  if (placeholder) {
    const hash = placeholder[3];
    return {
      mimeType: placeholder[1],
      size: Number(placeholder[2]),
      hash,
      url: instanceURL(`/api/log-images/${hash}`),
    };
  }

  const inlineImage = value.match(inlineImageDataURL);
  if (!inlineImage) return undefined;

  const encoded = inlineImage[2];
  const padding = encoded.endsWith('==') ? 2 : encoded.endsWith('=') ? 1 : 0;
  return {
    mimeType: inlineImage[1],
    size: Math.max(0, Math.floor((encoded.length * 3) / 4) - padding),
    url: value,
  };
}

function renderPromptImages(images: PromptImage[]): string {
  return `
    <div class="prompt-image-list">
      ${images
        .map(
          (image) => `
        <figure class="prompt-image-row">
          <a class="prompt-image-preview" ${image.hash ? 'data-auth-preview' : ''} href="${image.hash ? '#' : escapeHtml(image.url)}" target="_blank" rel="noopener noreferrer">
            <img ${image.hash ? 'data-auth-src' : 'src'}="${escapeHtml(image.url)}" alt="请求图片" loading="lazy" decoding="async" />
          </a>
          <figcaption class="prompt-image-meta">
            <span>${escapeHtml(image.mimeType)}</span>
            <span>${formatImageSize(image.size)}</span>
            ${
              image.hash
                ? `<code>sha256:${escapeHtml(image.hash)}</code>`
                : ''
            }
          </figcaption>
        </figure>
      `,
        )
        .join('')}
    </div>
  `;
}

function formatImageSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MiB`;
}

/**
 * Opens a full-featured modal dialog for Prompt inspection.
 */
export function openPromptInspectorDialog(
  raw: string,
  title = 'Prompt Inspector',
  botName = DEFAULT_BOT_NAME,
  loadToolArguments?: ToolArgumentsLoader,
): void {
  let cleanup: (() => void) | undefined;
  openDialog({
    title,
    description: '查看发送给 LLM 的结构化上下文、群消息历史与摘要分组',
    maxWidth: '54rem',
    bodyHtml: `<div id="dialog-prompt-inspector-mount"></div>`,
    footerHtml: `
      <button class="btn btn-outline btn-sm" id="pi-dialog-close-btn">
        <span>关闭</span>
      </button>
    `,
    onMount: (dialogEl, close) => {
      const mountEl = dialogEl.querySelector<HTMLElement>('#dialog-prompt-inspector-mount');
      if (mountEl) {
        cleanup = renderPromptInspector(mountEl, raw, { showRawToggle: true, title, botName, loadToolArguments });
      }
      dialogEl.querySelector('#pi-dialog-close-btn')?.addEventListener('click', close);
    },
    onClose: () => cleanup?.(),
  });
}
