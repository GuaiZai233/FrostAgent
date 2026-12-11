package llm

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
)

type sandboxReleaseFixture struct {
	release func(context.Context, string) error
}

func (sandboxReleaseFixture) Exec(context.Context, sandbox.ExecRequest) (sandbox.ExecResult, error) {
	code := 0
	return sandbox.ExecResult{ExitCode: &code}, nil
}

func (sandboxReleaseFixture) Health(context.Context) error { return nil }

func (b sandboxReleaseFixture) Release(ctx context.Context, id string) error {
	return b.release(ctx, id)
}

func TestSandboxReleaseWaitsForInterruptedTool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const sessionID = "private:fixture"
		var released bool
		e := &Engine{SandboxBackend: sandboxReleaseFixture{release: func(_ context.Context, id string) error {
			if id != sessionID {
				t.Errorf("released session %q, want %q", id, sessionID)
			}
			released = true
			return nil
		}}}
		turnUse := e.ReserveSandboxSession(sessionID)
		e.TrackSandboxImport(sessionID, sandbox.BindDestination(e.SandboxBackend), time.Hour)
		started, finish := make(chan struct{}), make(chan struct{})
		tool := injectionTool{"execute_command", func() (string, error) {
			close(started)
			<-finish
			return "done", nil
		}}
		ctx, cancel := context.WithCancel(WithRunContext(context.Background(), RunContext{SessionID: sessionID}))
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := e.executeInterruptibleTool(ctx, tool, ToolCall{Function: ToolCallFunction{Name: tool.Name()}})
			result <- err
		}()
		<-started
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Errorf("interrupted tool returned %v", err)
		}
		turnUse.Done()
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		if released {
			t.Error("sandbox released while the tool was still executing")
		}
		close(finish)
		synctest.Wait()
		time.Sleep(time.Hour)
		synctest.Wait()
		if !released {
			t.Error("sandbox was not released after the tool finished")
		}
	})
}

func TestSandboxReleaseWaitsForDetachedSubagentDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
			return textResponse("done"), nil
		})
		e, _, run, _ := dispatchFixture(t, provider)
		var released bool
		e.SandboxBackend = sandboxReleaseFixture{release: func(context.Context, string) error {
			released = true
			return nil
		}}
		delivery, finish := make(chan struct{}), make(chan struct{})
		run.SubagentCompletion = func(ctx context.Context, _ SubagentTicket, _ SubagentReport, _ *BillingRunState) {
			close(delivery)
			select {
			case <-finish:
			case <-ctx.Done():
			}
		}
		turnUse := e.ReserveSandboxSession(run.SessionID)
		e.TrackSandboxImport(run.SessionID, sandbox.BindDestination(e.SandboxBackend), time.Minute)
		ctx := WithRunContext(context.Background(), run)
		dispatchAndReceiveTickets(t, e, ctx, dispatchTasks("fixture task"))
		turnUse.Done()
		receiveInjection(t, delivery)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if released {
			t.Error("sandbox released while the detached task still owned it")
		}
		close(finish)
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		if !released {
			t.Error("sandbox was not released after detached task delivery")
		}
	})
}

func TestSandboxReleaseFailureWaitsForAnotherUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const id = "private:fixture"
		var attempts atomic.Int32
		e := &Engine{SandboxBackend: sandboxReleaseFixture{release: func(context.Context, string) error {
			attempts.Add(1)
			return errors.New("synthetic outage")
		}}}
		use := e.ReserveSandboxSession(id)
		e.TrackSandboxImport(id, sandbox.BindDestination(e.SandboxBackend), time.Hour)
		use.Done()
		time.Sleep(3 * time.Hour)
		synctest.Wait()
		if n := attempts.Load(); n != 1 {
			t.Fatalf("release attempts during first idle window = %d, want 1", n)
		}

		use = e.ReserveSandboxSession(id)
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		if n := attempts.Load(); n != 1 {
			t.Fatalf("release attempts while active = %d, want 1", n)
		}
		use.Done()
		time.Sleep(time.Hour - time.Minute)
		synctest.Wait()
		if n := attempts.Load(); n != 1 {
			t.Fatalf("release attempted before the new idle window elapsed: %d", n)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if n := attempts.Load(); n != 2 {
			t.Fatalf("release attempts after subsequent use = %d, want 2", n)
		}
	})
}

func TestSandboxReleaseKeepsCurrentImportWhenRetiredImportFinishesLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const id = "private:fixture"
		cfg := sandbox.Config{
			Enabled: true, BaseURL: "https://original.invalid", SessionNamespace: "fixture", AuthToken: "fixture-token",
		}
		manager := sandbox.NewConfigManager(cfg)
		var released []string
		dynamic := sandbox.NewDynamicBackend(manager.Get, func(cfg sandbox.Config) sandbox.Backend {
			return sandboxReleaseFixture{release: func(context.Context, string) error {
				released = append(released, cfg.BaseURL)
				return nil
			}}
		})
		e := &Engine{SandboxBackend: dynamic}
		oldUse := e.ReserveSandboxSession(id)
		oldDestination := sandbox.BindDestination(dynamic)

		cfg.BaseURL = "https://replacement.invalid"
		manager.ApplySnapshot(cfg)
		newUse := e.ReserveSandboxSession(id)
		e.TrackSandboxImport(id, sandbox.BindDestination(dynamic), time.Hour)
		newUse.Done()
		e.TrackSandboxImport(id, oldDestination, time.Hour)
		oldUse.Done()

		time.Sleep(time.Hour)
		synctest.Wait()
		if len(released) != 1 || released[0] != cfg.BaseURL {
			t.Fatalf("cleanup after overlapping imports = %v, want [%s]", released, cfg.BaseURL)
		}
	})
}

func TestSandboxReleaseRuntimeCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const pending, failed, releasing = "private:pending", "private:failed", "private:releasing"
		scope := runtimescope.New(nil, nil, nil)
		started, finish := make(chan struct{}), make(chan struct{})
		defer scope.Cancel()
		defer close(finish)
		var attempts []string
		e := &Engine{Scope: scope, SandboxBackend: sandboxReleaseFixture{release: func(ctx context.Context, id string) error {
			attempts = append(attempts, id)
			if id == releasing {
				close(started)
				<-ctx.Done()
				<-finish
				return ctx.Err()
			}
			return errors.New("synthetic outage")
		}}}
		for _, session := range []struct {
			id      string
			idleFor time.Duration
		}{{failed, time.Minute}, {releasing, 2 * time.Minute}, {pending, time.Hour}} {
			use := e.ReserveSandboxSession(session.id)
			e.TrackSandboxImport(session.id, sandbox.BindDestination(e.SandboxBackend), session.idleFor)
			use.Done()
		}
		<-started
		next := e.ReserveSandboxSession(releasing)
		ready := make(chan bool, 1)
		go func() { ready <- next.Wait(context.Background()) }()
		synctest.Wait()
		if len(ready) != 0 {
			t.Fatal("waiter admitted during release")
		}

		scope.Cancel()
		synctest.Wait()
		select {
		case admitted := <-ready:
			if admitted {
				t.Error("waiter admitted after runtime cancellation")
			}
		default:
			t.Fatal("runtime cancellation did not unblock the waiter")
		}
		next.Done()
		stopped := e.ReserveSandboxSession(pending)
		if stopped.Wait(context.Background()) {
			t.Error("new reservation admitted after runtime cancellation")
		}
		stopped.Done()
		time.Sleep(time.Hour)
		synctest.Wait()
		if len(attempts) != 2 || attempts[0] != failed || attempts[1] != releasing {
			t.Errorf("release attempts = %v, want [%s %s]", attempts, failed, releasing)
		}
		e.sandboxSessions.mu.Lock()
		defer e.sandboxSessions.mu.Unlock()
		if len(e.sandboxSessions.sessions) != 0 {
			t.Error("runtime retained release tracking after cancellation")
		}
	})
}

func TestSandboxReleaseOrdersNewUseAfterRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const id = "private:fixture"
		started, finish := make(chan struct{}), make(chan struct{})
		e := &Engine{SandboxBackend: sandboxReleaseFixture{release: func(ctx context.Context, _ string) error {
			close(started)
			select {
			case <-finish:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}}
		use := e.ReserveSandboxSession(id)
		e.TrackSandboxImport(id, sandbox.BindDestination(e.SandboxBackend), time.Hour)
		use.Done()
		<-started

		ready := make(chan bool, 1)
		next := e.ReserveSandboxSession(id)
		defer next.Done()
		go func() { ready <- next.Wait(context.Background()) }()
		synctest.Wait()
		if len(ready) != 0 {
			t.Error("new use started while release was in progress")
		}
		other := e.ReserveSandboxSession("private:other")
		if !other.Wait(context.Background()) {
			t.Error("unrelated session could not start")
		}
		other.Done()
		close(finish)
		if !<-ready {
			t.Error("new use was not admitted after release finished")
		}
	})
}
