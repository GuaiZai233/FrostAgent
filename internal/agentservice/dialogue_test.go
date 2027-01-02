package agentservice

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func directInput() DialogueInput {
	return DialogueInput{SessionID: "private:fixture", Actor: security.Principal{Platform: "fixture", UserID: "actor"}, Text: "question"}
}

func dialogueGraph(t *testing.T, controller *security.Controller, handler DialogueHandler) (*pluginlife.Manager, *Client) {
	t.Helper()
	return scheduledGraph(t, func(_ context.Context, run *pluginlife.Run) error {
		return ProvideDialogue(run, "instance", controller, nil, handler, nil, run.Active)
	})
}

func TestDialogueServiceAdmission(t *testing.T) {
	var calls atomic.Int32
	controller := security.NewController(t.TempDir())
	_, client := dialogueGraph(t, controller, func(ctx context.Context, turn DialogueTurn) Delivery {
		calls.Add(1)
		return Delivery{Content: "unused"}
	})
	service := client.run.Load().ServiceByName(Name)
	if _, err := service.CallOperation(t.Context(), "dialogue", directInput()); !errors.Is(err, pluginlife.ErrOperation) {
		t.Fatalf("public data supplied authority: %v", err)
	}
	_, relay := scheduledGraph(t, func(_ context.Context, run *pluginlife.Run) error {
		return run.ProvideService(Name, map[string]pluginlife.Handler{"dialogue": func(ctx context.Context, v any) (any, error) {
			if b, err := json.Marshal(v); err != nil || string(b) != "{}" {
				t.Error("native request leaked through JSON")
			}
			if _, err := service.CallOperation(ctx, "dialogue", v); !errors.Is(err, pluginlife.ErrRetired) {
				t.Errorf("foreign request was accepted: %v", err)
			}
			return Delivery{Content: "forged"}, nil
		}})
	})
	check := func(c *Client, in DialogueInput) {
		t.Helper()
		out := c.Dialogue(t.Context(), in, func(context.Context, string) error { t.Error("unexpected output"); return nil })
		if !errors.Is(out.Error, pluginlife.ErrOperation) || !out.Silent || out.Content != "" {
			t.Fatalf("invalid request or reply: %+v", out)
		}
	}
	check(relay, directInput())
	for _, corrupt := range []func(*DialogueInput){
		func(in *DialogueInput) { in.SessionID = " " },
		func(in *DialogueInput) { in.Actor.Platform = "" },
		func(in *DialogueInput) { in.Actor.Platform = "\xff" },
		func(in *DialogueInput) { in.Actor.UserID = " " },
		func(in *DialogueInput) { in.Scope.Platform = "\xff" },
		func(in *DialogueInput) { in.Scope.GroupID = "\xff" },
		func(in *DialogueInput) { in.Text = "\xff" },
		func(in *DialogueInput) { in.Text = " " },
		func(in *DialogueInput) {
			in.Billing = &BillingRunState{BillingActive: true, ExternalID: "other", Platform: "fixture", TaskID: "task"}
		},
	} {
		in := directInput()
		corrupt(&in)
		check(client, in)
	}
	if calls.Load() != 0 {
		t.Fatal("invalid input reached the provider")
	}
}

func TestDialogueServiceReviews(t *testing.T) {
	for _, mode := range []string{"pass", "ingress", "warn", "filter", "critical", "silent", "changed", "unchecked", "locked"} {
		t.Run(mode, func(t *testing.T) {
			controller := security.NewController(t.TempDir())
			controller.SetMode(security.ControlModeAggressive)
			in := directInput()
			if mode == "locked" {
				if err := controller.Lock(in.Actor, "test"); err != nil {
					t.Fatal(err)
				}
			}
			var inputs, outputs, handled atomic.Int32
			controller.SetClassifier(classifierFunc(func(ctx context.Context, x security.ClassificationInput) (security.ClassificationResult, error) {
				if x.Principal != in.Actor || x.Instance != "instance" || x.Session != in.SessionID {
					t.Error("wrong security scope")
				}
				level := security.RiskLevelNone
				switch x.Stage {
				case security.StageIngress:
					inputs.Add(1)
					if mode == "ingress" {
						level = security.RiskLevelCritical
					}
					if mode == "warn" {
						level = security.RiskLevelMedium
					}
				case security.StageModelOutput:
					outputs.Add(1)
					if mode == "filter" {
						level = security.RiskLevelHigh
					}
					if mode == "critical" {
						level = security.RiskLevelCritical
					}
				default:
					t.Error("unexpected review stage")
				}
				return security.ClassificationResult{RiskLevel: level, Category: security.RiskCategoryPromptInjection}, nil
			}))
			type key struct{}
			_, c := dialogueGraph(t, controller, func(ctx context.Context, turn DialogueTurn) Delivery {
				handled.Add(1)
				if ctx.Value(key{}) != nil || turn.Text != in.Text || turn.Actor != in.Actor || (mode == "warn") != (turn.Warning != "") {
					t.Error("unexpected provider input")
				}
				if mode == "unchecked" {
					return Delivery{Content: "unchecked"}
				}
				text, blocked := turn.ReviewReply(ctx, "draft")
				if mode == "changed" {
					text = "unchecked"
				}
				return Delivery{Content: text, OutputBlocked: blocked, Silent: mode == "silent"}
			})
			var received strings.Builder
			out := c.Dialogue(context.WithValue(t.Context(), key{}, true), in, func(ctx context.Context, chunk string) error {
				if _, ok := pluginlife.ServiceCallerFromContext(ctx); ok || ctx.Value(key{}) != nil {
					t.Error("private call values leaked")
				}
				received.WriteString(chunk)
				return nil
			})
			want := "draft"
			switch mode {
			case "ingress", "locked":
				want = ""
				if handled.Load() != 0 || outputs.Load() != 0 || !out.OutputBlocked {
					t.Errorf("ingress released: %+v", out)
				}
			case "critical":
				want = ""
				if !out.OutputBlocked || strings.Contains(out.Content, "draft") {
					t.Error("critical reply released")
				}
			case "silent":
				want = ""
				if !out.Silent || out.Content != "" {
					t.Error("silent draft returned")
				}
			case "changed", "unchecked":
				want = ""
				if !errors.Is(out.Error, pluginlife.ErrOperation) || out.Content != "" {
					t.Error("unreviewed answer released")
				}
			case "filter":
				want = security.SanitizedMessageForCategory(security.RiskCategoryPromptInjection)
			}
			if received.String() != want || want != "" && (out.Content != want || out.Error != nil) {
				t.Errorf("stream %q result %+v", received.String(), out)
			}
			if mode != "locked" && inputs.Load() != 1 || handled.Load() != 0 && mode != "unchecked" && outputs.Load() != 1 {
				t.Errorf("ingress=%d output=%d", inputs.Load(), outputs.Load())
			}
		})
	}
}

func TestDialogueServiceReviewScope(t *testing.T) {
	var saved DialogueTurn
	var calls atomic.Int32
	controller := security.NewController(t.TempDir())
	controller.SetMode(security.ControlModeAggressive)
	controller.SetClassifier(classifierFunc(func(_ context.Context, in security.ClassificationInput) (security.ClassificationResult, error) {
		if in.Stage == security.StageModelOutput {
			calls.Add(1)
		}
		return security.ClassificationResult{RiskLevel: security.RiskLevelNone, Category: security.RiskCategoryNone}, nil
	}))
	_, client := dialogueGraph(t, controller, func(ctx context.Context, turn DialogueTurn) Delivery {
		switch turn.Text {
		case "first":
			saved = turn
			text, blocked := turn.ReviewReply(ctx, "old")
			return Delivery{Content: text, OutputBlocked: blocked}
		case "retry":
			text, _ := turn.ReviewReply(ctx, "old")
			turn.ReviewReply(ctx, "new")
			return Delivery{Content: text}
		default:
			if text, blocked := saved.ReviewReply(ctx, "old"); !blocked || text != "" || saved.Live() == nil {
				t.Error("retained review still live")
			}
			return Delivery{Content: "old"}
		}
	})
	in := directInput()
	for _, prompt := range []string{"first", "retry", "later"} {
		in.Text = prompt
		out := client.Dialogue(t.Context(), in, nil)
		if in.Text == "first" {
			if out.Content != "old" || out.Error != nil {
				t.Fatalf("first: %+v", out)
			}
		} else if out.Content != "" || !errors.Is(out.Error, pluginlife.ErrOperation) {
			t.Fatalf("%s: %+v", in.Text, out)
		}
	}
	if calls.Load() != 3 {
		t.Errorf("unexpected reviews: %d", calls.Load())
	}
}

func TestDialogueServiceClosesPendingReview(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	finished := make(chan bool, 1)
	controller := security.NewController(t.TempDir())
	controller.SetMode(security.ControlModeAggressive)
	controller.SetClassifier(classifierFunc(func(ctx context.Context, in security.ClassificationInput) (security.ClassificationResult, error) {
		if in.Stage == security.StageModelOutput {
			close(started)
			<-ctx.Done()
		}
		return security.ClassificationResult{RiskLevel: security.RiskLevelNone, Category: security.RiskCategoryNone}, nil
	}))
	_, client := dialogueGraph(t, controller, func(ctx context.Context, turn DialogueTurn) Delivery {
		go func() {
			text, blocked := turn.ReviewReply(ctx, "late")
			finished <- blocked && text == ""
		}()
		select {
		case <-started:
		case <-ctx.Done():
			t.Error("review did not start")
		}
		return Delivery{Content: "late"}
	})
	out := client.Dialogue(ctx, directInput(), func(context.Context, string) error { t.Error("pending draft streamed"); return nil })
	if !errors.Is(out.Error, pluginlife.ErrOperation) || out.Content != "" {
		t.Fatalf("pending review: %+v", out)
	}
	select {
	case blocked := <-finished:
		if !blocked {
			t.Error("late review survived the handler")
		}
	case <-ctx.Done():
		t.Fatal("handler did not cancel review")
	}
}

func TestDialogueServiceDependencyRetiredBeforeReturn(t *testing.T) {
	controller := security.NewController(t.TempDir())
	var live atomic.Bool
	live.Store(true)
	_, client := scheduledGraph(t, func(_ context.Context, run *pluginlife.Run) error {
		handle := func(ctx context.Context, turn DialogueTurn) Delivery {
			text, blocked := turn.ReviewReply(ctx, "answer")
			live.Store(false)
			return Delivery{Content: text, OutputBlocked: blocked, Usage: core.Usage{TotalTokens: 3}}
		}
		if err := ProvideDialogue(run, "instance", controller, nil, handle, nil, nil); !errors.Is(err, pluginlife.ErrOperation) {
			t.Fatal("missing dependency check accepted")
		}
		return ProvideDialogue(run, "instance", controller, nil, handle, nil, live.Load)
	})
	out := client.Dialogue(t.Context(), directInput(), nil)
	if !errors.Is(out.Error, pluginlife.ErrRetired) || !out.Silent || out.Content != "" || out.Usage.TotalTokens != 3 {
		t.Fatalf("non-streamed reply after retirement: %+v", out)
	}
}

func TestDialogueServiceLifetime(t *testing.T) {
	for _, mode := range []string{"cancel", "fixture", ConsumerID, "lock", "panic"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			controller := security.NewController(t.TempDir())
			in := directInput()
			graph, c := dialogueGraph(t, controller, func(ctx context.Context, turn DialogueTurn) Delivery {
				text, blocked := turn.ReviewReply(ctx, strings.Repeat("答", 3000))
				return Delivery{Content: text, OutputBlocked: blocked, Usage: core.Usage{TotalTokens: 7}}
			})
			old := ForRun(c.run.Load())
			var calls int
			stopped := make(chan error, 1)
			out := c.Dialogue(ctx, in, func(ctx context.Context, s string) error {
				calls++
				switch mode {
				case "cancel":
					cancel()
				case "lock":
					return controller.Lock(in.Actor, "test")
				case "panic":
					panic("private sink")
				default:
					go func() { stopped <- graph.Disable(mode) }()
					<-ctx.Done()
					select {
					case <-stopped:
						t.Error("stop overtook callback")
					default:
					}
				}
				return nil
			})
			if calls != 1 || out.Content != "" || out.Error == nil || !out.Silent || out.Usage.TotalTokens != 7 || strings.Contains(out.Error.Error(), "private") {
				t.Fatalf("chunks=%d late result=%+v", calls, out)
			}
			if mode == "fixture" || mode == ConsumerID {
				select {
				case err := <-stopped:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if err := graph.Enable(ctx, mode); err != nil {
					t.Fatal(err)
				}
				if out := old.Dialogue(ctx, in, nil); !errors.Is(out.Error, pluginlife.ErrRetired) {
					t.Error("old client rebound")
				}
				if out := c.Dialogue(ctx, in, nil); out.Error != nil || out.Content == "" {
					t.Fatalf("new call: %v", out.Error)
				}
			}
		})
	}
}
