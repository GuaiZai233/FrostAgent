/** Only metadata for Host-approved library entries. No image bytes or paths. */
export interface StickerEntry {
  id: string;
  weight: number;
  keywords: string[] | null;
  description: string;
}

export interface CollectionPolicy {
  /** Add weight on a content hash collision, including concurrent insertion. */
  increment: boolean;
  /** Enqueue a newly stored image for Host vision processing. */
  summarize: boolean;
}

export interface LargeStickerEntry {
  /** null if the escaped ID cannot fit in a page or confirmation. */
  id: string | null;
  weight: number;
  /** Number of complete keywords, not the number of parts. */
  keywords: number;
}

export interface StickerCall {
  read(offset: number): {
    entries: StickerEntry[];
    more: boolean;
    large?: LargeStickerEntry;
  };
  /** Read a large entry in order, from part zero. A continued last keyword
   * resumes at keywords[0] in the next part; text only contains description. */
  readPart(
    offset: number,
    part: number,
  ): { text: string; keywords: string[]; more: boolean; continued: boolean };
  /** Prepare one library image for the current session. An offset from this
   * call's read snapshot can stand in for an oversized ID. Not a receipt. */
  send(id: string | null, offset?: number): string;
  /** Only the current trusted observation can be resolved by the Host. */
  collect(messageID: string, index: number, policy: CollectionPolicy): void;
}

export interface StickerInput {
  args: string;
  activity: string;
  confirm: boolean;
}

export interface StickerTool {
  name: 'send_sticker' | 'steal_sticker';
  description: string;
  parameters: Record<string, unknown>;
  run(
    input: Readonly<StickerInput>,
    call: Readonly<StickerCall>,
  ): string | { error: string };
}

/** Activity is per instance. The Host carries only this run's retry state. */
export interface StickerEvent {
  event:
    | 'bot_turns'
    | 'all_messages'
    | 'ack'
    | 'prepare'
    | 'reply'
    | 'batch'
    | 'pair'
    | 'delivery'
    | 'silence';
  activity: string;
  mode: string;
  sticker: boolean;
  attempts: number;
  enforcing: boolean;
  marker: boolean;
  silent: boolean;
  willSend: boolean;
  conflict: boolean;
  tool: string;
  next: string;
}

export interface StickerIntent {
  prompt?: string;
  enforcement?: string;
  attempts?: number;
  enforcing?: boolean;
  retry?: boolean;
  reply?: string;
  pair?: boolean;
  block?: string;
}

export interface StickerRegistration {
  tools: StickerTool[];
  guidance: string;
  /** Request processing of pending, uploaded and manually retried images. */
  resumeSummaries: boolean;
  policy(event: Readonly<StickerEvent>): StickerIntent;
  observe(sample: number): CollectionPolicy & { collect: boolean };
  collected(
    receipt: Readonly<{ id: string; message_id: string; duplicate: boolean }>,
  ): {
    success: boolean;
    sticker_id: string;
    message_id: string;
    duplicate: boolean;
    message: string;
  };
}

/** Sticker example adapter, not a Core runtime service. */
export interface StickerCore {
  /** Tools, guidance and event subscriptions retire as one Cordis effect. */
  register(registration: StickerRegistration): () => void;
}
