import type { StickerEvent, StickerIntent } from 'frostagent_core';

function wrap(text: string) {
  return `<frostagent_runtime_guidance>\n${text}\n</frostagent_runtime_guidance>`;
}
const enforcement = wrap(
  '你仍未发送表情。如果你认为对话场景实在无法发送/挑选不到适宜的表情，请调用 ignore_enforce_sticker 工具以放宽约束。此内部动作请仅输出 <ignore_enforce_sticker />。',
);
const forgiveness = wrap(
  '你认为对话场景实在无法发送表情。你的行为被宽容，请寻找适宜的时机，不要过度依赖宽容。',
);
const overdue = wrap(
  '表情包额度已到期，请先发送表情包或输出 <ignore_enforce_sticker /> 请求宽容。',
);

export function level(raw: string) {
  return /^\+?0*(?:[1-9]|10)$/.test(raw) ? Number(raw) : 0;
}

// One closure per activation. Never keep per-run retries or message content
// here: concurrent conversations only share the instance's quota and grace.
export function activityPolicy() {
  let interval = 0;
  let mode = '';
  let remaining = 0;
  let grace = 0;
  return (input: Readonly<StickerEvent>): StickerIntent => {
    const activity = level(input.activity);
    const period = activity ? (11 - activity) * 5 : 0;
    const unit = input.mode === 'all_messages' ? 'all_messages' : 'bot_turns';
    if (period !== interval || unit !== mode) {
      mode = unit;
      remaining = interval = period;
      grace = 0;
    }
    const due = interval > 0 && remaining === 0 && grace === 0;
    let { attempts, enforcing } = input;
    if (grace || remaining === interval) {
      attempts = 0;
      enforcing = false;
    }
    switch (input.event) {
      case 'bot_turns':
      case 'all_messages':
        if (mode === input.event && remaining) remaining--;
        return {};
      case 'ack':
        if (input.sticker) {
          remaining = interval;
          grace = 0;
        } else if (grace) grace--;
        return {};
      case 'prepare': {
        if (!interval) return { attempts, enforcing, pair: false };
        if (due) enforcing = true;
        const label =
          mode === 'all_messages' ? '条传入消息' : '个 Bot 对话轮次';
        const prompt = grace
          ? wrap(`表情包发送约束已放宽，还剩 ${grace} 轮回复。`)
          : wrap(
              `你的表情包发送积极性被设定，FrostAgent 强制你在还剩 ${remaining} ${label}之内发送一个表情。`,
            );
        return {
          attempts,
          enforcing,
          prompt,
          // Keep the pair indivisible if this registration retires while the
          // model is responding. The snapshot never authorizes a delivery.
          pair: due,
          enforcement: enforcing ? enforcement : '',
        };
      }
      case 'pair':
        return {
          pair:
            due &&
            input.tool === 'send_message' &&
            input.next === 'send_sticker',
        };
      case 'delivery':
        return due && !input.sticker ? { block: overdue } : {};
      case 'silence':
        return enforcing ? { block: enforcement } : {};
      case 'reply':
        if (
          input.sticker ||
          (input.silent && !enforcing) ||
          (!enforcing && !(due && (input.willSend || input.marker)))
        )
          return { attempts, enforcing };
        break;
      case 'batch':
        if (!enforcing && (input.conflict || !due))
          return { attempts, enforcing };
        break;
      default:
        throw Error();
    }
    if ((input.event === 'reply' && input.marker) || ++attempts >= 3) {
      grace = 2;
      return { retry: true, reply: forgiveness, attempts: 0, enforcing: false };
    }
    return { retry: true, attempts, enforcing: true };
  };
}
