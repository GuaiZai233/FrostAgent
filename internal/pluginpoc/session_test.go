package pluginpoc

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

const multiToolDispatch = `(async (wire, send) => {
 const { protocolVersion, requestId, method, payload } = JSON.parse(wire);
 const reply = (data) => JSON.stringify({protocolVersion, requestId, ok: true, data});
 if (method === 'stop') return reply('disposed');
 if (method === 'start') {
   const tool = (name, description, properties) => ({
     name, description, parameters: {type: 'object', properties, additionalProperties: false}
   });
   return reply(JSON.stringify({tools: [
     tool('multiply', 'Multiply two integers', {left: {type: 'integer'}, right: {type: 'integer'}}),
     tool('initials', 'Return initials', {words: {type: 'array', items: {type: 'string'}}}),
   ], subscriptions: ['summary'], metadata: {title: 'Test catalog'}}));
 }
 const input = JSON.parse(payload);
 if (method === 'subscribe' && input.name === 'summary') return reply(String(input.event.size));
 if (method !== 'invoke') throw Error();
 const args = JSON.parse(input.args);
 if (input.name === 'multiply') return reply(String(args.left * args.right));
 if (input.name === 'initials') {
   const text = args.words.map((word) => word[0]).join('');
   if (!args.operation) return reply(text);
   const raw = send(JSON.stringify({protocolVersion, requestId, method: args.operation, payload: text}));
   const res = JSON.parse(raw);
   return reply(res.ok ? res.data : 'guest swallowed the rejection');
 }
 return reply('undeclared tool ran');
})`

func TestSessionFaultAfterCommitDoesNotReplay(t *testing.T) {
	source := strings.Replace(multiToolDispatch, "const res = JSON.parse(raw);", "throw Error();", 1)
	s, _, err := openDeclaredSession(t.Context(), source, []string{"fixture.commit"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	calls, faults := 0, 0
	checks := dispatchChecks{fault: func(error) { faults++ }}
	payload := `{"name":"initials","args":"{\"words\":[\"fixture\"],\"operation\":\"fixture.commit\"}"}`
	_, err = s.invoke(t.Context(), payload, sessionLimits, checks, func(context.Context, string, string) (string, error) { return "", ErrDenied }, false)
	if err == nil || faults != 0 {
		t.Fatal("bridge rejection retired a VM", err, faults)
	}
	_, err = s.invoke(t.Context(), payload, sessionLimits, checks, func(context.Context, string, string) (string, error) { calls++; return "done", nil }, false)
	if !errors.Is(err, ErrRuntime) || calls != 1 || faults != 1 {
		t.Fatal("lost fault or replayed commit", err, calls, faults)
	}
}

func TestManagedRoutesDeclaredToolsAndReplacesGroup(t *testing.T) {
	var registry toolruntime.Registry
	scope := Scope{"instance", "actor", "session", 1}
	prepare := func(generation uint64) *Candidate {
		t.Helper()
		s, d, err := openDeclaredSession(t.Context(), multiToolDispatch, nil)
		if err != nil {
			t.Fatal(err)
		}
		cfg := config(scope)
		cfg.Generation = generation
		r := &Runtime{session: s, config: cfg, allowed: func(s Scope) bool { return s == scope },
			owner: toolruntime.Owner{Source: toolruntime.Plugin, ID: "example", Generation: generation}}
		candidate, err := r.prepare(&registry, d.Tools)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = candidate.Close(); _ = r.Close() })
		return candidate
	}
	ctx := scopeContext(t.Context(), scope)
	old, err := prepare(1).Publish(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	candidate := prepare(2)
	oldCtx, oldView := registry.Snapshot(ctx, nil)
	const multiply, initials = "plugin__example__multiply", "plugin__example__initials"
	tools := oldView.Tools()
	if len(tools) != 2 || tools[0].Name != initials || tools[0].Description != "Return initials" ||
		tools[1].Name != multiply || tools[1].Parameters["properties"].(map[string]any)["right"].(map[string]any)["type"] != "integer" {
		t.Fatalf("catalog did not use declared definitions: %+v", tools)
	}
	for _, tc := range []struct{ name, args, want string }{
		{multiply, `{"left":6,"right":7}`, "42"},
		{initials, `{"words":["Frost","Agent"]}`, "FA"},
	} {
		call, ok := oldView.Bind(core.ToolCall{Function: core.ToolCallFunction{Name: tc.name, Arguments: tc.args}})
		if !ok {
			t.Fatal(tc.name)
		}
		if out, err := call.Execute(oldCtx); err != nil || out.Content != tc.want {
			t.Fatalf("%s: %+v %v", tc.name, out, err)
		}
	}
	next, err := candidate.Publish(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	nextCtx, nextView := registry.Snapshot(ctx, nil)
	for _, name := range []string{initials, multiply} {
		if oldView.Available(oldCtx, name) || !nextView.Owns(next.handles[name], name) || !nextView.Available(nextCtx, name) {
			t.Fatalf("handoff lost or retained registration %s", name)
		}
	}
}

func TestSessionEnforcesDeclaredOperations(t *testing.T) {
	grants := []string{"demo.echo"}
	s, d, err := openDeclaredSession(t.Context(), multiToolDispatch, grants)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !slices.Equal(d.Subscriptions, []string{"summary"}) || string(d.Metadata) != `{"title":"Test catalog"}` {
		t.Fatalf("declaration: %+v", d)
	}
	// The returned catalog and input slice cannot mutate the live allowlists.
	d.Subscriptions[0], d.Tools[0].Name, grants[0] = "ignored", "undeclared", "demo.count"
	calls := 0
	bridge := func(_ context.Context, method, payload string) (string, error) {
		calls++
		if method != "demo.echo" || payload != "FA" {
			t.Errorf("unexpected bridge request %s %q", method, payload)
		}
		return payload, nil
	}
	ctx := t.Context()
	for _, tc := range []struct {
		method, payload string
		bridge          Bridge
		err             error
	}{
		{"ignored", `{}`, nil, ErrInvalid},
		{"summary", `[]`, nil, ErrInvalid},
		{"summary", `{"size":7}`, bridge, ErrDenied},
		{"invoke", `{"name":"undeclared","args":"{}"}`, bridge, ErrDenied},
		{"invoke", `{"name":"multiply","args":"{}","name":"undeclared"}`, bridge, ErrInvalid},
	} {
		if out, err := s.Call(ctx, tc.method, tc.payload, tc.bridge); !errors.Is(err, tc.err) || out != "" {
			t.Fatalf("%s %s admitted: %q %v", tc.method, tc.payload, out, err)
		}
	}
	if s.Resources().Calls != 0 || calls != 0 {
		t.Fatal("a rejected host call reached the VM")
	}
	if out, err := s.Call(ctx, "summary", `{"size":7}`, nil); err != nil || out != "7" {
		t.Fatal("subscription", out, err)
	}
	for _, method := range []string{"demo.count", "demo.echo"} {
		args := encode(map[string]any{"operation": method, "words": []string{"Frost", "Agent"}})
		payload := encode(map[string]string{"name": "initials", "args": args})
		out, err := s.Call(ctx, "invoke", payload, bridge)
		if method == "demo.count" && (!errors.Is(err, ErrDenied) || out != "" || calls != 0) ||
			method == "demo.echo" && (err != nil || out != "FA" || calls != 1) {
			t.Fatalf("%s: %q %v (bridge calls %d)", method, out, err, calls)
		}
	}
}

func TestSessionManagedHostRejectionPreservesSafeCause(t *testing.T) {
	source := strings.Replace(multiToolDispatch, "const res = JSON.parse(raw);", "throw Error();", 1)
	s, _, err := openDeclaredSession(t.Context(), source, []string{"fixture.cancel"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	payload := `{"name":"initials","args":"{\"words\":[\"fixture\"],\"operation\":\"fixture.cancel\"}"}`
	for _, tc := range []struct {
		name     string
		rejected error
		want     error
	}{
		{"canceled", context.Canceled, context.Canceled},
		{"deadline", context.DeadlineExceeded, context.DeadlineExceeded},
		{"denied", ErrDenied, ErrDenied},
		{"quota", ErrQuota, ErrQuota},
		{"internal", errors.New("SYNTHETIC_SQL_DETAIL"), ErrRuntime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faults := 0
			checks := dispatchChecks{fault: func(error) { faults++ }}
			_, err := s.invoke(t.Context(), payload, sessionLimits, checks, func(context.Context, string, string) (string, error) {
				return "", tc.rejected
			}, false)
			if !errors.Is(err, tc.want) || faults != 0 || strings.Contains(err.Error(), "SYNTHETIC_SQL_DETAIL") {
				t.Fatalf("host rejection mapped to %v, want %v, faults=%d", err, tc.want, faults)
			}
		})
	}
}

func TestSessionManagedHostInternalRejectionIsRedactedWhenSwallowed(t *testing.T) {
	s, _, err := openDeclaredSession(t.Context(), multiToolDispatch, []string{"fixture.fail"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	payload := `{"name":"initials","args":"{\"words\":[\"fixture\"],\"operation\":\"fixture.fail\"}"}`
	faults := 0
	checks := dispatchChecks{fault: func(error) { faults++ }}
	_, err = s.invoke(t.Context(), payload, sessionLimits, checks, func(context.Context, string, string) (string, error) {
		return "", errors.New("SYNTHETIC_SQL_DETAIL")
	}, false)
	if !errors.Is(err, ErrRuntime) || faults != 0 || strings.Contains(err.Error(), "SYNTHETIC_SQL_DETAIL") {
		t.Fatalf("swallowed host detail result=%v faults=%d", err, faults)
	}
}

func TestSessionStickerHostRejectionOutranksVMFailure(t *testing.T) {
	source := strings.Replace(multiToolDispatch, "const res = JSON.parse(raw);", "throw Error();", 1)
	s, _, err := openDeclaredSession(t.Context(), source, []string{"fixture.sticker"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	payload := `{"name":"initials","args":"{\"words\":[\"fixture\"],\"operation\":\"fixture.sticker\"}"}`
	for _, tc := range []struct {
		name     string
		rejected error
	}{
		{"denied", ErrDenied},
		{"canceled", context.Canceled},
		{"host detail", errors.New("SYNTHETIC_STICKER_HOST_REJECTION")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, faults := 0, 0
			checks := dispatchChecks{fault: func(error) { faults++ }}
			out, err := s.invoke(t.Context(), payload, sessionLimits, checks, func(context.Context, string, string) (string, error) {
				calls++
				return "", tc.rejected
			}, true)
			if !errors.Is(err, tc.rejected) || errors.Is(err, ErrRuntime) || out != "" || calls != 1 || faults != 0 {
				t.Fatalf("sticker rejection priority: out=%q err=%v calls=%d faults=%d", out, err, calls, faults)
			}
		})
	}
}
