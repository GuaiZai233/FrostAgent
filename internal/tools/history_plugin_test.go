package tools

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

func TestHistoryBindingDrainsAndDropsLateResult(t *testing.T) {
	graph := pluginlife.New(t.Context(), nil)
	defer graph.Close()
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	query := Tool{executeContext: func(ctx context.Context, _ string) (string, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		return "late private result", nil
	}}
	var reader Tool
	def := pluginlife.Definition{ID: "fixture-reader", Source: pluginlife.Native, Version: "1", Activate: func(_ context.Context, r *pluginlife.Run) error {
		reader = historyBinding(&llm.Engine{}, query, func() *pluginlife.Run { return r })
		return nil
	}}
	if err := graph.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	old := reader
	done := make(chan error, 1)
	go func() {
		out, err := old.ExecuteContext(t.Context(), "{}")
		if out != "" {
			t.Error("returned a result from a retired run")
		}
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("query never entered")
	}
	disabled := make(chan error, 1)
	go func() { disabled <- graph.Disable(def.ID) }()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("retirement did not cancel the reader")
	}
	select {
	case <-disabled:
		t.Fatal("disable returned before the reader drained")
	default:
	}
	close(release)
	if err := <-done; !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Fatalf("late result: %v", err)
	}
	if err := <-disabled; err != nil {
		t.Fatal(err)
	}
	if err := graph.Enable(t.Context(), def.ID); err != nil {
		t.Fatal(err)
	}
	if out, err := old.ExecuteResult(t.Context(), "{}"); !errors.Is(err, toolruntime.ErrUnavailable) || out.Content != "" {
		t.Fatalf("old reader became callable: %+v %v", out, err)
	}
}
