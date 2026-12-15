// The example sees this interface, not Cordis, the transport, or host identity.
export interface FrostAgentCore {
  tool(name: 'echo', run: Tool): () => void;
}

export type Tool = (
  input: Readonly<{ text: string }>,
  call: Readonly<{ echo(text: string): Promise<string> }>,
) => Promise<string>;
