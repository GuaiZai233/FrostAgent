//go:build plugins

package instance

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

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
	entries []stickerMetadata
	offset  int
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
	c := stickerCall{stickerHost: h, name: input.Function.Name}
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
		var req struct {
			Offset *int `json:"offset"`
		}
		if json.Unmarshal([]byte(raw), &req, json.RejectUnknownMembers(true)) != nil || req.Offset == nil || *req.Offset != c.offset {
			return "", pluginpoc.ErrInvalid
		}
		return c.page()
	case "messages.send":
		var req struct {
			ID string `json:"id"`
		}
		if json.Unmarshal([]byte(raw), &req, json.RejectUnknownMembers(true)) != nil || req.ID == "" {
			return "", pluginpoc.ErrInvalid
		}
		c.sent = true
		return c.stage(ctx, req.ID)
	default:
		return "", pluginpoc.ErrDenied
	}
}

func usableSticker(e sticker.Entry) bool {
	return e.Status == sticker.StatusReady && !e.SuspectedInappropriate && e.Weight > 0
}

func (c *stickerCall) page() (string, error) {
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
	end := min(c.offset+32, len(c.entries))
	for {
		data, err := json.Marshal(map[string]any{"entries": c.entries[c.offset:end], "more": end < len(c.entries)})
		if err != nil {
			return "", pluginpoc.ErrInvalid
		}
		if len(data) <= 96<<10 {
			c.offset = end
			return string(data), nil
		}
		if end <= c.offset+1 {
			return "", pluginpoc.ErrQuota
		}
		end = c.offset + (end-c.offset)/2
	}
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

func (c *stickerCall) collectObserved(ctx context.Context) (string, error) {
	run, req := c.run, c.collect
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
		})
	if errors.Is(err, sticker.ErrStickerNotInScope) {
		if req.MessageID == "" {
			return "", errors.New("当前会话上下文中不存在可偷取的 QQ 表情包")
		}
		return "", fmt.Errorf("当前会话上下文的消息 %s 中不存在索引为 %d 的可偷取 QQ 表情包", req.MessageID, req.Index)
	}
	if err != nil {
		return "", fmt.Errorf("偷取表情包失败: %w", err)
	}
	return c.call(ctx, "collected", map[string]any{"id": result.ID, "message_id": message, "duplicate": result.Duplicate}, nil)
}
