package balancequery

import (
	"context"
	"errors"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// The optional reference service is independent of model inference. A model
// replacement inherits neither these operations nor the saved credential.
const ReferenceService = "balance-reference"

type Provider struct {
	ID, DisplayName, BaseURL string
	Available                bool
}

// References is the administrator's view of published credentials. Callers
// can validate and execute a same-origin request, never retrieve the key.
type References interface {
	BalanceProviders(context.Context) []Provider
	BalanceRequest(context.Context, Config, bool) (string, error)
}

var ErrProviderUnavailable = errors.New("请选择已启用且已配置 API Key 的 Provider")

// Only a native balance handler can supply this input. A JSON operation cannot
// supply a template, select a credential or intercept a configured request.
type referenceRequest struct {
	config  Config
	execute bool
}

func (referenceRequest) MarshalJSON() ([]byte, error) { return nil, pluginlife.ErrOperation }

type referenceResult struct{ body string }

func ProvideReferences(run *pluginlife.Run, resolve func(context.Context, string) (ProviderCredential, error)) error {
	return run.ProvideService(ReferenceService, map[string]pluginlife.Handler{
		"request": func(ctx context.Context, input any) (any, error) {
			req, ok := input.(referenceRequest)
			if !ok {
				return nil, pluginlife.ErrOperation
			}
			body, err := RequestWithProvider(ctx, req.config, req.execute, resolve)
			return referenceResult{body}, err
		},
	})
}

func RequestWithProvider(ctx context.Context, cfg Config, execute bool, resolve func(context.Context, string) (ProviderCredential, error)) (string, error) {
	if cfg.ProviderID == "" || cfg.APIKey != "" || resolve == nil {
		return "", ErrProviderUnavailable
	}
	cred, err := resolve(ctx, cfg.ProviderID)
	if err != nil || cred.APIKey == "" {
		return "", ErrProviderUnavailable
	}
	if !SameOrigin(cfg.Curl, cred.BaseURL) {
		return "", errors.New("请求地址与所选 Provider 端点不一致，Provider Key 不会发送到该地址")
	}
	cfg.APIKey, cfg.ProviderID = cred.APIKey, ""
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	if !execute {
		return "", nil
	}
	return Execute(ctx, cfg)
}

// ConfiguredRequest loads the template once. Manual and keyless balances need
// no model provider. A referenced request pins its owner through HTTP completion.
func ConfiguredRequest(ctx context.Context, run *pluginlife.Run, get func(string) string, execute bool) (string, error) {
	invalid := errors.New("额度查询配置无效，请联系管理员")
	cfg, err := Load(get)
	if err != nil {
		return "", invalid
	}
	if cfg.ProviderID == "" {
		if execute {
			return Execute(ctx, cfg)
		}
		if cfg.APIKey == "" && !cfg.Keyless || cfg.Validate() != nil {
			return "", invalid
		}
		return "", nil
	}
	if cfg.APIKey != "" {
		return "", invalid
	}
	value, err := run.ServiceByName(ReferenceService).CallOperation(ctx, "request", referenceRequest{cfg, execute})
	result, ok := value.(referenceResult)
	if !ok || err != nil {
		return "", invalid
	}
	return result.body, nil
}
