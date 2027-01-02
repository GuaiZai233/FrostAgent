//go:build plugins

package pluginpoc

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

func TestManagedRetirementCancelsQueuedAndInFlight(t *testing.T) {
	raw, err := os.ReadFile("../plugins/artifacts/local-upgrade.json")
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := plugins.Verify(plugins.Local, string(raw))
	if err != nil {
		t.Fatal(err)
	}
	var reg toolruntime.Registry
	s := Scope{"instance", "actor", "session", 1}
	var commits atomic.Int32
	cfg := Managed{Config: config(s), GrantsForPackage: pkg.Permissions(), Allowed: func(scope Scope) bool { return scope == s }, Count: func(context.Context, Scope) (string, error) { commits.Add(1); return "1", nil }}
	r, err := StartVerified(t.Context(), &reg, pkg, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	// Pause an actual Cordis request during P1's Bridge recheck, after VM
	// admission but before the one allowed count operation is committed.
	pause := func(context.Context, string) bool {
		if r.Resources().Busy {
			close(entered)
			<-resume
		}
		return true
	}
	call := core.ToolCall{ID: "call", Function: core.ToolCallFunction{Name: "plugin__localdemo__echo", Arguments: `{"text":"hello"}`}}
	invoke := func(policy toolruntime.Policy) <-chan error {
		ctx, snapshot := reg.Snapshot(scopeContext(t.Context(), s), policy)
		inv, ok := snapshot.Bind(call)
		if !ok {
			t.Fatal("missing tool")
		}
		done := make(chan error, 1)
		go func() { _, err := inv.Execute(ctx); done <- err }()
		return done
	}
	first := invoke(pause)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("call never entered bridge")
	}
	busy := r.Resources()
	if !busy.Busy || busy.Calls != 0 || busy.LastDurationMicros != 0 || busy.AllocatedBytes == 0 {
		t.Fatalf("busy snapshot: %+v", busy)
	}
	queued := invoke(nil)
	go r.Close()
	select {
	case <-r.session.stopped:
	case <-time.After(time.Second):
		t.Fatal("retirement blocked behind VM")
	}
	select {
	case err := <-queued:
		if err == nil {
			t.Fatal("queued call succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("queued call not canceled")
	}
	release()
	if err := <-first; err == nil || commits.Load() != 0 {
		t.Fatal("in-flight count committed after retirement", err, commits.Load())
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	after := r.Resources()
	if !busy.Busy || after.Busy || after.Calls != 1 || after.Failures != 1 || after.Cancellations != 1 ||
		after.QuotaExceeded+after.Timeouts != 0 || after.AllocatedBytes <= busy.AllocatedBytes {
		t.Fatalf("queued or retired calls miscounted: %+v -> %+v", busy, after)
	}
}

func TestManagedToolSwitchDuringInvocation(t *testing.T) {
	raw, err := os.ReadFile("../plugins/artifacts/local-upgrade.json")
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := plugins.Verify(plugins.Local, string(raw))
	if err != nil {
		t.Fatal(err)
	}
	const name = "plugin__localdemo__echo"
	var reg toolruntime.Registry
	s := Scope{"instance", "actor", "session", 1}
	var disabled atomic.Bool
	var commits atomic.Int32
	r, err := StartVerified(t.Context(), &reg, pkg, Managed{
		Config: config(s), GrantsForPackage: pkg.Permissions(),
		Allowed:     func(scope Scope) bool { return scope == s },
		ToolEnabled: func(key string) bool { return key == name && !disabled.Load() },
		Count: func(context.Context, Scope) (string, error) {
			commits.Add(1)
			disabled.Store(true) // Already committed; do not return the late result.
			return "1", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for want, phase := range []string{"bridge", "completion"} {
		disabled.Store(false)
		ctx, snapshot := reg.Snapshot(scopeContext(t.Context(), s), func(context.Context, string) bool {
			if phase == "bridge" && r.Resources().Busy {
				disabled.Store(true) // After VM admission, before the count callback.
			}
			return true
		})
		call, ok := snapshot.Bind(core.ToolCall{ID: "call", Function: core.ToolCallFunction{Name: name, Arguments: `{"text":"hello"}`}})
		if !ok {
			t.Fatal("missing tool")
		}
		out, err := call.Execute(ctx)
		if !disabled.Load() || err == nil || out.Content != "" || int(commits.Load()) != want {
			t.Fatalf("%s: output %q, error %v, commits %d", phase, out.Content, err, commits.Load())
		}
	}
}

func TestManagedCanceledCandidateDisposesOnlyItsVM(t *testing.T) {
	raw, err := os.ReadFile("../plugins/artifacts/bundled.json")
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := plugins.Verify(plugins.Bundled, string(raw))
	if err != nil {
		t.Fatal(err)
	}
	var registry toolruntime.Registry
	s := Scope{"instance", "actor", "session", 1}
	cfg := Managed{Config: config(s), GrantsForPackage: pkg.Permissions(), Allowed: func(scope Scope) bool { return scope == s }}
	old, err := StartVerified(t.Context(), &registry, pkg, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	cfg.Generation++
	candidate, err := PrepareVerified(t.Context(), &registry, pkg, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close()
	unpublished := candidate.live
	ctx, view := registry.Snapshot(scopeContext(t.Context(), s), nil)
	name := "plugin__" + pkg.ID() + "__echo"
	if unpublished.active || unpublished.session.vm == nil || !view.Owns(old.handles[name], name) || view.Owns(unpublished.handles[name], name) {
		t.Fatal("candidate acquired authority before publication")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := candidate.Publish(canceled, old); !errors.Is(err, context.Canceled) {
		t.Fatal("published canceled VM", err)
	}
	if unpublished.session.vm != nil || unpublished.active || !view.Available(ctx, name) {
		t.Fatal("candidate cleanup leaked its VM or disturbed the live one")
	}
}

func TestManagedCountReservesResultBytesBeforeCommit(t *testing.T) {
	for _, file := range []string{"local", "local-upgrade"} {
		raw, err := os.ReadFile("../plugins/artifacts/" + file + ".json")
		if err != nil {
			t.Fatal(err)
		}
		pkg, err := plugins.Verify(plugins.Local, string(raw))
		if err != nil {
			t.Fatal(err)
		}
		var reg toolruntime.Registry
		s := Scope{"instance", "actor", "session", 1}
		counter := uint64(8)
		cfg := Managed{Config: config(s), GrantsForPackage: pkg.Permissions(), Allowed: func(scope Scope) bool { return s == scope }, Count: func(context.Context, Scope) (string, error) { counter++; return strconv.FormatUint(counter, 10), nil }}
		r, err := StartVerified(t.Context(), &reg, pkg, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		invoke := func(input string) (string, error) {
			ctx, snapshot := reg.Snapshot(scopeContext(t.Context(), s), nil)
			call, ok := snapshot.Bind(core.ToolCall{ID: "call", Function: core.ToolCallFunction{Name: "plugin__localdemo__echo", Arguments: encode(map[string]string{"text": input})}})
			if !ok {
				t.Fatal("missing tool")
			}
			out, err := call.Execute(ctx)
			return out.Content, err
		}
		if file == "local" {
			for _, text := range []string{strings.Repeat("a", 4096), strings.Repeat("\x00", 4096)} {
				if out, err := invoke(text); err != nil || out != text || counter != 8 {
					t.Fatal(len(out), err, counter)
				}
			}
			continue
		}
		for _, input := range []string{strings.Repeat("a", 4079), strings.Repeat("界", 1359) + "ab", strings.Repeat("a", 4096)} {
			if _, err := invoke(input); err == nil || counter != 8 {
				t.Fatal("counter changed on rejected input", len(input), counter)
			}
		}
		for i, input := range []string{strings.Repeat("a", 4078), strings.Repeat("界", 1359) + "a", strings.Repeat("\x00", 4078)} {
			if i == 2 {
				counter = 1<<53 - 2
			}
			want := input + " #" + strconv.FormatUint(counter+1, 10)
			if out, err := invoke(input); err != nil || out != want || len(out) > 4096 {
				t.Fatal(len(out), len(want), err, counter)
			}
		}
	}
}

func TestVerifiedCountRejectsDuplicateText(t *testing.T) {
	raw, err := os.ReadFile("../plugins/artifacts/local-upgrade.json")
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := plugins.Verify(plugins.Local, string(raw))
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := OpenVerified(t.Context(), pkg, pkg.Permissions())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for _, tc := range []struct {
		name, args, want string
		wantCalls        int
	}{
		{"duplicate", `{"text":"first","text":"second"}`, "", 0},
		{"escaped duplicate", `{"text":"first","te\u0078t":"second"}`, "", 0},
		{"valid escaped text", `{"te\u0078t":"say \"hello\" \u754c"}`, `say "hello" 界 #1`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			payload := encode(map[string]string{"name": "echo", "args": tc.args})
			out, err := s.Call(t.Context(), "invoke", payload, func(_ context.Context, method, payload string) (string, error) {
				if method != plugins.Count || payload != "" {
					t.Errorf("unexpected bridge request %q %q", method, payload)
					return "", ErrDenied
				}
				calls++
				return "1", nil
			})
			if out != tc.want || calls != tc.wantCalls || (err == nil) != (tc.wantCalls > 0) {
				t.Fatalf("result %q, err %v, count calls %d; want %q and %d count calls", out, err, calls, tc.want, tc.wantCalls)
			}
		})
	}
}

func TestManagedCordis(t *testing.T) {
	for _, tc := range []struct {
		id, file, output string
		calls            int
	}{{plugins.Bundled, "bundled", "hello", 0}, {plugins.Local, "local", "hello", 0}, {plugins.Local, "local-upgrade", "hello #7", 1}} {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile("../plugins/artifacts/" + tc.file + ".json")
			if err != nil {
				t.Fatal(err)
			}
			pkg, err := plugins.Verify(tc.id, string(raw))
			if err != nil {
				t.Fatal(err)
			}
			s := Scope{"instance", "actor", "session", 1}
			calls := 0
			cfg := Managed{Config: config(s), Allowed: func(live Scope) bool { return live == s }, Count: func(context.Context, Scope) (string, error) { calls++; return "7", nil }}
			var reg toolruntime.Registry
			if _, err := StartVerified(t.Context(), &reg, pkg, cfg); !errors.Is(err, ErrDenied) {
				t.Fatal("implicit grant", err)
			}
			cfg.GrantsForPackage = pkg.Permissions()
			r, err := StartVerified(t.Context(), &reg, pkg, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			other := s
			other.Session = "other"
			if _, snap := reg.Snapshot(scopeContext(t.Context(), other), nil); len(snap.Tools()) != 0 {
				t.Fatal("cross-session tool")
			}
			ctx, snap := reg.Snapshot(scopeContext(t.Context(), s), nil)
			inv, ok := snap.Bind(core.ToolCall{ID: "call", Function: core.ToolCallFunction{Name: "plugin__" + tc.id + "__echo", Arguments: `{"text":"hello"}`}})
			if !ok {
				t.Fatal("missing tool")
			}
			out, err := inv.Execute(ctx)
			if err != nil || out.Content != tc.output || calls != tc.calls {
				t.Fatal(out, err, calls)
			}
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			if _, snap := reg.Snapshot(ctx, nil); len(snap.Tools()) != 0 {
				t.Fatal("stale tool")
			}
		})
	}
}

func TestManagedFailedSwapDrainsOutsidePublicationLocks(t *testing.T) {
	raw, err := os.ReadFile("../plugins/artifacts/bundled.json")
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := plugins.Verify(plugins.Bundled, string(raw))
	if err != nil {
		t.Fatal(err)
	}
	graph := pluginlife.New(t.Context(), nil)
	defer graph.Close()
	var registry toolruntime.Registry
	scope := Scope{"instance", "actor", "session", 1}
	cfg := Managed{Config: config(scope), GrantsForPackage: pkg.Permissions(), Allowed: func(s Scope) bool { return s == scope }}
	var live, unpublished *Runtime
	started := make(chan struct{})
	d := pluginlife.Definition{ID: pkg.ID(), Version: pkg.Version(), Source: pluginlife.Bundled, Activate: func(ctx context.Context, run *pluginlife.Run) error {
		cfg.Generation = run.Generation
		candidate, err := PrepareVerified(ctx, &registry, pkg, cfg)
		if err != nil {
			return err
		}
		owned := candidate.live
		if live != nil {
			unpublished = owned
		}
		run.Own(func() error {
			if candidate.live != nil {
				return candidate.Close()
			}
			return owned.Close()
		})
		return run.Stage(func(ctx context.Context, prior *pluginlife.Run) error {
			if prior != nil {
				close(started)
			}
			next, err := candidate.TryPublish(ctx, live)
			if err == nil {
				live = next
			}
			return err
		}, nil)
	}}
	if err := graph.Register(t.Context(), d, true); err != nil {
		t.Fatal(err)
	}
	generation, _ := graph.Status(d.ID)
	pending, err := graph.Prepare(t.Context(), d.ID, generation.Generation)
	if err != nil {
		t.Fatal(err)
	}
	// Pin the old commit and the candidate VM gate independently. Cancellation
	// after the graph check but before the registry swap forces a publish error.
	old := live
	old.mu.Lock()
	unpublished.session.gate <- struct{}{}
	release := sync.OnceFunc(func() { <-unpublished.session.gate })
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var host sync.Mutex
	host.Lock()
	done := make(chan error, 1)
	go func() { done <- pending.CommitLocked(ctx, host.Unlock) }()
	<-started
	cancel()
	old.mu.Unlock()
	select {
	case <-unpublished.session.stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("candidate was not retired")
	}
	unlocked := host.TryLock()
	if unlocked {
		host.Unlock()
	}
	neighbor := make(chan error, 1)
	go func() {
		neighbor <- graph.Register(t.Context(), pluginlife.Definition{ID: "neighbor", Source: pluginlife.Native, Version: "1", Activate: func(context.Context, *pluginlife.Run) error { return nil }}, true)
	}()
	select {
	case err := <-neighbor:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(time.Second):
		t.Error("unrelated slot blocked by candidate disposal")
	}
	if !unlocked {
		t.Error("candidate disposal retained host lock")
	}
	release()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if old != live || !old.active || unpublished.session.vm != nil {
		t.Fatal("failed swap leaked or damaged the active VM")
	}
}
