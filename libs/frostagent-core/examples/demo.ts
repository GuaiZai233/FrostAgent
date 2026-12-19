import { utf8Prefix, type Tool } from 'frostagent_core';

// JSON.parse collapses duplicate names. Match one string member before decoding
// its escapes and checking the actual key and UTF-8 length.
const oneStringMember =
  /^\s*\{\s*"(?:[^"\\]|\\.)*"\s*:\s*"(?:[^"\\]|\\.)*"\s*\}\s*$/;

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
      if (!oneStringMember.test(args)) throw Error();
      const { text } = JSON.parse(args);
      if (
        typeof text !== 'string' ||
        utf8Prefix(text, limit).end !== text.length
      )
        throw Error();
      if (!count) return call.invoke('demo.echo', text);
      // Validate before the only Bridge call; the counter is persistent.
      const value = call.invoke('demo.count', '');
      if (!/^[1-9][0-9]*$/.test(value)) throw Error();
      return `${text} #${value}`;
    },
  };
}
