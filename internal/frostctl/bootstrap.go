package frostctl

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"runtime"

	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

type bootstrapInitResult struct {
	Token string `json:"token"`
}

func executeBootstrap(ctx context.Context, c *client) (any, error) {
	const path = "/frostagent.v1.SettingsService/InitializeControlToken"
	resp, err := c.request(ctx, "POST", path, struct{}{}, true)
	if err != nil {
		// Diagnostics for this RPC must never include server-supplied values.
		var failure *commandError
		if errors.As(err, &failure) {
			failure.Correlation = nil
		}
		return nil, err
	}
	defer resp.Body.Close()
	var result v1.InitializeControlTokenResponse
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err == nil && len(body) <= 4096 && protojson.Unmarshal(body, &result) == nil {
		if result.GetAlreadyConfigured() {
			reset := `printf '%s\n' 'Your_Token_Here' | frostctl config secret set MCP_CONTROL_TOKEN --scope global --stdin`
			if runtime.GOOS == "windows" {
				reset = `"Your_Token_Here" | .\bin\frostctl.exe config secret set MCP_CONTROL_TOKEN --scope global --stdin`
			}
			return nil, &commandError{Code: "already_configured", Status: "failed", Message: "CONTROL_TOKEN is already configured. Running the initialization command now will have no effect and will not change the existing token.\nTo reset the token, run the following command on the backend host:\n" + reset}
		}
		token := result.GetToken()
		if _, err := hex.DecodeString(token); err == nil && len(token) == 64 {
			return bootstrapInitResult{Token: token}, nil
		}
	}
	return nil, c.failure("invalid_response", "control token initialization could not be confirmed", "unknown", path, nil)
}
