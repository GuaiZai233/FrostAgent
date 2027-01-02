package llm

import (
	"context"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

const AgentPluginID = "agent"

// AgentPlugin currently provides the isolated scheduled operation. Each
// activation owns its engine and model dependency, not the instance scope.
type AgentPlugin struct {
	Scope    *runtimescope.Scope
	Security *security.Controller
}

func (p AgentPlugin) newEngine(run *pluginlife.Run) *Engine {
	models := modelservice.ForRun(run)
	return &Engine{
		agentRun: run, Scope: p.Scope, InstanceID: p.Scope.InstanceID(), Security: p.Security,
		Models: models, ModelName: modelservice.Name, Provider: models.Dialogue(120 * time.Second),
	}
}

func (p AgentPlugin) Definition(version string) pluginlife.Definition {
	return pluginlife.Definition{
		ID: AgentPluginID, Version: version, Source: pluginlife.Native,
		ProvidesServices: []string{agentservice.Name}, RequiresServices: []string{modelservice.Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			if p.Scope == nil || p.Scope.Lifetime().Err() != nil || p.Security == nil {
				return pluginlife.ErrOperation
			}
			engine := p.newEngine(run)
			return agentservice.Provide(run, engine.InstanceID, engine.Security, engine.Log(), engine.prepareScheduled)
		},
	}
}
