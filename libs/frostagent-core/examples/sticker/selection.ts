import {
  utf8Prefix,
  type StickerCall,
  type StickerEntry,
} from 'frostagent_core';

const hint =
  '本次仅检索候选，未发送任何文字或贴纸。请结合描述选择 id：需要文字时，在下一批工具调用中先调用 send_message 发送 plain，紧接着调用 send_sticker(id)，将两者放在同一批；无需文字时，单独调用 send_sticker(id)。不要把 send_message 与仅检索的 send_sticker(query) 放在同一批。若 truncated 为 true，候选或描述、关键词已精简，可缩小 query 后单独重查。';
const maxCandidates = 20;
const maxBytes = 32768;

function compact(text: string, limit: number) {
  if (utf8Prefix(text, limit).end === text.length) return text;
  return text.slice(0, utf8Prefix(text, limit - 3).end) + '…';
}

// Match the previous encoding/json envelope including HTML escaping. Measure
// only the newly added candidate, not every prefix of the growing response.
function encode(value: unknown) {
  return JSON.stringify(value).replace(
    /[<>&\u2028\u2029]/g,
    (ch) => '\\u' + ch.charCodeAt(0).toString(16).padStart(4, '0'),
  );
}

function confirmation(matches: StickerEntry[], truncated: boolean) {
  const candidates: string[] = [];
  const suffix = `],"hint":${encode(hint)}`;
  let used = utf8Prefix(`{"candidates":[${suffix},"truncated":true}`).size;
  for (const entry of matches) {
    const description = compact(entry.description, 2048);
    const all = entry.keywords ?? [];
    const keywords = all.slice(0, 8).map((word) => compact(word, 128));
    if (
      description !== entry.description ||
      keywords.length !== all.length ||
      keywords.some((word, i) => word !== all[i])
    )
      truncated = true;
    const candidate = encode({
      id: entry.id,
      keywords: keywords.length ? keywords : null,
      description,
    });
    used += utf8Prefix(candidate).size + (candidates.length ? 1 : 0);
    if (used > maxBytes) {
      truncated = true;
      break;
    }
    candidates.push(candidate);
  }
  return `{"candidates":[${candidates.join(',')}${suffix}${truncated ? ',"truncated":true' : ''}}`;
}

export type Strategy = 'weighted' | 'newest';

export function search(
  call: Readonly<StickerCall>,
  query: string,
  confirm: boolean,
  strategy: Strategy,
) {
  let offset = 0;
  let total = 0;
  let selected = '';
  let truncated = false;
  const matches: StickerEntry[] = [];
  for (;;) {
    const page = call.read(offset);
    for (const entry of page.entries) {
      if (!entry.id || !Number.isSafeInteger(entry.weight) || entry.weight <= 0)
        continue;
      if (
        !entry.keywords?.some(
          (word) => word.includes(query) || query.includes(word),
        ) &&
        !entry.description.includes(query)
      )
        continue;
      if (confirm) {
        if (matches.length === maxCandidates) {
          if (strategy === 'weighted') return confirmation(matches, true);
          truncated = true;
          matches.shift();
        }
        matches.push(entry);
      } else {
        // Weighted reservoir sampling keeps only one ID across all pages.
        total += entry.weight;
        if (
          strategy === 'newest' ||
          !selected ||
          Math.random() * total < entry.weight
        )
          selected = entry.id;
      }
    }
    if (!page.more) break;
    offset += page.entries.length;
  }
  if (selected) return call.send(selected);
  if (!matches.length) return '{"error":"查无此词条"}';
  return confirmation(
    strategy === 'newest' ? matches.reverse() : matches,
    truncated,
  );
}
