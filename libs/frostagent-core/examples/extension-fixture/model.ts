import { defineExtension } from '../../src/extension';

function record(value: unknown): Record<string, unknown> {
  if (value === null || typeof value !== 'object' || Array.isArray(value))
    throw Error();
  return value as Record<string, unknown>;
}

interface ModelConfig {
  endpoint: string;
  api_key: string;
  model: string;
}

function pluginConfig(call: Readonly<{ capability(name: string, operation: string, input?: unknown): unknown }>): ModelConfig {
  const value = record(call.capability('model.config', 'get', {}));
  if (
    typeof value.endpoint !== 'string' ||
    !value.endpoint ||
    typeof value.api_key !== 'string' ||
    !value.api_key ||
    typeof value.model !== 'string' ||
    !value.model
  )
    throw Error();
  return {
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
  if (typeof request.ToolChoice === 'string' && request.ToolChoice) body.tool_choice = request.ToolChoice;
  if (typeof request.MaxTokens === 'number' && request.MaxTokens > 0) body.max_tokens = request.MaxTokens;
  if (typeof request.Temperature === 'number' && request.Temperature !== 0) body.temperature = request.Temperature;
  return body;
}

function requestHeaders(config: ModelConfig) {
  return { Authorization: `Bearer ${config.api_key}`, 'Content-Type': 'application/json' };
}

function requestHTTP(call: Readonly<{ capability(name: string, operation: string, input?: unknown): unknown }>, config: ModelConfig, path: string, body: unknown) {
  const result = record(call.capability('network.http', 'request', {
    method: 'POST',
    url: `${config.endpoint}/v1/${path}`,
    headers: requestHeaders(config),
    body: JSON.stringify(body),
  }));
  if (typeof result.status !== 'number' || typeof result.body !== 'string') throw Error();
  return result;
}

function responseFrom(raw: unknown) {
  const root = record(raw);
  if (!Array.isArray(root.choices) || root.choices.length === 0) throw Error();
  const choice = record(root.choices[0]);
  const message = record(choice.message ?? {});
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
    message: { role: 'assistant', content, tool_calls: toolCalls, tool_call_id: '' },
    usage: usageFrom(root.usage),
    output_truncated: false,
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
    snapshot() {
      return { revision: 1 };
    },
    resolve(input, call) {
      const query = record(input);
      if (typeof query.workload !== 'string' || !query.workload) throw Error();
      const cfg = pluginConfig(call);
      return {
        mode: 'model',
        model_id: 'ts-extension-model',
        model_display_name: 'TS Extension Model',
        upstream_model: cfg.model,
        max_input_tokens: 8192,
        capabilities: ['text', 'vision', 'audio', 'video', 'stream', 'tools', 'embedding'],
        inline_media: true,
        streaming: true,
        embedding_fingerprint: 'ts-extension-embedding-v1',
      };
    },
    async chat(input, call) {
      const request = record(input).request;
      const cfg = pluginConfig(call);
      const response = requestHTTP(call, cfg, 'chat/completions', upstreamBody(request, cfg, false));
      if (typeof response.status !== 'number' || response.status < 200 || response.status >= 300)
        return failed(response.status as number);
      return responseFrom(JSON.parse(response.body as string));
    },
    async stream(input, call) {
      const value = record(input);
      const request = value.request;
      if (typeof value.emit_token !== 'string' || !value.emit_token) throw Error();
      const token = value.emit_token;
      const cfg = pluginConfig(call);
      const opened = record(call.capability('network.http', 'open', {
        method: 'POST',
        url: `${cfg.endpoint}/v1/chat/completions`,
        headers: requestHeaders(cfg),
        body: JSON.stringify(upstreamBody(request, cfg, true)),
        stream_token: token,
      }));
      if (typeof opened.id !== 'string' || typeof opened.status !== 'number') throw Error();
      const streamID = opened.id;
      try {
        if (opened.status < 200 || opened.status >= 300) return failed(opened.status as number);
        let content = '';
        const calls = new Map<number, { id: string; type: string; function: { name: string; arguments: string } }>();
        let usage: unknown = null;
        for (;;) {
          const chunk = record(call.capability('network.http', 'read', { id: streamID }));
          if (chunk.done === true) break;
          if (typeof chunk.line !== 'string') throw Error();
          const line = chunk.line.trim();
          if (!line || line.startsWith(':')) continue;
          if (!line.startsWith('data:')) continue;
          const payload = line.slice(5).trim();
          if (payload === '[DONE]') break;
          const event = record(JSON.parse(payload));
          if (event.usage !== undefined && event.usage !== null) usage = usageFrom(event.usage);
          if (!Array.isArray(event.choices) || event.choices.length === 0) continue;
          const choice = record(event.choices[0]);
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
              if (typeof fragment.index !== 'number') throw Error();
              let current = calls.get(fragment.index);
              if (!current) {
                current = { id: '', type: 'function', function: { name: '', arguments: '' } };
                calls.set(fragment.index, current);
              }
              if (typeof fragment.id === 'string') current.id += fragment.id;
              if (typeof fragment.type === 'string' && fragment.type) current.type = fragment.type;
              if (fragment.function !== undefined && fragment.function !== null) {
                const fn = record(fragment.function);
                if (typeof fn.name === 'string') current.function.name += fn.name;
                if (typeof fn.arguments === 'string') current.function.arguments += fn.arguments;
              }
            }
          }
        }
        const toolCalls: unknown[] = [];
        for (const index of [...calls.keys()].sort((left, right) => left - right)) {
          toolCalls.push(calls.get(index));
        }
        return {
          message: { role: 'assistant', content, tool_calls: toolCalls, tool_call_id: '' },
          usage,
          output_truncated: false,
        };
      } finally {
        try {
          call.capability('network.http', 'close', { id: streamID });
        } catch {
          // Cancellation may revoke the capability before the cleanup call.
        }
      }
    },
    async embed(input, call) {
      const query = record(input);
      if (!Array.isArray(query.input) || query.input.some((value) => typeof value !== 'string') || query.input.length === 0)
        throw Error();
      const cfg = pluginConfig(call);
      const response = requestHTTP(call, cfg, 'embeddings', { model: cfg.model, input: query.input });
      if (typeof response.status !== 'number' || response.status < 200 || response.status >= 300) {
        return { error_status: response.status as number, vectors: [], usage: null };
      }
      const root = record(JSON.parse(response.body as string));
      if (!Array.isArray(root.data) || root.data.length === 0) throw Error();
      const ordered = root.data
        .map((raw, position) => {
          const item = record(raw);
          const index = typeof item.index === 'number' ? item.index : position;
          if (!Array.isArray(item.embedding) || item.embedding.some((value) => typeof value !== 'number'))
            throw Error();
          return { index, embedding: item.embedding };
        })
        .sort((left, right) => left.index - right.index);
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
