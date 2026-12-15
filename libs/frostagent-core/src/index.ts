/** Request-local capabilities. Host authorization is checked at commit time. */
export interface ToolCall {
  echo(text: string): Promise<string>;
  /** Increment the instance's plugin counter and return its decimal value. */
  count(): Promise<string>;
}

export type Tool = (
  input: Readonly<{ text: string }>,
  call: Readonly<ToolCall>,
) => Promise<string>;

export interface FrostAgentCore {
  /** Return the registration's disposer to the runtime. */
  tool(name: 'echo', run: Tool): () => void;
}

export type * from './stickers';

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
