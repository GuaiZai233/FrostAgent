package tools

import (
	"context"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// The console keeps a stable view. Model calls always use the specific run
// whose registrations were published together for their request.
type nativeToolBinding struct {
	run   *pluginlife.Run
	group *toolruntime.PluginGroup
}

type nativeTools struct {
	current atomic.Pointer[nativeToolBinding]
}

func (p *nativeTools) run() *pluginlife.Run {
	if live := p.current.Load(); live != nil {
		return live.run
	}
	return nil
}

func (p *nativeTools) stage(engine *llm.Engine, run *pluginlife.Run, tools ...llm.ToolExecutor) error {
	group, err := engine.PrepareNativeTools(run.ID(), run.Generation, tools...)
	if err != nil {
		return err
	}
	next := &nativeToolBinding{run: run, group: group}
	if err := run.Own(func() error {
		p.current.CompareAndSwap(next, nil)
		group.Dispose()
		return nil
	}); err != nil {
		group.Dispose()
		return err
	}
	return run.Stage(func(ctx context.Context, old *pluginlife.Run) error {
		var previous []toolruntime.Handle
		if old != nil {
			before := p.current.Load()
			if before == nil || before.run != old {
				return pluginlife.ErrConflict
			}
			previous = before.group.Handles()
		}
		return group.Publish(ctx, previous, func() { p.current.Store(next) })
	}, nil)
}
