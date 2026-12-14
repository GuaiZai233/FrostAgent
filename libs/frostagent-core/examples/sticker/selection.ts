import {
  utf8Prefix,
  type LargeStickerEntry,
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

type Match = Omit<StickerEntry, 'id'> & { id: string | null };

function confirmation(matches: Match[], truncated: boolean) {
  const candidates: string[] = [];
  const suffix = `],"hint":${encode(hint)}`;
  let used = utf8Prefix(`{"candidates":[${suffix},"truncated":true}`).size;
  for (const entry of matches) {
    // A reference-only ID would overflow the native confirmation envelope.
    // Stop at its actual position, after applying the selected ordering.
    if (entry.id === null) {
      truncated = true;
      break;
    }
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

// Search the full field across UTF-8 chunks, never across field boundaries.
// One extra code unit/keyword lets confirmation apply its normal byte budget
// and truncation flag without retaining an arbitrarily large original entry.
function matchLarge(
  call: Readonly<StickerCall>,
  offset: number,
  large: LargeStickerEntry,
  query: string,
) {
  let description = '';
  const keywords: string[] = [];
  let count = 0;
  let tail = '';
  let keyword = '';
  let matched = false;
  let continued = false;
  for (let part = 0; ; part++) {
    const chunk = call.readPart(offset, part);
    if (continued && !chunk.keywords.length) throw Error();
    if (chunk.text) {
      if (count || continued) throw Error();
      description += chunk.text.slice(0, 2049 - description.length);
      if (!matched) {
        const text = tail + chunk.text;
        matched = text.includes(query);
        tail = text.slice(-query.length);
      }
    }
    for (let i = 0; i < chunk.keywords.length; i++) {
      const fragment = chunk.keywords[i];
      const last = i === chunk.keywords.length - 1 && chunk.continued;
      if (count < 9) keyword += fragment.slice(0, 129 - keyword.length);
      if (!matched) {
        const word = continued ? tail + fragment : fragment;
        // Only a complete keyword may be a substring of the query. A word
        // longer than query cannot match in that direction.
        matched = word.includes(query) || (!last && query.includes(word));
        if (last) tail = word.slice(-query.length);
      }
      continued = last;
      if (!continued) {
        if (count < 9) keywords.push(keyword);
        keyword = '';
        count++;
      }
    }
    if (!chunk.more) break;
  }
  if (count !== large.keywords) throw Error();
  if (matched)
    return { id: large.id, weight: large.weight, description, keywords };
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
  let selected: { id: string | null; offset: number } | undefined;
  let truncated = false;
  const matches: Match[] = [];
  for (;;) {
    const page = call.read(offset);
    const largeMatch =
      page.large && matchLarge(call, offset, page.large, query);
    const entries = largeMatch ? [largeMatch] : page.entries;
    for (let i = 0; i < entries.length; i++) {
      const entry = entries[i];
      if (
        (!entry.id && !(largeMatch && entry.id === null)) ||
        !Number.isSafeInteger(entry.weight) ||
        entry.weight <= 0
      )
        continue;
      if (
        !largeMatch &&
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
          selected = { id: entry.id, offset: offset + i };
      }
    }
    if (!page.more) break;
    offset += page.large ? 1 : page.entries.length;
  }
  if (selected) return call.send(selected.id, selected.offset);
  if (!matches.length) return '{"error":"查无此词条"}';
  return confirmation(
    strategy === 'newest' ? matches.reverse() : matches,
    truncated,
  );
}
