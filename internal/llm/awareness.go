package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/replyformat"
)

type AwarenessTarget = proactive.AwarenessTarget
type AwarenessSender func(context.Context, AwarenessTarget, []proactive.AwarenessMessage, *SessionTurn) error

// AwarenessService hosts the worker and trusted turn execution. Runtime
// assembly injects Module. Direct callers get a private module on first use.
type AwarenessService struct {
	Engine  *Engine
	Resolve func(AwarenessTarget) (AwarenessSender, bool)
	Module  *proactive.AwarenessModule
	once    sync.Once
	local   *proactive.AwarenessModule
	now     func() time.Time
}

func (s *AwarenessService) policy() *proactive.AwarenessModule {
	if s.Module != nil {
		return s.Module
	}
	s.once.Do(func() {
		s.local = proactive.NewAwarenessModule(func(key string) string { return s.Engine.Getenv(key) })
	})
	return s.local
}

func AwarenessTargetFor(platform, kind, id string) AwarenessTarget {
	return proactive.AwarenessTargetFor(platform, kind, id)
}

func (s *AwarenessService) Observe(target AwarenessTarget) {
	if s != nil {
		s.policy().Observe(target)
	}
}

func (s *AwarenessService) candidates() map[string]AwarenessTarget {
	sessions := s.Engine.SessionManager.ListSessions(0, 0)
	keys := make([]string, 0, len(sessions))
	for _, session := range sessions {
		if !session.IsMock() {
			keys = append(keys, memory.CanonicalSessionKey(session.ConversationID))
		}
	}
	return s.policy().Candidates(keys)
}

func (s *AwarenessService) CarryFrom(old *AwarenessService) {
	if s != nil && old != nil && s != old {
		s.policy().CarryFrom(old.policy())
	}
}

func (s *AwarenessService) allowed(target AwarenessTarget) bool {
	return s.policy().Allowed(target, s.currentTime())
}

func (s *AwarenessService) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *AwarenessService) dueTargets() []AwarenessTarget {
	return s.policy().Due(s.candidates(), s.currentTime, func(target AwarenessTarget) bool {
		_, ready := s.Resolve(target)
		return ready
	})
}

func (s *AwarenessService) Run(ctx context.Context) {
	if s.Engine.GroupManager != nil {
		groups, err := s.Engine.GroupManager.ListGroups()
		if err != nil && !s.Engine.ContinueAfterMemoryStorageError(err) {
			return
		}
		for _, group := range groups {
			s.Observe(AwarenessTargetFor(group.Platform, "group", group.GroupID))
		}
	}
	policy := s.policy()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		for _, target := range s.dueTargets() {
			if !s.Engine.Go(func() { defer policy.Done(target.SessionID); s.Trigger(ctx, target) }) {
				policy.Done(target.SessionID)
			}
		}
		timer.Reset(policy.NextDelay(s.currentTime()))
	}
}

func proactiveSendAllowed(run RunContext, args string) bool {
	if run.Awareness {
		return proactive.AwarenessSendAllowed(args)
	}
	return proactive.IsSpecificReply(args)
}

// Trigger injects only transient system guidance. There is no user input to
// append or user message to quote, bill, ban, or attribute the trigger to.
func (s *AwarenessService) Trigger(parent context.Context, target AwarenessTarget) {
	e := s.Engine
	if parent.Err() != nil || !s.allowed(target) {
		return
	}
	send, ready := s.Resolve(target)
	if !ready {
		return
	}
	session := e.SessionManager.GetOrCreate(target.SessionID)
	if session.IsMock() {
		return
	}
	sandboxUse := e.ReserveSandboxSession(target.SessionID)
	defer sandboxUse.Done()
	turn := session.ReserveSequenceTurn("awareness", true, true)
	defer turn.Done()
	turn.Wait()
	if turn.Interrupted() || !sandboxUse.Wait(parent) || !s.allowed(target) {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(turn.Context(), cancel)
	defer stop()
	epoch := turn.Epoch()
	// No PrepareTurnMessages call exists for a system trigger. Give this turn
	// its own empty skill state without appending a synthetic user message.
	turn.skillState = &SessionContext{epoch: epoch}
	deliveries := NewPublicReplyLog(session, epoch)
	defer func() {
		deliveries.CommitDelivered()
		deliveries.Finish(turn.Interrupted())
		session.TrimHistory(effectiveMaxHistory(e.SessionManager.MaxHistory, e.Scope))
	}()
	owner, ownerType := memory.OwnerForPlatformPrivate(target.Platform, target.ID)
	actor, actorPlatform := target.ID, target.Platform
	var background []byte
	var groupID string
	knownMembers := make(map[string]bool)
	if target.Kind == "group" {
		groupID = target.ID
		owner, ownerType = memory.OwnerForPlatformGroup(target.Platform, target.ID)
		// System-originated group work never inherits a bystander's identity.
		actor, actorPlatform = target.SessionID, "system"
		snapshot := session.SnapshotGroupContext(e.GroupRawLimit(), e.GroupRawMaxChars(), "")
		if !GroupCompactAllowed(e.Getenv, target.SessionID) {
			snapshot = WithoutCompactSummary(snapshot)
		}
		background, _ = json.Marshal(snapshot)
		for _, message := range snapshot.RecentStructuredMessages {
			if message.SenderID != "" {
				knownMembers[message.SenderID] = true
			}
		}
		if e.GroupManager != nil {
			if store, err := e.GroupManager.GetGroupStoreForPlatform(target.Platform, target.ID); err == nil {
				if profile, err := store.GetProfile(); err == nil {
					for id := range profile.Members {
						knownMembers[id] = true
					}
				}
			}
		}
	}
	session.Lock()
	lastActive := session.UpdatedAt
	session.Unlock()
	guidance := s.policy().Turn(target, background, time.Now(), lastActive)
	var messages []ChatMessage
	if guidance.IncludeHistory {
		messages = session.Snapshot()
	}
	messages = append(messages, ChatMessage{Role: "system", Content: guidance.Prompt, systemTrigger: true})
	// Pin one route snapshot so the archived model is the one that generated.
	var routeSnapshot *modelservice.Snapshot
	dialogueModel := ""
	if e.Models != nil {
		routeSnapshot = e.Models.Snapshot(ctx)
		if t, err := routeSnapshot.Resolve(ctx, modelservice.WorkloadDialogue, modelservice.Scope{Platform: target.Platform, GroupID: groupID}); err == nil {
			dialogueModel = t.UpstreamModel
		}
	}
	sendMessages := func(parts []proactive.AwarenessMessage) error {
		if ctx.Err() != nil || turn.Interrupted() || session.Epoch() != epoch || !s.allowed(target) {
			return context.Canceled
		}
		for _, part := range parts {
			if part.Type == "mention_user" && (target.Kind != "group" || !knownMembers[part.MentionUserID]) {
				return fmt.Errorf("主动感知只能艾特当前群中已知的成员")
			}
		}
		sendTarget := target
		sendTarget.Model = dialogueModel
		if err := send(ctx, sendTarget, parts, turn); err != nil {
			return err
		}
		var text strings.Builder
		for _, part := range parts {
			if part.Type == "mention_user" {
				fmt.Fprintf(&text, "[@%s]", part.MentionUserID)
			} else {
				text.WriteString(part.Text)
			}
		}
		deliveries.Record(text.String(), func(live bool) {
			if live && target.Kind == "group" {
				maxBufferSize := 0
				if e.GroupCompactor != nil {
					maxBufferSize = e.GroupCompactor.MaxBufferSize()
				}
				session.AppendGroupCompactMessage(GroupCompactMessage{Role: "assistant", Sender: e.Getenv("BOT_NAME"), Content: text.String(), Time: time.Now().Format(time.RFC3339)}, maxBufferSize)
			}
		})
		if target.Kind == "group" && e.GroupCompactor != nil {
			e.GroupCompactor.TriggerWithScope(session, owner, modelservice.Scope{Platform: target.Platform, GroupID: target.ID})
		}
		return nil
	}
	e.Log().InfoWithConsoleSummary(logs.SYSTEM, "【触发主动感知逻辑】 "+target.SessionID, "【触发主动感知逻辑】")
	result := e.RunForDelivery(messages, RunContext{
		Context: ctx, Turn: turn, Epoch: epoch, SessionID: target.SessionID, Owner: owner, OwnerType: ownerType,
		ActorUserID: actor, ActorPlatform: actorPlatform, AdapterID: target.AdapterID, InstanceID: e.InstanceID,
		RouteScope: modelservice.Scope{Platform: target.Platform, GroupID: groupID}, Proactive: true, Awareness: true, RouteSnapshot: routeSnapshot,
		SendHook: func(args string) error {
			parts, err := proactive.ParseAwarenessMessages(args)
			if err != nil {
				return err
			}
			return sendMessages(parts)
		},
	}, deliveries)
	if result.Error != nil || result.OutputBlocked || result.Silent || turn.Interrupted() || IsPlaceholderFinal(result.Content) {
		return
	}
	// A confirmed tool message is the public response; do not add a second send.
	if deliveries.Text() != "" {
		return
	}
	parts := replyformat.SplitLimited(result.Content, replyformat.Enabled(e.Getenv), replyformat.ParseLimit(e.Getenv(replyformat.LimitEnvKey)))
	for _, part := range parts {
		if err := sendMessages([]proactive.AwarenessMessage{{Type: "plain", Text: part}}); err != nil {
			e.Log().Warn(logs.SYSTEM, "主动感知发送失败: "+err.Error())
			return
		}
		e.RecordBotMessage(false)
		e.ObserveFinalACK(deliveries)
	}
	if len(parts) != 0 {
		deliveries.acknowledgeDirectFinal(strings.Join(parts, "\n"))
	}
}
