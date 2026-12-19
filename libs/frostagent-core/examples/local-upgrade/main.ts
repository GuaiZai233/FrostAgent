import { definePlugin } from 'frostagent_core';
import { echoTool } from '../demo';

export default definePlugin((core) => core.tool(echoTool(true)));
