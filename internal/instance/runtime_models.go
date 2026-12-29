package instance

import (
	"fmt"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
)

type runtimeModels struct {
	client *modelservice.Client
	usage  *tokenusage.Store
	vision core.LLMProvider
}

// initRuntimeModels installs model bindings independently of the legacy consumer.
func initRuntimeModels(d *runtimeBuild) {
	usage, err := tokenusage.New(d.db, d.instanceID, "")
	if err != nil {
		d.Scope.Log().Error(logs.SYSTEM, fmt.Sprintf("Token 用量无法读取，统计暂不可用: %v", err))
	}
	client := &modelservice.Client{}
	d.models = &runtimeModels{client: client, usage: usage, vision: client.Vision()}
	if d.enabled && d.securityController != nil {
		// Always install the classifier. Missing model service must fail closed.
		timeout := resolveSecurityGatewayTimeout(d.Scope, security.DefaultClassifierTimeout)
		d.classifier = security.NewLLMClassifier(client.Dialogue(timeout), modelservice.Name, timeout)
	}
}
