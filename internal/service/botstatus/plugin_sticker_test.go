//go:build plugins

package botstatus

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

func TestOverviewFollowsStickerProviderAndKeepsSwitches(t *testing.T) {
	config, err := instanceconfig.Open(filepath.Join(t.TempDir(), "instance.env"), false)
	if err != nil {
		t.Fatal(err)
	}
	scope := runtimescope.New(config, nil, nil)
	defer scope.Cancel()
	e := &llm.Engine{Scope: scope}
	message := tools.SendMsgTool()
	if err := e.InstallTools([]llm.ToolExecutor{message, tools.SendStickerTool(nil), tools.StealStickerTool(nil)}, nil); err != nil {
		t.Fatal(err)
	}
	s := New(e, "test", "")
	check := func(available, enabled bool, description string) {
		t.Helper()
		overview, err := s.GetOverview(t.Context(), connect.NewRequest(&v1.GetOverviewRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		cards := make(map[string]*v1.ToolInfo)
		for _, card := range overview.Msg.Tools {
			cards[card.Name] = card
			if !available && (strings.Contains(card.Description, "send_sticker(") || strings.Contains(card.Description, "fixture pairing")) {
				t.Errorf("stale instructions on %s", card.Name)
			}
		}
		for _, name := range []string{"send_sticker", "steal_sticker"} {
			if card := cards[name]; card == nil || card.Available != available || card.Enabled != (name == "steal_sticker" || enabled) {
				t.Errorf("%s availability=%t switch=%t, got %+v", name, available, enabled, card)
			}
		}
		if card := cards["send_message"]; card == nil || !card.Available || !card.Enabled || card.Description != description {
			t.Errorf("unexpected companion: %+v", card)
		}
	}
	setSend := func(enabled bool) {
		t.Helper()
		if _, err := s.SetToolEnabled(t.Context(), connect.NewRequest(&v1.SetToolEnabledRequest{Name: "send_sticker", Enabled: enabled})); err != nil {
			t.Fatal(err)
		}
	}
	check(true, true, message.Description())
	e.DisableStickerProvider()
	plain := message.DescriptionWithPolicy("")
	check(false, true, plain)
	setSend(false)
	check(false, false, plain)
	registry, _ := e.StickerPluginHost()
	register := func(name string) toolruntime.Handle {
		t.Helper()
		h, err := registry.RegisterStickerAlias(toolruntime.Registration{
			Owner: toolruntime.Owner{Source: toolruntime.Plugin, ID: "sticker", Generation: 1},
			Tool: core.ToolBinding{Definition: core.Tool{Name: name, Parameters: map[string]any{"type": "object"}}, Execute: func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
				t.Error("overview executed plugin")
				return core.ToolExecutionResult{}, nil
			}},
			Check: func(context.Context) error { return toolruntime.ErrUnavailable },
		})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	send, steal := register("send_sticker"), register("steal_sticker")
	check(false, false, plain)
	if err := e.EnableStickerPlugin(send, "fixture pairing", func(context.Context, llm.PolicyEvent) (llm.PolicyDecision, error) {
		t.Error("overview invoked plugin policy")
		return llm.PolicyDecision{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	check(true, false, plain)
	setSend(true)
	check(true, true, message.DescriptionWithPolicy("fixture pairing"))
	if model := e.ModelTools(); len(model) != 1 || model[0].Name != "send_message" || model[0].Description != plain {
		t.Fatalf("management status leaked into model permissions: %+v", model)
	}
	send.Dispose()
	check(false, true, plain)
	e.DisableStickerProvider()
	steal.Dispose()
	check(false, true, plain)
	if err := e.RestoreGoStickerProvider(); err != nil {
		t.Fatal(err)
	}
	check(true, true, message.Description())
}
