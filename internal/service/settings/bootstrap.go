package settings

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"

	"connectrpc.com/connect"
	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
)

// InitializeControlToken is a deployment operation. The global settings
// interceptor serializes it with writes, runtime application and rollback.
func (s *Service) InitializeControlToken(ctx context.Context, _ *connect.Request[v1.InitializeControlTokenRequest]) (*connect.Response[v1.InitializeControlTokenResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.config != nil || s.global == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("global settings required"))
	}
	if s.databaseStateError() != nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("management credential state unavailable"))
	}
	if strings.TrimSpace(s.global.Get("MCP_CONTROL_TOKEN")) != "" || strings.TrimSpace(s.global.Get("ADMIN_TOKEN")) != "" {
		return connect.NewResponse(&v1.InitializeControlTokenResponse{Result: &v1.InitializeControlTokenResponse_AlreadyConfigured{AlreadyConfigured: true}}), nil
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("cannot generate control token"))
	}
	token := hex.EncodeToString(random[:])
	write, err := s.updateEnvVarsLocked(ctx, connect.NewRequest(&v1.UpdateEnvVarsRequest{
		Scope: "global", SecretInput: true,
		Updates: []*v1.EnvVar{{Key: "MCP_CONTROL_TOKEN", Value: token, IsSecret: true}},
	}))
	if err != nil || write.Msg.State == "unknown" {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("control token initialization could not be confirmed"))
	}
	if !write.Msg.Success {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("control token initialization failed"))
	}
	res := connect.NewResponse(&v1.InitializeControlTokenResponse{Result: &v1.InitializeControlTokenResponse_Token{Token: token}})
	res.Header().Set("Cache-Control", "no-store")
	return res, nil
}
