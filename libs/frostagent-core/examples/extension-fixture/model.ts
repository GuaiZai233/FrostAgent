import { defineExtension } from '../../src/extension';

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

function usageFrom(value: unknown) {
  if (value === undefined || value === null) return null;
  const usage = record(value);
  const prompt = typeof usage.prompt_tokens === 'number' && Number.isFinite(usage.prompt_tokens) ? usage.prompt_tokens : 0;
  const completion = typeof usage.completion_tokens === 'number' && Number.isFinite(usage.completion_tokens) ? usage.completion_tokens : 0;
  const total = typeof usage.total_tokens === 'number' && Number.isFinite(usage.total_tokens) ? usage.total_tokens : prompt + completion;
  const result: Record<string, unknown> = {
    prompt_tokens: prompt,
    completion_tokens: completion,
    total_tokens: total,
    reported: {
      prompt: typeof usage.prompt_tokens === 'number',
      completion: typeof usage.completion_tokens === 'number',
      total: typeof usage.total_tokens === 'number',
    },
  };
  if (usage.prompt_tokens_details !== undefined && usage.prompt_tokens_details !== null) {
    const details = record(usage.prompt_tokens_details);
    if (typeof details.cached_tokens === 'number') result.cached_prompt_tokens = details.cached_tokens;
  }
  return result;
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

function sendBody(call: HostCall, config: ModelConfig, path: string, body: unknown, stream = false) {
  // Bound each encoded bridge message independently. Never split a UTF-16
  // surrogate pair, since each chunk crosses the bridge as valid JSON.
  const text = JSON.stringify(body);
  const token = config.token;
  let start = 0;
  while (text.length - start > 512) {
    let end = start + 512;
    const last = text.charCodeAt(end - 1);
    if (last >= 0xd800 && last <= 0xdbff) end--;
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
  let text = part.body;
  while (part.more === true) {
    part = record(call.capability('network.http', 'receive', { token: config.token }));
    if (typeof part.body !== 'string') throw Error();
    text += part.body;
  }
  return { status, body: text };
}

function responseFrom(raw: unknown) {
  const root = record(raw);
  if (root.error || !Array.isArray(root.choices) || root.choices.length === 0) throw Error();
  const choice = record(root.choices[0]);
  if (choice.finish_reason === 'error') throw Error();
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
    usage: usageFrom(root.usage),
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
        let finished = false;
        let truncated = false;
        const calls = new Map<number, { id: string; type: string; function: { name: string; arguments: string } }>();
        let usage: unknown = null;
        for (;;) {
          const chunk = record(call.capability('network.http', 'read', { token }));
          if (chunk.done === true) throw Error();
          if (typeof chunk.line !== 'string') throw Error();
          const line = chunk.line.trim();
          if (!line || line.startsWith(':')) continue;
          if (line.startsWith('event:') && line.slice(6).trim() === 'error') throw Error();
          if (!line.startsWith('data:')) continue;
          const payload = line.slice(5).trim();
          if (payload === '[DONE]') break;
          const event = record(JSON.parse(payload));
          if (event.error || (event.code !== undefined && event.message)) throw Error();
          if (event.usage !== undefined && event.usage !== null) usage = usageFrom(event.usage);
          if (!Array.isArray(event.choices) || event.choices.length === 0) continue;
          const choice = event.choices.map(record).find(c => c.index === undefined || c.index === 0);
          if (!choice) continue;
          if (finished || choice.finish_reason === 'error') throw Error();
          if (typeof choice.finish_reason === 'string' && choice.finish_reason) {
            finished = true;
            truncated = choice.finish_reason === 'length';
          }
          const deltaValue = choice.delta;
          if (deltaValue === undefined || deltaValue === null) continue;
          const delta = record(deltaValue);
          if (typeof delta.content === 'string' && delta.content.length > 0) {
            content += delta.content;
            call.capability('model.emit', 'emit', { token, text: delta.content });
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
        if (!finished) throw Error();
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
      if (root.error || !Array.isArray(root.data) || root.data.length === 0) throw Error();
      const ordered = root.data
        .map((raw, position) => {
          const item = record(raw);
          const index = typeof item.index === 'number' ? item.index : position;
          if (!Array.isArray(item.embedding) || item.embedding.some((value) => typeof value !== 'number' || !Number.isFinite(value)))
            throw Error();
          return { index, embedding: item.embedding };
        })
        .sort((left, right) => left.index - right.index);
      if (ordered.length !== query.input.length || ordered.some((item, index) => item.index !== index || !item.embedding.length || item.embedding.length !== ordered[0].embedding.length)) throw Error();
      return {
        vectors: ordered.map((item) => item.embedding),
        usage: usageFrom(root.usage),
      };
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
