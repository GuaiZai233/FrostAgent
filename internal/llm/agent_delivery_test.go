package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/state"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

// Encode a real failed-closed or filtered run too. Even an accidental encoding
// of the compatibility result must not publish a checkpoint or original draft.
func TestAgentDeliveryPrivateResult(t *testing.T) {
	for _, mode := range []string{"filter", "block", "failure"} {
		t.Run(mode, func(t *testing.T) {
			controller := security.NewController(t.TempDir())
			controller.SetMode(security.ControlModeAggressive)
			controller.Watchdog.SetClassifier(&mockGateClassifier{fn: func(context.Context, security.ClassificationInput) (security.ClassificationResult, error) {
				if mode == "failure" {
					return security.ClassificationResult{}, errors.New("private-classifier-error")
				}
				decision := security.ClassificationResult{Category: security.RiskCategoryMaliciousExecution, RiskLevel: security.RiskLevelHigh, Reason: "private-reason"}
				if mode == "block" {
					decision.RiskLevel = security.RiskLevelCritical
				}
				return decision, nil
			}})
			response := textResponse("private-draft")
			state.Remember(&response.Message, "openai_chat_completions", "fixture-model", "private-reasoning", state.Origin{URL: "https://fixture.invalid/chat/completions"})
			engine := &Engine{Security: controller, Provider: &staticProvider{response: response}, MaxIterations: 1, SessionManager: NewInactiveSessionManager(nil)}
			session := engine.SessionManager.GetOrCreate("private:fixture")
			turn := session.ReserveSequenceTurn("fixture-actor", true, false)
			defer turn.Done()
			messages, _, _ := session.PrepareTurnMessages(turn, "private-input", "private-input", nil)
			run := RunContext{SessionID: session.ID(), Turn: turn, Epoch: session.Epoch(), ActorPlatform: "fixture", ActorUserID: "fixture-actor"}
			result := engine.RunMessagesWithContext(messages, run)
			if result.Error != nil || result.OutputBlocked != (mode != "filter") || len(result.Transcript) == 0 || result.Content == "" || result.Content == "private-draft" {
				t.Fatalf("unexpected terminal outcome: blocked=%v, err=%v", result.OutputBlocked, result.Error)
			}
			if mode == "filter" && result.Content != security.SanitizedMessageForCategory(security.RiskCategoryMaliciousExecution) {
				t.Fatal("filtered text lost")
			}
			checkDeliveryEncoding(t, result, result.Content)
			log := NewPublicReplyLog(session, run.Epoch)
			delivery := result.delivery(log, false)
			checkDeliveryEncoding(t, delivery, result.Content)
			if delivery.OutputBlocked != result.OutputBlocked || delivery.Usage.TotalTokens != 15 || log.finalMessage != nil {
				t.Fatal("reviewed outcome lost or private continuation retained")
			}
			log.RecordFinalProgress(delivery.Content, turn)
			if !log.CommitFinal(delivery.Content, false) {
				t.Fatal("reviewed acknowledgement was lost")
			}
			history := session.Snapshot()
			if len(history) != 2 || history[1].Content != result.Content || history[1].ProviderState != nil {
				t.Fatal("reviewed history inherited a private draft or continuation")
			}
		})
	}
}

func TestAgentDeliveryAcknowledgedState(t *testing.T) {
	for _, mode := range []string{"exact", "partial", "rewritten", "unconfirmed", "tool-only", "local-notice"} {
		t.Run(mode, func(t *testing.T) {
			response := textResponse("complete answer")
			state.Remember(&response.Message, "openai_chat_completions", "fixture-model", "private-reasoning", state.Origin{URL: "https://fixture.invalid/chat/completions"})
			engine := &Engine{Provider: &staticProvider{response: response}, MaxIterations: 1, SessionManager: NewInactiveSessionManager(nil)}
			session := engine.SessionManager.GetOrCreate("private:fixture")
			log := NewPublicReplyLog(session, session.Epoch())
			run := RunContext{SessionID: session.ID(), Epoch: session.Epoch()}
			if mode == "tool-only" {
				run.Proactive, run.Awareness = true, true
				log.Record("complete answer", nil)
			}
			delivery := engine.RunForDelivery([]ChatMessage{{Role: "user", Content: "private-input"}}, run, log)
			if delivery.Error != nil || delivery.Content != "complete answer" || response.Message.ProviderState == nil {
				t.Fatalf("missing test reply: %+v", delivery)
			}
			checkDeliveryEncoding(t, delivery, delivery.Content)
			text := delivery.Content
			switch mode {
			case "partial":
				text = "complete"
			case "rewritten":
				text = "rendered text"
			case "local-notice":
				log.SetFinalMessage(nil)
			case "tool-only":
				log.CommitDelivered()
			case "unconfirmed":
				if len(session.Snapshot()) != 0 {
					t.Fatal("unconfirmed answer entered session history")
				}
				return
			}
			if mode != "tool-only" {
				log.RecordFinalProgress(text, nil)
				if !log.CommitFinal(text, false) {
					t.Fatal("lost acknowledged text")
				}
			}
			history := session.Snapshot()
			if len(history) != 1 || history[0].Content != text {
				t.Fatalf("unexpected confirmed history: %+v", history)
			}
			if mode == "exact" {
				if !reflect.DeepEqual(history[0].ProviderState, response.Message.ProviderState) {
					t.Fatal("exact ACK lost provider state")
				}
			} else if history[0].ProviderState != nil {
				t.Fatal("unrelated ACK inherited provider state")
			}
		})
	}
}

func TestAwarenessDirectFinalRetainsConfirmedState(t *testing.T) {
	engine, service, _, sends := awarenessFixture(t)
	target := AwarenessTargetFor("fixture-platform", "private", "fixture-user")
	response := textResponse("direct answer")
	state.Remember(&response.Message, "openai_chat_completions", "fixture-model", "private-reasoning", state.Origin{URL: "https://fixture.invalid/chat/completions"})
	engine.Provider = &staticProvider{response: response}
	service.Trigger(engine.Context(), target)
	history := engine.SessionManager.GetOrCreate(target.SessionID).Snapshot()
	if len(*sends) != 1 || len(history) != 1 || history[0].Content != "direct answer" || history[0].ProviderState == nil || !reflect.DeepEqual(history[0].ProviderState, response.Message.ProviderState) {
		t.Fatal("direct awareness ACK lost the original continuation")
	}
}

func TestAgentDeliveryTrustedDecisions(t *testing.T) {
	usage := core.Usage{PromptTokens: 12, CompletionTokens: 3, TotalTokens: 15}
	for _, result := range []AgentRunResult{
		{Silent: true, StaySilentCalled: true, MemoryWritten: true},
		{Content: "notice", Banned: true},
		{Content: "failure", Error: fmt.Errorf("private-diagnostic: %w", billing.ErrInsufficientFunds)},
		{Content: "provider failure", LLMFailed: true, Error: errors.New("private-provider-error")},
		{Silent: true, Error: context.Canceled},
	} {
		result.Usage = usage
		got := result.delivery(NewTransientReplyLog(), false)
		if got.Silent != result.Silent || got.StaySilentCalled != result.StaySilentCalled || got.MemoryWritten != result.MemoryWritten ||
			got.Banned != result.Banned || got.LLMFailed != result.LLMFailed || got.Error != result.Error || got.Usage != usage {
			t.Fatalf("lost trusted delivery decision: %+v", got)
		}
		checkDeliveryEncoding(t, got, result.Content)
	}
}

func checkDeliveryEncoding(t *testing.T, value any, content string) {
	t.Helper()
	wire, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(wire, &decoded); err != nil || decoded["Content"] != content {
		t.Fatalf("lost reviewed text: %v", err)
	}
	for _, marker := range []string{"private-", `"FinalMessage"`, `"Transcript"`, `"ProviderState"`, `"Error"`} {
		if strings.Contains(string(wire), marker) {
			t.Errorf("%T exposed %s", value, marker)
		}
	}
}
