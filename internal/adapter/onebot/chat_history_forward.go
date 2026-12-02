package onebot

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// Only include text supplied in an outbound node. Referenced messages remain
// IDs; never load another conversation to render the archive.
func historyForwardText(raw json.RawMessage) string {
	var nodes []struct {
		Data struct {
			ID      json.RawMessage `json:"id"`
			Content json.RawMessage `json:"content"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &nodes) != nil {
		return "[forward]"
	}
	var text strings.Builder
	for _, node := range nodes {
		text.WriteString("[forward]")
		if id := historyRawID(node.Data.ID); id != "" {
			text.WriteString("[转发消息 " + id + "]")
		} else {
			content, _ := historyMessageText(node.Data.Content)
			text.WriteString(content)
		}
	}
	return text.String()
}

// maxHistoryForwardText bounds the expansion of one inbound forward. The
// archive never calls the platform to resolve a forward that only carries an
// ID: it must not do I/O on the receive path, so such forwards stay "[forward]".
const maxHistoryForwardText = 4096

// historyInlineForwardText renders nodes the platform already embedded in the
// segment itself. Each node is decoded on its own so a reference-only node
// leaves a placeholder instead of discarding its readable siblings, and
// rendering stops once the byte budget is reached.
func historyInlineForwardText(content any) string {
	if content == nil {
		return ""
	}
	raw, err := json.Marshal(content)
	if err != nil || len(raw) > maxQQForwardResponse {
		return ""
	}
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return ""
	}
	var text strings.Builder
	for _, entry := range entries {
		if text.Len() > maxHistoryForwardText {
			break
		}
		single, _ := json.Marshal([]json.RawMessage{entry})
		records, err := decodeQQForwardRecords(single)
		if err != nil || len(records) != 1 {
			text.WriteString("\n[转发消息]")
			continue
		}
		record := records[0]
		line, _ := historyMessageText(record.content)
		name := record.name
		if name == "" {
			name = record.senderID
		}
		text.WriteString("\n" + name + ": " + line)
	}
	return clipHistoryForward(text.String())
}

const historyForwardMarker = "\n…"

// clipHistoryForward keeps a readable prefix of an over-long expansion and
// reserves room for the marker, so the result never exceeds the byte budget and
// never splits a UTF-8 character.
func clipHistoryForward(text string) string {
	if len(text) <= maxHistoryForwardText {
		return text
	}
	cut := maxHistoryForwardText - len(historyForwardMarker)
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + historyForwardMarker
}
