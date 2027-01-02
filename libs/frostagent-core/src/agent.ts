import type { ExtensionCore } from './extension';

export interface ScheduledQuery {
  ID: string;
  Type?: string;
  Function: { Name: string; Arguments: string };
}

interface AgentStep<State> {
  tools: Record<string, unknown>[];
  warning: string;
  continuation?: { state: State; results: string[] };
}

export interface ScheduledStep<State> extends AgentStep<State> {
  instruction: string;
  localTime: string;
  timezone: string;
}

export interface DialogueStep<State> extends AgentStep<State> {
  sessionId: string;
  platform: string;
  actorId: string;
  text: string;
}

export type ScheduledAction<State> =
  | { output: string }
  | { silent: true }
  | { query: ScheduledQuery[]; state: State };

export type DialogueAction<State> = ScheduledAction<State>;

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

/** The Host supplies real identity only under a separate agent.dialogue grant.
 * Continuations belong to this turn; there is no inherited conversation history. */
export function provideDialogueAgent<State>(
  core: Readonly<ExtensionCore>,
  step: (input: DialogueStep<State>) => DialogueAction<State>,
) {
  core.capability('agent.dialogue');
  return core.service('agent', {
    dialogue(input) {
      return step(input as DialogueStep<State>);
    },
  });
}
