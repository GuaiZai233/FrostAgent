package onebot

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/url"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/adapter/onebot/content"
)

func isOneBotCard(kind string) bool {
	switch kind {
	case "share", "contact", "music", "json", "xml":
		return true
	default:
		return false
	}
}

// inboundCardText exposes only the display fields of known card structures.
// In particular, preview images, music audio, and other attachment sources are
// transport metadata, even when a card appears inside a reply.
func inboundCardText(seg content.MessageSegment) string {
	var fields []string
	switch seg.Type {
	case "share":
		fields = []string{cardField(seg.Data["title"]), cardField(seg.Data["content"]), cardLink(seg.Data["url"], seg.Data["image"])}
	case "contact":
		fields = []string{cardField(seg.Data["type"]), cardField(seg.Data["id"])}
	case "music":
		fields = []string{cardField(seg.Data["title"]), cardField(seg.Data["content"]), cardField(seg.Data["type"]), cardField(seg.Data["id"]), cardLink(seg.Data["url"], seg.Data["audio"], seg.Data["image"])}
	case "json":
		fields = arkCardFields(seg.Data["data"])
	case "xml":
		var card struct {
			XMLName   xml.Name `xml:"msg"`
			ServiceID string   `xml:"serviceID,attr"`
			Action    string   `xml:"action,attr"`
			URL       string   `xml:"url,attr"`
			Titles    []string `xml:"item>title"`
			Summaries []string `xml:"item>summary"`
		}
		if raw, ok := seg.Data["data"].(string); ok && xml.Unmarshal([]byte(raw), &card) == nil {
			for _, text := range append(card.Titles, card.Summaries...) {
				fields = append(fields, cardField(text))
			}
			fields = append(fields, cardField(card.ServiceID), cardField(card.Action), cardLink(card.URL))
		}
	}
	var display []string
	for _, field := range fields {
		if field != "" {
			display = append(display, field)
		}
	}
	if len(display) == 0 {
		return "[" + seg.Type + "] "
	}
	return "[" + seg.Type + ": " + strings.Join(display, " | ") + "] "
}

func arkCardFields(raw any) []string {
	card, ok := raw.(map[string]any)
	if !ok {
		encoded, ok := raw.(string)
		if !ok || json.Unmarshal([]byte(encoded), &card) != nil {
			return nil
		}
	}
	meta, _ := card["meta"].(map[string]any)
	for _, name := range []string{"news", "detail", "music", "contact"} {
		if detail, ok := meta[name].(map[string]any); ok {
			return []string{cardField(detail["title"]), cardField(detail["desc"]), cardField(detail["id"]), cardLink(detail["jumpUrl"], detail["preview"], detail["musicUrl"])}
		}
	}
	return []string{cardField(card["prompt"]), cardField(card["title"]), cardField(card["desc"])}
}

func cardField(value any) string {
	switch value := value.(type) {
	case string:
		value = strings.TrimSpace(value)
		if !strings.HasPrefix(strings.ToLower(value), "data:") && !strings.HasPrefix(strings.ToLower(value), "base64://") {
			return value
		}
	case float64, json.Number:
		return fmt.Sprint(value)
	}
	return ""
}

func cardLink(value any, attachmentSources ...any) string {
	text := cardField(value)
	for _, source := range attachmentSources {
		if text == cardField(source) {
			return ""
		}
	}
	link, err := url.Parse(text)
	if err != nil || link.Host == "" || (link.Scheme != "https" && link.Scheme != "http") {
		return ""
	}
	return text
}
