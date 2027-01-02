import type { ExtensionCore } from './extension';

export interface ScheduledQuery {
  ID: string;
  Type?: string;
  Function: { Name: string; Arguments: string };
}

export interface ScheduledStep<State> {
  instruction: string;
  localTime: string;
  timezone: string;
  tools: Record<string, unknown>[];
  warning: string;
  continuation?: { state: State; results: string[] };
}

export type ScheduledAction<State> =
  | { output: string }
  | { silent: true }
  | { query: ScheduledQuery[]; state: State };

/** State is private to this invocation and round-trips as bounded JSON. The
 * scheduler supplies reviewed results in query order, or ends the task. */
export function provideScheduledAgent<State>(
  core: Readonly<ExtensionCore>,
  step: (input: ScheduledStep<State>) => ScheduledAction<State>,
) {
  core.capability('agent.query');
  return core.service('agent', {
    scheduled(input) {
      return step(input as ScheduledStep<State>);
    },
  });
}
