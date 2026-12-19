/** Request-local Host capabilities. The Host authorizes each operation. */
export interface ToolCall {
  invoke(capability: string, payload: string): string;
}

export interface ToolInput {
  name: string;
  /** Raw JSON arguments from the caller. Validate before invoking the Host. */
  args: string;
  /** Optional fields supplied separately by the Host, not from args. */
  [field: string]: unknown;
}

export interface Tool {
  name: string;
  description: string;
  parameters: Record<string, unknown>;
  run(
    input: Readonly<ToolInput>,
    call: Readonly<ToolCall>,
  ): string | Promise<string>;
}

export interface FrostAgentCore {
  /** Registrations and subscriptions retire with the same Cordis effect. */
  tool(tool: Tool): () => void;
  subscribe(
    name: string,
    handler: (event: Readonly<Record<string, unknown>>) => unknown,
  ): () => void;
  /** Optional activation metadata for the Host adapter. Not an authorization. */
  metadata(value: Record<string, unknown>): () => void;
}

// Preserve public type import paths; the sticker implementation owns the types.
export type * from '../examples/sticker/types';

/** UTF-8 size and UTF-16 slice end of the longest prefix within the byte limit.
 * The interpreter does not require Node Buffer or browser TextEncoder. */
export function utf8Prefix(text: string, limit = Infinity) {
  let size = 0;
  let end = 0;
  while (end < text.length) {
    const code = text.codePointAt(end)!;
    const width = code < 128 ? 1 : code < 2048 ? 2 : code < 65536 ? 3 : 4;
    if (size + width > limit) break;
    size += width;
    end += code < 65536 ? 1 : 2;
  }
  return { size, end };
}

export type Plugin<Core = FrostAgentCore> = (
  core: Readonly<Core>,
) => () => void;

export function definePlugin<Core = FrostAgentCore>(
  activate: Plugin<Core>,
): Plugin<Core> {
  return activate;
}
