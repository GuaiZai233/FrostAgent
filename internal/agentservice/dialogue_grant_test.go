package agentservice

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func TestDialogueGrantRequiresBothChecks(t *testing.T) {
	controller := security.NewController(t.TempDir())
	handle := func(context.Context, DialogueTurn) Delivery { return Delivery{Silent: true} }
	_, client := scheduledGraph(t, func(_ context.Context, run *pluginlife.Run) error {
		valid := func() bool { return true }
		signal := make(chan struct{})
		if err := ProvideGuardedDialogue(run, "instance", controller, nil, handle, nil, nil, signal); !errors.Is(err, pluginlife.ErrOperation) {
			t.Error("missing live check accepted")
		}
		if err := ProvideGuardedDialogue(run, "instance", controller, nil, handle, nil, valid, nil); !errors.Is(err, pluginlife.ErrOperation) {
			t.Error("missing revocation signal accepted")
		}
		return ProvideGuardedDialogue(run, "instance", controller, nil, handle, nil, valid, signal)
	})
	if out := client.Dialogue(t.Context(), directInput(), nil); out.Error != nil || !out.Silent {
		t.Fatalf("valid binding: %+v", out)
	}
}

func TestDialogueGrant(t *testing.T) {
	for _, stage := range []string{"before", "ingress", "handler", "review", "return", "first chunk", "last chunk", "valid only", "signal only"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			controller := security.NewController(t.TempDir())
			controller.SetMode(security.ControlModeAggressive)
			var revoked atomic.Bool
			signal := make(chan struct{})
			revoke := func() {
				if stage != "signal only" {
					revoked.Store(true)
				}
				if stage != "valid only" {
					close(signal)
				}
			}
			wait := func(call context.Context) {
				revoke()
				select {
				case <-call.Done():
				case <-ctx.Done():
					t.Error("revocation did not cancel the call")
				}
			}
			var inputs, outputs, calls, tasks, chunks int
			controller.SetClassifier(classifierFunc(func(call context.Context, in security.ClassificationInput) (security.ClassificationResult, error) {
				switch in.Stage {
				case security.StageIngress:
					inputs++
					if stage == "ingress" {
						wait(call)
					}
				case security.StageModelOutput:
					outputs++
					if stage == "review" {
						wait(call)
					}
				}
				return security.ClassificationResult{RiskLevel: security.RiskLevelNone, Category: security.RiskCategoryNone}, nil
			}))
			handle := func(call context.Context, turn DialogueTurn) Delivery {
				calls++
				if stage == "handler" {
					wait(call)
				}
				text, blocked := turn.ReviewReply(call, strings.Repeat("a", 2049))
				if stage == "return" || stage == "valid only" || stage == "signal only" {
					revoke()
					if turn.Live() == nil {
						t.Error("revocation was not visible synchronously")
					}
				}
				return Delivery{Content: text, OutputBlocked: blocked, Usage: core.Usage{TotalTokens: 9}}
			}
			prepare := func(context.Context, modelservice.Scope, func() error) (string, ScheduledHandler, error) {
				tasks++
				return "", nil, errors.New("unexpected task")
			}
			graph, client := scheduledGraph(t, func(_ context.Context, run *pluginlife.Run) error {
				return ProvideGuardedDialogue(run, "instance", controller, nil, handle, prepare, func() bool { return !revoked.Load() }, signal)
			})
			if stage == "before" {
				revoke()
			}
			var emit ReplySink
			if stage == "first chunk" || stage == "last chunk" {
				emit = func(call context.Context, _ string) error {
					chunks++
					if chunks == 1 && stage == "first chunk" || chunks == 2 && stage == "last chunk" {
						wait(call)
					}
					return nil
				}
			}
			out := client.Dialogue(ctx, directInput(), emit)
			if ctx.Err() != nil || out.Error == nil || !out.Silent || out.Content != "" || out.Usage.TotalTokens != 9*calls {
				t.Fatalf("revoked call: %+v parent=%v", out, ctx.Err())
			}
			if status, ok := graph.Status("fixture"); !ok || status.State != pluginlife.Active {
				t.Fatal("revocation disabled the provider")
			}
			if out := client.Dialogue(ctx, directInput(), nil); !errors.Is(out.Error, pluginlife.ErrRetired) || out.Content != "" || out.Usage.TotalTokens != 0 {
				t.Errorf("reused grant: %+v", out)
			}
			if _, err := client.RunScheduledAgent(ctx, ScheduledInput{TaskID: "task", Instruction: "ask"}); !errors.Is(err, pluginlife.ErrRetired) || tasks != 0 {
				t.Errorf("scheduled used the revoked grant: %v tasks=%d", err, tasks)
			}
			wantInputs, wantCalls, wantOutputs, wantChunks := 1, 1, 1, 0
			switch stage {
			case "before":
				wantInputs, wantCalls, wantOutputs = 0, 0, 0
			case "ingress":
				wantCalls, wantOutputs = 0, 0
			case "handler":
				wantOutputs = 0
			case "first chunk":
				wantChunks = 1
			case "last chunk":
				wantChunks = 2
			}
			if inputs != wantInputs || calls != wantCalls || outputs != wantOutputs || chunks != wantChunks {
				t.Errorf("inputs=%d handler=%d outputs=%d chunks=%d", inputs, calls, outputs, chunks)
			}
		})
	}
}
