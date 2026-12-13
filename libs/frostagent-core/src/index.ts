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

export type Plugin = (core: Readonly<FrostAgentCore>) => () => void;

export function definePlugin(activate: Plugin): Plugin {
  return activate;
}
