import { defineExtension } from '../../src/extension';
import { utf8Prefix } from '../../src/index';

function record(value: unknown): Record<string, unknown> {
  if (value === null || typeof value !== 'object' || Array.isArray(value))
    throw Error();
  return value as Record<string, unknown>;
}

interface ModelConfig {
  token: string;
  revision: number;
  embedding_fingerprint: string;
  endpoint: string;
  api_key: string;
  model: string;
}

function pluginConfig(frame: unknown, call: HostCall): ModelConfig {
  const token = record(frame).token;
  if (typeof token !== 'string' || !token) throw Error();
  const value = record(call.capability('model.config', 'get', { token }));
  if (
    typeof value.revision !== 'number' || !Number.isSafeInteger(value.revision) || value.revision <= 0 ||
    typeof value.embedding_fingerprint !== 'string' || !value.embedding_fingerprint ||
    typeof value.endpoint !== 'string' ||
    !value.endpoint ||
    typeof value.api_key !== 'string' ||
    !value.api_key ||
    typeof value.model !== 'string' ||
    !value.model
  )
    throw Error();
  return {
    token,
    revision: value.revision,
    embedding_fingerprint: value.embedding_fingerprint,
    endpoint: value.endpoint.replace(/\/+$/, ''),
    api_key: value.api_key,
    model: value.model,
  };
}

function tokens(value: unknown): number | undefined {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0 ? value : undefined;
}

function usageFrom(value: unknown, embedding = false) {
  if (value === undefined || value === null) return null;
  const usage = record(value);
  const prompt = tokens(usage.prompt_tokens);
  const completion = tokens(usage.completion_tokens) ?? (embedding ? 0 : undefined);
  const total = tokens(usage.total_tokens) ??
    (prompt !== undefined && completion !== undefined ? tokens(prompt + completion) : undefined);
  const details = record(usage.prompt_tokens_details ?? {});
  const cached = tokens(details.cached_tokens) ?? tokens(usage.prompt_cache_hit_tokens);
  return {
    prompt_tokens: prompt ?? 0,
    completion_tokens: completion ?? 0,
    total_tokens: total ?? 0,
    reported: { prompt: prompt !== undefined, completion: completion !== undefined, total: total !== undefined },
    ...(cached !== undefined ? { cached_prompt_tokens: cached } : {}),
  };
}

function openAIMessage(value: unknown) {
  const message = record(value);
  if (typeof message.Role !== 'string' || !message.Role) throw Error();
  const result: Record<string, unknown> = { role: message.Role };
  const content = message.Content;
  if (typeof content === 'string' || content === null || content === undefined) {
    result.content = typeof content === 'string' ? content : '';
  } else if (Array.isArray(content)) {
    result.content = content.map((raw) => {
      const part = record(raw);
      if (part.type === 'text') return { type: 'text', text: typeof part.text === 'string' ? part.text : '' };
      if (part.type === 'image_url') return { type: 'image_url', image_url: part.image_url };
      if (part.type === 'input_audio') return { type: 'input_audio', input_audio: part.input_audio };
      if (part.type === 'video_url') return { type: 'video_url', video_url: part.video_url };
      throw Error();
    });
  } else {
    throw Error();
  }
  if (Array.isArray(message.ToolCalls) && message.ToolCalls.length > 0) {
    result.tool_calls = message.ToolCalls.map((raw) => {
      const call = record(raw);
      const fn = record(call.Function);
      if (typeof fn.Name !== 'string' || typeof fn.Arguments !== 'string') throw Error();
      return {
        id: typeof call.ID === 'string' ? call.ID : '',
        type: typeof call.Type === 'string' && call.Type ? call.Type : 'function',
        function: { name: fn.Name, arguments: fn.Arguments },
      };
    });
  }
  if (message.Role === 'tool') {
    if (typeof message.ToolCallID !== 'string' || !message.ToolCallID) throw Error();
    result.tool_call_id = message.ToolCallID;
  }
  return result;
}

function upstreamBody(input: unknown, config: ModelConfig, stream: boolean) {
  const request = record(input);
  if (request.Messages !== undefined && request.Messages !== null && !Array.isArray(request.Messages))
    throw Error();
  const messages = Array.isArray(request.Messages) ? request.Messages.map(openAIMessage) : [];
  const body: Record<string, unknown> = { model: config.model, messages, stream };
  if (request.Tools !== undefined && request.Tools !== null) {
    if (!Array.isArray(request.Tools)) throw Error();
    if (request.Tools.length > 0) {
      body.tools = request.Tools.map((raw) => {
        const tool = record(raw);
        if (typeof tool.Name !== 'string' || !tool.Name) throw Error();
        return {
          type: 'function',
          function: {
            name: tool.Name,
            description: typeof tool.Description === 'string' ? tool.Description : '',
            parameters: tool.Parameters === undefined || tool.Parameters === null ? { type: 'object' } : tool.Parameters,
          },
        };
      });
    }
  }
  if (stream) body.stream_options = { include_usage: true };
  if (body.tools && typeof request.ToolChoice === 'string' && request.ToolChoice) {
    const choice = request.ToolChoice;
    body.tool_choice = choice === 'auto' || choice === 'none'
      ? choice : { type: 'function', function: { name: choice } };
  }
  if (request.BoundedOutput === true && typeof request.MaxTokens === 'number' && request.MaxTokens > 0) body.max_tokens = request.MaxTokens;
  if (typeof request.Temperature === 'number' && request.Temperature !== 0) body.temperature = request.Temperature;
  return body;
}

function requestHeaders(config: ModelConfig) {
  return { Authorization: `Bearer ${config.api_key}`, 'Content-Type': 'application/json' };
}

type HostCall = Readonly<{
  capability(name: string, operation: string, input?: unknown): unknown;
}>;

// Both uploads and emitted text are JSON strings inside a bridge envelope.
// Bound each fragment independently and keep UTF-16 surrogate pairs together.
function chunkEnd(text: string, start: number) {
  if (text.length - start <= 512) return text.length;
  const last = text.charCodeAt(start + 511);
  return start + (last >= 0xd800 && last <= 0xdbff ? 511 : 512);
}

function sendBody(call: HostCall, config: ModelConfig, path: string, body: unknown, stream = false) {
  const text = JSON.stringify(body);
  const token = config.token;
  let start = 0;
  while (text.length - start > 512) {
    const end = chunkEnd(text, start);
    call.capability('network.http', 'write', { token, chunk: text.slice(start, end) });
    start = end;
  }
  return record(call.capability('network.http', stream ? 'open' : 'request', {
    method: 'POST', token, url: `${config.endpoint}/v1/${path}`,
    headers: requestHeaders(config), body: text.slice(start),
  }));
}

function requestHTTP(call: HostCall, config: ModelConfig, path: string, body: unknown) {
  let part = sendBody(call, config, path, body);
  const status = part.status;
  if (typeof status !== 'number' || typeof part.body !== 'string') throw Error();
  const chunks = [part.body];
  while (part.more === true) {
    part = record(call.capability('network.http', 'receive', { token: config.token }));
    if (typeof part.body !== 'string') throw Error();
    chunks.push(part.body);
  }
  return { status, body: chunks.join('') };
}

function readLine(call: HostCall, token: string) {
  let line = '';
  for (;;) {
    const part = record(call.capability('network.http', 'read', { token }));
    if (part.done === true || typeof part.line !== 'string') throw Error();
    line += part.line;
    if (part.more === true) continue;
    if (!line.endsWith('\n') && !line.endsWith('\r')) throw Error();
    return line.slice(0, line.endsWith('\r\n') ? -2 : -1);
  }
}

// Azure asynchronous filtering can annotate a completed choice before [DONE].
// Accept only the metadata-only shape, never another delta or finish reason.
function isPassingAnnotation(choice: Record<string, unknown>): boolean {
  if (choice.index !== 0 || choice.finish_reason !== null || Object.keys(choice).length !== 4) return false;
  const offsets = record(choice.content_filter_offsets);
  const keys = ['check_offset', 'start_offset', 'end_offset'];
  if (Object.keys(offsets).length !== keys.length || keys.some(key => tokens(offsets[key]) === undefined)) return false;
  const results = Object.values(record(choice.content_filter_results));
  return results.length > 0 && results.every(result => record(result).filtered === false);
}

// Only a blank line dispatches an event. A later field can still make a
// pending [DONE] an error, or contribute another line to the same payload.
function eventReader(call: HostCall, token: string) {
  let first = true;
  return () => {
    const data: string[] = [];
    let bytes = 0;
    let failed = false;
    for (;;) {
      let line = readLine(call, token);
      if (first && line.startsWith('\uFEFF')) line = line.slice(1);
      first = false;
      if (!line) {
        if (failed) throw Error();
        if (data.length) return data.join('\n');
        continue;
      }
      const colon = line.indexOf(':');
      const field = colon < 0 ? line : line.slice(0, colon);
      let value = colon < 0 ? '' : line.slice(colon + 1);
      if (value.startsWith(' ')) value = value.slice(1);
      if (field === 'event' && value.trim() === 'error') failed = true;
      if (field === 'data') {
        bytes += utf8Prefix(value).size + (data.length ? 1 : 0);
        if (bytes > 32 * 1024) throw Error();
        data.push(value);
      }
    }
  };
}

function responseFrom(raw: unknown) {
  const root = record(raw);
  if (root.error) throw Error();
  const usage = usageFrom(root.usage);
  if (!Array.isArray(root.choices) || root.choices.length === 0) return { unusable: true, usage };
  const choice = record(root.choices[0]);
  if (choice.finish_reason === 'error') throw Error();
  if (choice.finish_reason === 'content_filter') return { unusable: true, usage };
  const message = record(choice.message);
  const content = typeof message.content === 'string' ? message.content : '';
  const toolCalls = Array.isArray(message.tool_calls)
    ? message.tool_calls.map((rawCall) => {
        const call = record(rawCall);
        const fn = record(call.function ?? {});
        return {
          id: typeof call.id === 'string' ? call.id : '',
          type: typeof call.type === 'string' && call.type ? call.type : 'function',
          function: {
            name: typeof fn.name === 'string' ? fn.name : '',
            arguments: typeof fn.arguments === 'string' ? fn.arguments : JSON.stringify(fn.arguments ?? {}),
          },
        };
      })
    : [];
  return {
    message: { role: 'assistant', content, tool_calls: choice.finish_reason === 'length' ? [] : toolCalls, tool_call_id: '' },
    usage,
    output_truncated: choice.finish_reason === 'length',
  };
}

function failed(status: number) {
  return {
    error_status: status,
    message: { role: 'assistant', content: '', tool_calls: [], tool_call_id: '' },
    usage: null,
    output_truncated: false,
  };
}

/** Controlled model provider fixture: own config, generic network capability, real HTTP. */
export const model = defineExtension((core) => {
  const config = core.capability('model.config');
  const network = core.capability('network.http');
  const emitter = core.capability('model.emit');

  const service = core.service('model', {
    snapshot(frame, call) {
      return { revision: pluginConfig(frame, call).revision };
    },
    resolve(frame, call) {
      const query = record(record(frame).input);
      if (typeof query.workload !== 'string' || !query.workload) throw Error();
      const cfg = pluginConfig(frame, call);
      return {
        mode: 'model',
        model_id: 'ts-extension-model',
        model_display_name: 'TS Extension Model',
        upstream_model: cfg.model,
        max_input_tokens: 8192,
        capabilities: ['text', 'vision', 'audio', 'video', 'stream', 'tools', 'embedding'],
        inline_media: query.workload !== 'embedding',
        streaming: query.workload !== 'embedding',
        embedding_fingerprint: query.workload === 'embedding' ? cfg.embedding_fingerprint : '',
      };
    },
    async chat(frame, call) {
      const request = record(record(frame).input).request;
      const cfg = pluginConfig(frame, call);
      const response = requestHTTP(call, cfg, 'chat/completions', upstreamBody(request, cfg, false));
      if (typeof response.status !== 'number' || response.status < 200 || response.status >= 300)
        return failed(response.status as number);
      return responseFrom(JSON.parse(response.body as string));
    },
    async stream(frame, call) {
      const request = record(record(frame).input).request;
      const cfg = pluginConfig(frame, call);
      const token = cfg.token;
      const opened = sendBody(call, cfg, 'chat/completions', upstreamBody(request, cfg, true), true);
      if (typeof opened.status !== 'number') throw Error();
      try {
        if (opened.status < 200 || opened.status >= 300) return failed(opened.status as number);
        let content = '';
        let finishReason = '';
        const calls = new Map<number, { id: string; type: string; function: { name: string; arguments: string } }>();
        let usage: unknown = null;
        const readEvent = eventReader(call, token);
        for (;;) {
          const payload = readEvent();
          if (payload.trim() === '[DONE]') break;
          const event = record(JSON.parse(payload));
          if (event.error || (event.code !== undefined && event.message)) throw Error();
          if (event.usage !== undefined && event.usage !== null) usage = usageFrom(event.usage);
          if (!Array.isArray(event.choices) || event.choices.length === 0) continue;
          const updates = event.choices.map(record).filter(c => c.index === undefined || c.index === 0);
          if (updates.length > 1) throw Error();
          const choice = updates[0];
          if (!choice) continue;
          if (finishReason && isPassingAnnotation(choice)) continue;
          if (finishReason || choice.finish_reason === 'error') throw Error();
          if (typeof choice.finish_reason === 'string' && choice.finish_reason) {
            finishReason = choice.finish_reason;
            // Still drain the usage-only event and require [DONE].
            if (finishReason === 'content_filter') continue;
          }
          const deltaValue = choice.delta;
          if (deltaValue === undefined || deltaValue === null) continue;
          const delta = record(deltaValue);
          if (typeof delta.content === 'string' && delta.content.length > 0) {
            content += delta.content;
            for (let start = 0; start < delta.content.length;) {
              const end = chunkEnd(delta.content, start);
              call.capability('model.emit', 'emit', { token, text: delta.content.slice(start, end) });
              start = end;
            }
          }
          if (Array.isArray(delta.tool_calls)) {
            for (const raw of delta.tool_calls) {
              const fragment = record(raw);
              if (typeof fragment.index !== 'number' || !Number.isSafeInteger(fragment.index) || fragment.index < 0) throw Error();
              let current = calls.get(fragment.index);
              if (!current) {
                current = { id: '', type: 'function', function: { name: '', arguments: '' } };
                calls.set(fragment.index, current);
              }
              if (typeof fragment.id === 'string' && fragment.id) current.id = fragment.id;
              if (typeof fragment.type === 'string' && fragment.type) current.type = fragment.type;
              if (fragment.function !== undefined && fragment.function !== null) {
                const fn = record(fragment.function);
                if (typeof fn.name === 'string') current.function.name += fn.name;
                if (typeof fn.arguments === 'string') current.function.arguments += fn.arguments;
              }
            }
          }
        }
        if (!finishReason) throw Error();
        if (finishReason === 'content_filter') return { unusable: true, usage };
        const truncated = finishReason === 'length';
        const toolCalls: unknown[] = [];
        for (const index of [...calls.keys()].sort((left, right) => left - right)) {
          toolCalls.push(calls.get(index));
        }
        return {
          message: { role: 'assistant', content, tool_calls: truncated ? [] : toolCalls, tool_call_id: '' },
          usage,
          output_truncated: truncated,
        };
      } finally {
        try {
          call.capability('network.http', 'close', { token });
        } catch {
          // Cancellation may revoke the capability before the cleanup call.
        }
      }
    },
    async embed(frame, call) {
      const query = record(record(frame).input);
      if (!Array.isArray(query.input) || query.input.some((value) => typeof value !== 'string') || query.input.length === 0)
        throw Error();
      const cfg = pluginConfig(frame, call);
      const response = requestHTTP(call, cfg, 'embeddings', { model: cfg.model, input: query.input });
      if (typeof response.status !== 'number' || response.status < 200 || response.status >= 300) {
        return { error_status: response.status as number, vectors: [], usage: null };
      }
      const root = record(JSON.parse(response.body as string));
      if (root.error) throw Error();
      const usage = usageFrom(root.usage, true);
      const unusable = { unusable: true, usage };
      if (!Array.isArray(root.data) || root.data.length !== query.input.length) return unusable;
      const vectors: number[][] = [];
      let dimensions = 0;
      for (const [position, raw] of root.data.entries()) {
        if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return unusable;
        const item = record(raw);
        const index = item.index ?? position;
        if (typeof index !== 'number' || !Number.isSafeInteger(index) || index < 0 || index >= root.data.length || vectors[index]) return unusable;
        const vector = item.embedding;
        if (!Array.isArray(vector) || !vector.length || (dimensions && vector.length !== dimensions)) return unusable;
        if (vector.some(value => typeof value !== 'number' || !Number.isFinite(Math.fround(value))) ||
            !vector.some(value => Math.fround(value) !== 0)) return unusable;
        dimensions = vector.length;
        vectors[index] = vector;
      }
      return { vectors, usage };
    },
  });

  // Touch declared capability handles so the bundled fixture emphasizes that
  // the host grants each capability independently at activation.
  void config;
  void network;
  void emitter;
  return () => {
    service();
  };
});
