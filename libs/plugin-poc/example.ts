import type { FrostAgentCore } from './frostagent_core';

export function activate(core: FrostAgentCore) {
  return core.tool('echo', async ({ text }, call) => call.echo(text));
}
