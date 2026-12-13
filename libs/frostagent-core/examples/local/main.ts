import { definePlugin } from 'frostagent_core';

export default definePlugin((core) =>
  core.tool('echo', async ({ text }, call) => call.echo(text)),
);
