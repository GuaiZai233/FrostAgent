package instance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/adapter/wsclient"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
)

func TestSandboxBackendKeepsMissingSandboxNil(t *testing.T) {
	if backend := sandboxBackend(nil); backend != nil {
		t.Fatalf("missing sandbox became a non-nil backend: %#v", backend)
	}
}

type instanceSandbox struct {
	cfg      sandbox.Config
	releases chan<- string
}

func (b instanceSandbox) Health(ctx context.Context) error { return ctx.Err() }
func (b instanceSandbox) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return sandbox.ExecResult{}, err
	}
	return sandbox.ExecResult{Stdout: b.cfg.SessionNamespace + ":" + req.SessionID}, nil
}
func (b instanceSandbox) Release(_ context.Context, session string) error {
	b.releases <- b.cfg.SessionNamespace + ":" + session
	return nil
}

func TestRuntimeSandboxAdapterAndArchiveIsolation(t *testing.T) {
	m := testManager(t)
	cfg := sandbox.Config{Enabled: true, BaseURL: "https://fixture.invalid", SessionNamespace: "fixture", AuthToken: "fixture"}
	manager := sandbox.NewConfigManager(cfg)
	releases := make(chan string, 4)
	build := func(label string) *llm.Engine {
		t.Helper()
		id := create(t, m, label).ID
		item := m.instances[id]
		host := candidateHost(m, item, item.config, true)
		host.sandboxManager = manager
		rt, err := buildRuntime(host, func(b *runtimeBuild) error {
			connection, err := wsclient.Load(b.config.Get, "ONEBOT")
			if err != nil {
				return err
			}
			models, err := newRuntimeModels(b)
			if err != nil {
				return err
			}
			return configureLegacyAgent(b, connection, models, func(config sandbox.Config) sandbox.Backend {
				if config.Owner() != "fixture" {
					t.Errorf("policy owner changed: %s", config.Owner())
				}
				return instanceSandbox{config, releases}
			})
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(rt.Stop)
		rt.Engine.ModelRouter = nil
		rt.Engine.Provider = &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
			if n == 1 {
				call := core.ToolCall{ID: "command", Type: "function", Function: core.ToolCallFunction{Name: "execute_command", Arguments: `{"command":"fixture","session_id":"forged","instance_id":"forged"}`}}
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{call}}}, nil
			}
			last := req.Messages[len(req.Messages)-1]
			if n != 2 || last.Role != core.RoleTool || last.ToolCallID != "command" || !strings.Contains(fmt.Sprint(last.Content), "fixture/"+id+":shared-session") {
				return nil, fmt.Errorf("unexpected sandbox result: %+v", last)
			}
			return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}}, nil
		}}
		return rt.Engine
	}
	a, b := build("sandbox-a"), build("sandbox-b")
	run := llm.RunContext{ActorPlatform: "fixture", ActorUserID: "fixture-actor", SessionID: "shared-session", InstanceID: "untrusted"}
	for _, e := range []*llm.Engine{a, b} {
		result := e.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "fixture"}}, run)
		if result.Error != nil || result.Content != "done" {
			t.Fatalf("dialogue: %+v", result)
		}
	}
	for _, pair := range [][2]*llm.Engine{{a, b}, {b, a}} {
		rows, err := pair[0].ToolHistory.Export(t.Context())
		if err != nil || len(rows) != 1 || rows[0].State != "complete" || !strings.Contains(rows[0].ResultRaw, "fixture/"+pair[0].InstanceID+":shared-session") {
			t.Fatalf("archive: %+v, %v", rows, err)
		}
		if _, err := pair[1].ToolHistory.Read(t.Context(), rows[0].Scope, rows[0].RefID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("cross-instance archive read: %v", err)
		}
	}
	// The engine must receive the dynamic backend itself, not a wrapper
	// interpreted by BindDestination as a fixed, non-revocable destination.
	bound := sandbox.BindDestination(a.SandboxBackend)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := bound.Release(canceled, run.SessionID); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled release: %v", err)
	}
	cfg.BaseURL = "https://replacement.invalid"
	manager.ApplySnapshot(cfg)
	if err := bound.Release(t.Context(), run.SessionID); !errors.Is(err, sandbox.ErrSandboxDestinationChanged) || len(releases) != 0 {
		t.Fatalf("retired release: %v, calls=%d", err, len(releases))
	}
	if err := sandbox.BindDestination(b.SandboxBackend).Release(t.Context(), run.SessionID); err != nil || len(releases) != 1 || <-releases != "fixture/"+b.InstanceID+":"+run.SessionID {
		t.Fatalf("replacement release: %v", err)
	}
}
