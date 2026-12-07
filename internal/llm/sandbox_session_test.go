package llm

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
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
		e.TrackSandboxImport(sessionID, time.Hour)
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
		e.TrackSandboxImport(run.SessionID, time.Minute)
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
		e.TrackSandboxImport(id, time.Hour)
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
