import { defineExtension } from '../../src/extension';

interface EventTrace {
  text: string;
  trace: string[];
  halt?: boolean;
}

function record(value: unknown): Record<string, unknown> {
  if (value === null || typeof value !== 'object' || Array.isArray(value))
    throw Error();
  return value as Record<string, unknown>;
}

function traceEvent(value: unknown): EventTrace {
  const input = record(value);
  if (
    typeof input.text !== 'string' ||
    !Array.isArray(input.trace) ||
    input.trace.some((entry) => typeof entry !== 'string') ||
    (input.halt !== undefined && typeof input.halt !== 'boolean')
  )
    throw Error();
  return {
    text: input.text,
    trace: [...(input.trace as string[])],
    halt: input.halt === true,
  };
}

function parseObject(args: string): Record<string, unknown> {
  const value: unknown = JSON.parse(args);
  return record(value);
}

/** Controlled provider fixture: two public services, one middleware. */
export const provider = defineExtension((core) => {
  const balance = core.service('balance', {
    configured() {
      return true;
    },
    query() {
      return '{"balance":777}';
    },
  });
  const textkit = core.service('textkit', {
    transform(input) {
      const value = record(input);
      if (typeof value.text !== 'string') throw Error();
      return `[${value.text}]`;
    },
    sum(input) {
      const value = record(input);
      if (
        typeof value.left !== 'number' ||
        typeof value.right !== 'number' ||
        !Number.isFinite(value.left) ||
        !Number.isFinite(value.right)
      )
        throw Error();
      return value.left + value.right;
    },
  });
  const middleware = core.on(
    'fixture/waterfall',
    async (value, next) => {
      if (!next) throw Error();
      const event = traceEvent(value);
      const forwarded: EventTrace = {
        text: `${event.text}|provider`,
        trace: [...event.trace, 'provider-pre'],
      };
      if (event.halt) forwarded.halt = true;
      const result = traceEvent(await next(forwarded));
      return {
        text: `${result.text}|provider-post`,
        trace: [...result.trace, 'provider-post'],
      };
    },
    { middleware: true },
  );
  return () => {
    balance();
    textkit();
    middleware();
  };
});

/** Controlled consumer fixture: required services, events, capabilities, tools. */
export const consumer = defineExtension((core) => {
  const balance = core.require('balance');
  const textkit = core.require('textkit');
  const notes = core.capability('fixture.notes');

  const middleware = core.on(
    'fixture/waterfall',
    async (value, next) => {
      const event = traceEvent(value);
      const trace = [...event.trace, 'consumer-pre'];
      if (event.halt) {
        return {
          text: `${event.text}|halted`,
          trace: [...trace, 'consumer-halt'],
        };
      }
      if (!next) throw Error();
      const result = traceEvent(
        await next({
          text: `${event.text}|consumer`,
          trace,
        }),
      );
      return {
        text: `${result.text}|consumer-post`,
        trace: [...result.trace, 'consumer-post'],
      };
    },
    { middleware: true },
  );

  const observed = core.on('fixture/stored', (value) => {
    const event = traceEvent(value);
    return { observed: event.text, by: 'consumer-ts' };
  });

  const query = core.tool({
    name: 'fixture_query',
    description: 'Return the required balance query result.',
    parameters: {
      type: 'object',
      properties: {},
      additionalProperties: false,
    },
    run() {
      const value = balance.call('query', null);
      if (typeof value !== 'string') throw Error();
      return value;
    },
  });

  const transform = core.tool({
    name: 'fixture_transform',
    description: 'Transform text through the required textkit service.',
    parameters: {
      type: 'object',
      properties: { text: { type: 'string' } },
      required: ['text'],
      additionalProperties: false,
    },
    run({ args }) {
      const input = parseObject(args);
      if (typeof input.text !== 'string') throw Error();
      const value = textkit.call('transform', { text: input.text });
      if (typeof value !== 'string') throw Error();
      return value;
    },
  });

  const note = core.tool({
    name: 'fixture_note',
    description: 'Append one note through the authorized host capability.',
    parameters: {
      type: 'object',
      properties: { note: { type: 'string' } },
      required: ['note'],
      additionalProperties: false,
    },
    run({ args }) {
      const input = parseObject(args);
      if (typeof input.note !== 'string') throw Error();
      return JSON.stringify(notes.call('append', { note: input.note }));
    },
  });

  return () => {
    middleware();
    observed();
    query();
    transform();
    note();
  };
});
