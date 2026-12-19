import { utf8Prefix, type Tool } from 'frostagent_core';

export function echoTool(count = false): Tool {
  const limit = count ? 4078 : 4096;
  return {
    name: 'echo',
    description: count
      ? "Increment this instance's demo counter and return the supplied text (up to 4078 UTF-8 bytes) with the new count."
      : 'Return the supplied text as data (up to 4096 UTF-8 bytes).',
    parameters: {
      type: 'object',
      properties: { text: { type: 'string', maxLength: limit } },
      required: ['text'],
      additionalProperties: false,
    },
    run({ args }, call) {
      const input = JSON.parse(args);
      if (
        !input ||
        typeof input !== 'object' ||
        Array.isArray(input) ||
        typeof input.text !== 'string' ||
        Object.keys(input).length !== 1 ||
        utf8Prefix(input.text, limit).end !== input.text.length
      )
        throw Error();
      if (!count) return call.invoke('demo.echo', input.text);
      // Validate before the only Bridge call; the counter is persistent.
      const value = call.invoke('demo.count', '');
      if (!/^[1-9][0-9]*$/.test(value)) throw Error();
      return `${input.text} #${value}`;
    },
  };
}
