package onebot

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/url"
	"regexp"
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
		fields = withoutCardSources([]string{
			cardField(seg.Data["title"]), cardField(seg.Data["content"]),
		}, cardLink(seg.Data["url"]), seg.Data["image"])
	case "contact":
		fields = []string{cardField(seg.Data["type"]), cardField(seg.Data["id"])}
	case "music":
		fields = withoutCardSources([]string{
			cardField(seg.Data["title"]), cardField(seg.Data["content"]),
			cardField(seg.Data["type"]), cardField(seg.Data["id"]),
		}, cardLink(seg.Data["url"]), seg.Data["audio"], seg.Data["image"])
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
	sources := []any{card["preview"], card["musicUrl"], card["image"], card["audio"]}
	meta, _ := card["meta"].(map[string]any)
	for _, name := range []string{"news", "detail", "music", "contact"} {
		if detail, ok := meta[name].(map[string]any); ok {
			sources = append(sources, detail["preview"], detail["musicUrl"], detail["image"], detail["audio"])
			return withoutCardSources([]string{
				cardField(detail["title"]), cardField(detail["desc"]), cardField(detail["id"]),
			}, cardLink(detail["jumpUrl"]), sources...)
		}
	}
	return withoutCardSources([]string{cardField(card["prompt"]), cardField(card["title"]), cardField(card["desc"])}, "", sources...)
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

func cardLink(value any) string {
	text := cardField(value)
	if parseCardLink(text) == nil {
		return ""
	}
	return text
}

const (
	cardURLProsePunctuation = "，。！？；：、（）【】《》「」『』“”‘’…"
	cardURLChars            = `[^\s\p{Z}<>"\x60` + cardURLProsePunctuation + `]`
)

var (
	cardURLInText    = regexp.MustCompile(`(?i)\bhttps?://` + cardURLChars + `+`)
	cardURLRemainder = regexp.MustCompile(`^` + cardURLChars + `*`)
)

func withoutCardSources(fields []string, link string, sources ...any) []string {
	sourceKeys := make(map[string]struct{}, len(sources))
	var sourceSuffixes []string
	for _, value := range sources {
		source := cardField(value)
		if source == "" {
			continue
		}
		sourceKeys[cardSourceKey(source)] = struct{}{}
		// A known path or query may itself contain prose punctuation.
		base, _, _ := strings.Cut(source, "#")
		if i := strings.IndexAny(base, cardURLProsePunctuation); i >= 0 {
			sourceSuffixes = append(sourceSuffixes, base[i:])
		}
	}
	if len(sourceKeys) > 0 {
		for i, field := range fields {
			// Match whole fields literally, including non-HTTP sources. Parse URLs
			// only after finding text boundaries so fragments cannot absorb prose.
			if _, matches := sourceKeys[field]; matches {
				fields[i] = ""
				continue
			}
			fields[i] = stripCardSourceURLs(field, sourceKeys, sourceSuffixes)
		}
	}
	// An explicit link can contain punctuation as part of its path or query.
	if _, matches := sourceKeys[cardSourceKey(link)]; link != "" && !matches {
		fields = append(fields, link)
	}
	return fields
}

func stripCardSourceURLs(field string, sourceKeys map[string]struct{}, sourceSuffixes []string) string {
	matchLength := func(candidate string) int {
		if _, matches := sourceKeys[cardSourceKey(candidate)]; matches {
			return len(candidate)
		}
		trimmed := strings.TrimRight(candidate, ".,;!?)]}'")
		if trimmed != candidate {
			if _, matches := sourceKeys[cardSourceKey(trimmed)]; matches {
				return len(trimmed)
			}
		}
		return 0
	}
	var out strings.Builder
	last := 0
	for _, span := range cardURLInText.FindAllStringIndex(field, -1) {
		start, end := span[0], span[1]
		if start < last {
			continue
		}
		length := matchLength(field[start:end])
		for _, suffix := range sourceSuffixes {
			if !strings.HasPrefix(field[end:], suffix) || strings.Contains(field[start:end], "#") {
				continue
			}
			// Include any fragment or extra query parameters before comparing.
			limit := end + len(suffix)
			limit += len(cardURLRemainder.FindString(field[limit:]))
			length = max(length, matchLength(field[start:limit]))
		}
		if length > 0 {
			out.WriteString(field[last:start])
			last = start + length
		}
	}
	if last == 0 {
		return field
	}
	out.WriteString(field[last:])
	return strings.TrimSpace(out.String())
}

func cardSourceKey(text string) string {
	link := parseCardLink(text)
	if link == nil {
		return text
	}
	authority := strings.ToLower(link.Host)
	port := link.Port()
	if (link.Scheme == "https" && port == "443") || (link.Scheme == "http" && port == "80") {
		authority = strings.TrimSuffix(authority, ":"+port)
	}
	if link.User != nil {
		authority = link.User.String() + "@" + authority
	}
	// Fragments are client-side. Keep the path and query, including any signature.
	return link.Scheme + "://" + authority + link.RequestURI()
}

func parseCardLink(text string) *url.URL {
	link, err := url.Parse(text)
	if err != nil || link.Host == "" || (link.Scheme != "https" && link.Scheme != "http") {
		return nil
	}
	return link
}
