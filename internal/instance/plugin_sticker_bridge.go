//go:build plugins

package instance

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/admincmd"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// A call owns its view, approval checks and staged intent. No bridge closure,
// platform target, file path or model-supplied URL is shared between calls.
type stickerCall struct {
	*stickerHost
	handle  toolruntime.Handle
	run     llm.RunContext
	name    string
	args    string
	entries []stickerMetadata
	offset  int
	cursor  *stickerCursor
	sent    bool
	collect *collectionRequest
}

type stickerMetadata struct {
	ID          string   `json:"id"`
	Weight      int      `json:"weight"`
	Description string   `json:"description"`
	Keywords    []string `json:"keywords"`
}

type collectionRequest struct {
	MessageID string `json:"message_id"`
	Index     int    `json:"sticker_index"`
	Increment bool   `json:"increment"`
	Summarize bool   `json:"summarize"`
}

func (h *stickerHost) execute(ctx context.Context, input core.ToolCall) (core.ToolExecutionResult, error) {
	var empty core.ToolExecutionResult
	c := stickerCall{stickerHost: h, name: input.Function.Name, args: input.Function.Arguments}
	switch c.name {
	case "send_sticker":
		c.handle = h.send
	case "steal_sticker":
		c.handle = h.steal
	default:
		return empty, pluginpoc.ErrDenied
	}
	if c.handle.CheckPluginCall(ctx) != nil {
		return empty, pluginpoc.ErrDenied
	}
	var ok bool
	if c.run, ok = h.resolve(ctx); !ok {
		return empty, pluginpoc.ErrDenied
	}
	if c.name == "steal_sticker" && !admincmd.IsAdmin(c.run.ActorUserID, h.runtime.Scope) {
		return empty, errors.New("steal_sticker 仅允许 ADMIN_QQ_IDS 中配置的管理员使用")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(h.life, cancel)
	defer stop()
	get := h.runtime.Scope.Getenv
	out, err := h.call(ctx, "invoke", map[string]any{
		"name": c.name, "args": input.Function.Arguments,
		"activity": get(sticker.ActivityEnvKey), "confirm": sticker.ConfirmEnabled(get(sticker.ConfirmEnvKey)),
	}, c.bridge)
	if err != nil {
		return empty, err
	}
	if c.handle.CheckPluginCall(ctx) != nil {
		return empty, pluginpoc.ErrDenied
	}
	if msg, failed := strings.CutPrefix(out, "error:"); failed {
		return empty, errors.New(msg)
	}
	if c.collect != nil {
		if out != "" {
			return empty, pluginpoc.ErrInvalid
		}
		out, err = c.collectObserved(ctx)
	}
	return core.ToolExecutionResult{Content: out}, err
}

func (c *stickerCall) bridge(ctx context.Context, method, raw string) (string, error) {
	if c.sent || c.collect != nil || c.handle.CheckPluginCall(ctx) != nil {
		return "", pluginpoc.ErrDenied
	}
	if c.name == "steal_sticker" && method == "stickers.collect" {
		var req collectionRequest
		if json.Unmarshal([]byte(raw), &req, json.RejectUnknownMembers(true)) != nil || req.Index < 0 {
			return "", pluginpoc.ErrInvalid
		}
		c.collect = &req
		return "", nil
	}
	if c.name != "send_sticker" || sticker.ActivityLevel(c.runtime.Scope.Getenv(sticker.ActivityEnvKey)) == 0 {
		return "", pluginpoc.ErrDenied
	}
	switch method {
	case "stickers.read":
		return c.read(raw)
	case "messages.send":
		id, err := c.selectedID(raw)
		if err != nil {
			return "", err
		}
		c.sent = true
		return c.stage(ctx, id)
	default:
		return "", pluginpoc.ErrDenied
	}
}

// Offset references address only fully read entries in this call's approved
// snapshot. stage still resolves the original ID and rechecks the live entry.
func (c *stickerCall) selectedID(raw string) (string, error) {
	var req struct {
		ID       *string `json:"id"`
		Offset   *int    `json:"offset"`
		Argument *bool   `json:"argument"`
	}
	if json.Unmarshal([]byte(raw), &req, json.RejectUnknownMembers(true)) != nil {
		return "", pluginpoc.ErrInvalid
	}
	if req.Argument != nil {
		// Long explicit IDs cannot cross the 4 KiB Bridge. Resolve the current
		// tool input, never an offset or candidate from an earlier invocation.
		var input struct {
			ID    string `json:"id"`
			Query string `json:"query"`
		}
		if !*req.Argument || req.ID != nil || req.Offset != nil || json.Unmarshal([]byte(c.args), &input) != nil {
			return "", pluginpoc.ErrInvalid
		}
		// Match the SDK's String.trim exactly, including the BOM but not NEL.
		id := strings.TrimFunc(input.ID, func(r rune) bool {
			return r == '\ufeff' || (r != '\u0085' && unicode.IsSpace(r))
		})
		if id == "" {
			return "", pluginpoc.ErrInvalid
		}
		return id, nil
	}
	if req.ID != nil && *req.ID != "" && req.Offset == nil {
		return *req.ID, nil
	}
	if req.ID == nil && req.Offset != nil && *req.Offset >= 0 && *req.Offset < c.offset {
		return c.entries[*req.Offset].ID, nil
	}
	return "", pluginpoc.ErrInvalid
}

func usableSticker(e sticker.Entry) bool {
	return e.Status == sticker.StatusReady && !e.SuspectedInappropriate && e.Weight > 0
}

const (
	stickerPageBytes = 96 << 10
	// A single byte can expand to six JSON bytes. Reserve space for the
	// envelope and cut only at rune boundaries, before allocating the JSON.
	stickerPartBytes = stickerPageBytes/6 - 128
)

// A large entry occupies exactly one library position. Its fields stream in
// order, so the plugin can search the full text without retaining it all.
type stickerCursor struct {
	part int
	word int // -1 for description, then zero-based keyword index
	pos  int // UTF-8 byte offset in the current field
}

func stickerPageJSON(v any) (string, error) {
	// Escape here rather than letting the outer Bridge envelope expand HTML
	// and line separators after we have checked the page's size.
	data, err := json.Marshal(v, jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true))
	if err != nil {
		return "", pluginpoc.ErrInvalid
	}
	if len(data) > stickerPageBytes {
		return "", pluginpoc.ErrQuota
	}
	return string(data), nil
}

func (c *stickerCall) read(raw string) (string, error) {
	var req struct {
		Offset *int `json:"offset"`
		Part   *int `json:"part"`
	}
	if json.Unmarshal([]byte(raw), &req, json.RejectUnknownMembers(true)) != nil || req.Offset == nil || *req.Offset != c.offset {
		return "", pluginpoc.ErrInvalid
	}
	if c.cursor != nil || req.Part != nil {
		if c.cursor == nil || req.Part == nil || *req.Part != c.cursor.part {
			return "", pluginpoc.ErrInvalid
		}
		return c.readPart()
	}
	if c.entries == nil {
		entries := c.runtime.assembly.services.stickers.store.List()
		c.entries = make([]stickerMetadata, 0, len(entries))
		for _, e := range entries {
			if usableSticker(e) {
				c.entries = append(c.entries, stickerMetadata{e.ID, e.Weight, e.Description, e.Keywords})
			}
		}
	} else if c.offset == len(c.entries) {
		return "", pluginpoc.ErrInvalid
	}

	// Bound even the first marshal attempt: legacy descriptions and keyword
	// lists have no size limit. Count separators so empty words cost space too.
	end, left := c.offset, stickerPageBytes
	for ; end < min(c.offset+32, len(c.entries)); end++ {
		e := c.entries[end]
		left -= len(e.ID) + len(e.Description)
		for _, word := range e.Keywords {
			left -= len(word) + 3
			if left < 0 {
				break
			}
		}
		if left < 0 {
			break
		}
	}
	for end > c.offset || len(c.entries) == 0 {
		data, err := stickerPageJSON(map[string]any{"entries": c.entries[c.offset:end], "more": end < len(c.entries)})
		if err == nil {
			c.offset = end
			return data, nil
		}
		if err != pluginpoc.ErrQuota || end == c.offset {
			return "", err
		}
		end = c.offset + (end-c.offset)/2
	}
	e := c.entries[c.offset]
	c.cursor = &stickerCursor{word: -1}
	header := func(id any) (string, error) {
		return stickerPageJSON(map[string]any{
			"entries": []stickerMetadata{}, "more": c.offset+1 < len(c.entries),
			"large": map[string]any{"id": id, "weight": e.Weight, "keywords": len(e.Keywords)},
		})
	}
	if len(e.ID) <= stickerPageBytes {
		if page, err := header(e.ID); err != pluginpoc.ErrQuota {
			return page, err
		}
	}
	// The escaped ID alone exceeds even the confirmation budget. Keep its
	// position in the search stream without forcing the ID through the VM.
	return header(nil)
}

func (c *stickerCall) readPart() (string, error) {
	e, cur := c.entries[c.offset], c.cursor
	var text string
	var words []string
	left := stickerPartBytes
	for cur.word < len(e.Keywords) && left >= utf8.UTFMax+3 {
		field := e.Description
		if cur.word >= 0 {
			field = e.Keywords[cur.word]
			left -= 3 // quotes and separator
		}
		end := min(cur.pos+left, len(field))
		for end > cur.pos && end < len(field) && !utf8.RuneStart(field[end]) {
			end--
		}
		if end == cur.pos && end < len(field) {
			return "", pluginpoc.ErrInvalid // malformed UTF-8 cannot make progress
		}
		if cur.word < 0 {
			text = field[cur.pos:end]
		} else {
			words = append(words, field[cur.pos:end])
		}
		left -= end - cur.pos
		if end < len(field) {
			cur.pos = end
			break
		}
		cur.word++
		cur.pos = 0
	}
	more := cur.word < len(e.Keywords)
	cur.part++
	if !more {
		c.offset++
		c.cursor = nil
	}
	return stickerPageJSON(map[string]any{
		"text": text, "keywords": words, "more": more, "continued": cur.word >= 0 && cur.pos > 0,
	})
}

func (c *stickerCall) stage(ctx context.Context, id string) (string, error) {
	store := c.runtime.assembly.services.stickers.store
	e, ok := store.Get(id)
	if !ok || !usableSticker(e) {
		return `{"error":"指定表情包不存在或不可用"}`, nil
	}
	if !filepath.IsLocal(e.FileName) || filepath.Base(e.FileName) != e.FileName || strings.ContainsAny(e.FileName, `/\\`) {
		return "", pluginpoc.ErrDenied
	}
	path := filepath.Join(store.Dir(), e.FileName)
	if file, err := os.Lstat(path); err != nil || !file.Mode().IsRegular() {
		return `{"error":"sticker file not found"}`, nil
	}
	payload, err := json.Marshal(map[string]any{"messages": []map[string]any{{
		"type": "image", "is_sticker": true, "path": path,
		"url": c.set.prefix + "/api/sticker/" + url.PathEscape(id) + "/image",
	}}})
	if err != nil {
		return "", pluginpoc.ErrInvalid
	}
	h := c.stickerHost
	return "", c.handle.StageSticker(ctx, string(payload), func(ctx context.Context) error {
		if h.check(ctx, "send_sticker") != nil || sticker.ActivityLevel(h.runtime.Scope.Getenv(sticker.ActivityEnvKey)) == 0 {
			return pluginpoc.ErrDenied
		}
		current, found := store.Get(id)
		if !found || current.FileName != e.FileName || !usableSticker(current) {
			return pluginpoc.ErrDenied
		}
		return nil
	})
}

// The host commit lock pins the registration. Recheck mutable authority without
// waiting for a settings writer or session checkpoint behind our SQL transaction.
func (c *stickerCall) checkCollection(epoch context.Context) error {
	if !c.valid() || c.run.Turn.Interrupted() || epoch.Err() != nil {
		return pluginpoc.ErrDenied
	}
	if !c.runtime.Scope.TryReadInstanceSettings(func(get func(string) string) bool {
		var disabled []string
		if raw := get(llm.DisabledToolsKey); raw != "" && json.Unmarshal([]byte(raw), &disabled) != nil {
			return false
		}
		return !slices.Contains(disabled, "steal_sticker") && admincmd.MatchesAdminQQIDs(c.run.ActorUserID, get(admincmd.AdminQQIDsEnv))
	}) {
		return pluginpoc.ErrDenied
	}
	return nil
}

func (c *stickerCall) collectObserved(ctx context.Context) (string, error) {
	run, req := c.run, c.collect
	epoch := ctx
	if sessions := c.runtime.Engine.SessionManager; sessions != nil && run.Epoch != 0 {
		// Capture the session's reset signal before any store or SQL locks.
		current, _ := sessions.Get(run.SessionID)
		session, ok := current.(*llm.SessionContext)
		if !ok {
			return "", pluginpoc.ErrDenied
		}
		epoch, _ = session.SubagentEpochLifetime(run.Epoch)
		if epoch == nil {
			return "", pluginpoc.ErrDenied
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(epoch, cancel)()
	}
	decision := sticker.CollectionDecision{Collect: true, IncrementWeight: req.Increment, Summarize: req.Summarize}
	result, message, err := c.runtime.assembly.services.stickers.stealer.CollectObservedScoped(ctx,
		run.SessionID, req.MessageID, req.Index, run.ObservationScope, run.LoadObservedSticker, c.collection, decision,
		func(fn func() error) error {
			return c.commit(func() error {
				if c.handle.CheckPluginCall(ctx) != nil || !admincmd.IsAdmin(run.ActorUserID, c.runtime.Scope) {
					return pluginpoc.ErrDenied
				}
				return fn()
			})
		}, func() error { return c.checkCollection(epoch) })
	if errors.Is(err, sticker.ErrStickerNotInScope) {
		if req.MessageID == "" {
			return "", errors.New("当前会话上下文中不存在可偷取的 QQ 表情包")
		}
		return "", fmt.Errorf("当前会话上下文的消息 %s 中不存在索引为 %d 的可偷取 QQ 表情包", req.MessageID, req.Index)
	}
	if err != nil {
		return "", fmt.Errorf("偷取表情包失败: %w", err)
	}
	return c.collectionReceipt(ctx, result, message), nil
}

// Only formatting remains after the store commits. A retired or failed VM
// cannot undo that commit, and reporting failure could prompt a second steal.
func (c *stickerCall) collectionReceipt(ctx context.Context, result sticker.StealResult, message string) string {
	out, err := c.call(ctx, "collected", map[string]any{"id": result.ID, "message_id": message, "duplicate": result.Duplicate}, nil)
	type receipt struct {
		Success   bool   `json:"success"`
		StickerID string `json:"sticker_id"`
		MessageID string `json:"message_id"`
		Duplicate bool   `json:"duplicate"`
		Message   string `json:"message"`
	}
	var formatted receipt
	if err == nil && json.Unmarshal([]byte(out), &formatted) == nil && formatted.Success &&
		formatted.StickerID == result.ID && formatted.MessageID == message && formatted.Duplicate == result.Duplicate {
		return out
	}
	data, _ := json.Marshal(receipt{true, result.ID, message, result.Duplicate, "sticker collection committed"}, jsontext.AllowInvalidUTF8(true))
	return string(data)
}
