package memory

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
)

func (m *Module) positiveInt(name string, fallback int) int {
	raw := strings.TrimSpace(m.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

// BatchLimits reads hot settings on admission. Zero means no writer.
func (m *Module) BatchLimits() (int, int) {
	if m.Writer == nil {
		return 0, 0
	}
	low := m.positiveInt("MEMORY_EXTRACT_BATCH_MIN", 3)
	return low, max(low, m.positiveInt("MEMORY_EXTRACT_BATCH_MAX", 5))
}

// ExtractBatch preserves first-seen order. Never mix speakers, platforms or
// owners in a model call; stop remaining groups on cancellation or DB loss.
func (m *Module) ExtractBatch(ctx context.Context, items []PendingExtractionItem, valid func() bool) error {
	type itemBatch struct {
		isGroup       bool
		groupID       string
		owner         string
		ownerType     OwnerType
		route         core.RouteContext
		messages      []core.ChatMessage
		groupMessages []GroupMessage
	}
	groups := make(map[string]*itemBatch)
	order := make([]string, 0)
	for _, item := range items {
		if item.ScopeType == ScopeGroup || item.GroupID != "" {
			groupID := item.GroupID
			if groupID == "" && strings.HasPrefix(item.Owner, "group:") {
				groupID = strings.TrimPrefix(item.Owner, "group:")
			}
			key := "group\x00" + groupID + "\x00" + item.SpeakerID + "\x00" + item.Route.Platform
			group := groups[key]
			if group == nil {
				group = &itemBatch{
					isGroup: true,
					groupID: groupID,
					route:   item.Route,
				}
				groups[key] = group
				order = append(order, key)
			}

			sID := ""
			sName := ""
			if item.Message.Role == core.RoleUser {
				sID = item.SpeakerID
				sName = item.SpeakerName
			}
			group.groupMessages = append(group.groupMessages, GroupMessage{
				MessageID:        item.MessageID,
				SenderID:         sID,
				Sender:           sName,
				Role:             string(item.Message.Role),
				Content:          fmt.Sprintf("%v", item.Message.Content),
				ImageDescription: item.ImageDescription,
				MediaDescription: item.MediaDescription,
			})
		} else {
			if item.Owner == "" {
				continue
			}
			key := "private\x00" + string(item.OwnerType) + "\x00" + item.Owner + "\x00" + item.Route.Platform + "\x00" + item.Route.GroupID
			group := groups[key]
			if group == nil {
				group = &itemBatch{
					isGroup:   false,
					owner:     item.Owner,
					ownerType: NormalizeOwnerType(item.OwnerType),
					route:     item.Route,
				}
				groups[key] = group
				order = append(order, key)
			}
			group.messages = append(group.messages, item.Message)
		}
	}
	for _, key := range order {
		if !valid() {
			return nil
		}
		group := groups[key]
		var err error
		if group.isGroup {
			err = m.Writer.ExtractGroupMemories(ctx, group.groupID, group.route, group.groupMessages, SourceExtract, valid)
		} else {
			err = m.Writer.ExtractByOwnerWithRouteContext(ctx, group.owner, group.ownerType, group.route, group.messages, valid)
		}
		if err == nil {
			continue
		}
		if errors.Is(err, context.Canceled) || !valid() {
			return nil
		}
		if errors.Is(err, ErrStorageUnavailable) {
			return err
		}
		if group.isGroup {
			m.Log().Warn(logs.SYSTEM, fmt.Sprintf("群聊批量提取记忆失败 (群: %s): %v", group.groupID, err))
		} else {
			m.Log().Warn(logs.SYSTEM, fmt.Sprintf("批量提取记忆失败 (owner: %s): %v", group.owner, err))
		}
	}
	return nil
}

// Distill consumes an already committed group snapshot. Unlike ordinary turns,
// the entire snapshot forms one request; the host owns its revocation barrier.
func (m *Module) Distill(ctx context.Context, groupID string, route core.RouteContext, messages []GroupMessage, valid func() bool) error {
	return m.Writer.ExtractGroupMemories(ctx, groupID, route, messages, SourceDistill, valid)
}
