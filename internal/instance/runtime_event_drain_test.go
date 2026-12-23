package instance

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/events"
	"github.com/GuaiZai233/FrostAgent/internal/observation"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

func TestRuntimeAssemblyDrainsEventCallbacksBeforeModuleClose(t *testing.T) {
	for _, mode := range []string{"serial", "emit"} {
		t.Run(mode, func(t *testing.T) {
			scope := runtimescope.New(nil, nil, nil)
			assembly := &runtimeAssembly{
				scope:    scope,
				eventHub: events.New(scope),
				events:   observation.New(scope),
			}
			entered := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			finished := make(chan struct{})
			closed := make(chan struct{})
			assembly.modules = []moduleInstance{{
				name: "fixture", state: moduleActive,
				closers: []func() error{func() error { close(closed); return nil }},
			}}
			assembly.eventHub.Start()
			if _, err := assembly.eventHub.Subscribe("fixture", "job", func(ctx context.Context, _ *events.Call) (any, error) {
				close(entered)
				<-ctx.Done()
				<-release
				close(finished)
				return nil, nil
			}, false); err != nil {
				t.Fatal(err)
			}
			dispatchDone := make(chan struct{})
			if mode == "serial" {
				go func() {
					_, _ = assembly.eventHub.Serial(t.Context(), "job")
					close(dispatchDone)
				}()
			} else {
				assembly.eventHub.Emit(t.Context(), "job")
				close(dispatchDone)
			}
			<-entered
			closeDone := make(chan struct{})
			go func() {
				_ = assembly.Close()
				close(closeDone)
			}()
			select {
			case <-closed:
				t.Fatal("module closed while an event listener still used module resources")
			case <-closeDone:
				t.Fatal("assembly.Close returned before the listener finished cleanup")
			case <-time.After(150 * time.Millisecond):
			}
			unblock()
			select {
			case <-finished:
			case <-time.After(3 * time.Second):
				t.Fatal("listener did not finish")
			}
			select {
			case <-closeDone:
			case <-time.After(3 * time.Second):
				t.Fatal("assembly.Close did not drain the listener")
			}
			select {
			case <-closed:
			default:
				t.Fatal("module closer did not run after drain")
			}
			select {
			case <-dispatchDone:
			case <-time.After(3 * time.Second):
				t.Fatal("dispatch did not return")
			}
		})
	}
}
