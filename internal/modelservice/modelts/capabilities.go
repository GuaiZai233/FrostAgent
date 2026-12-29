//go:build plugins

package modelts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
)

// Config belongs to the controlled guest. The approved endpoint is fixed for
// this grant. Changing origins requires a new explicit grant.
type Config struct {
	Endpoint string `json:"endpoint"`
	APIKey   string `json:"api_key"`
	Model    string `json:"model"`
}

type configSnapshot struct {
	Config
	Revision    int64  `json:"revision"`
	Fingerprint string `json:"embedding_fingerprint"`
}

type invocation struct {
	owner   pluginpoc.CapabilityIdentity
	config  configSnapshot
	network *pluginpoc.HTTPCall
	emit    func(context.Context, string) error
}

// Capabilities services only the pinned artifact and only after CapabilityGate
// has checked the individual capability grant and active generation.
type Capabilities struct {
	owner   pluginpoc.ExtensionIdentity
	gate    *pluginpoc.CapabilityGate
	mu      sync.Mutex
	current configSnapshot
	calls   map[string]*invocation
}

func NewCapabilities(owner pluginpoc.ExtensionIdentity, cfg Config) (*Capabilities, error) {
	if owner.Instance == "" || owner.PluginID == "" || owner.ArtifactID == "" || owner.ArtifactDigest == "" {
		return nil, pluginpoc.ErrInvalid
	}
	cfg.Endpoint = strings.TrimRight(cfg.Endpoint, "/")
	check, err := pluginpoc.NewHTTPCall(context.Background(), cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	check.Close()
	h := &Capabilities{owner: owner, calls: make(map[string]*invocation)}
	h.gate = pluginpoc.NewCapabilityGate(h)
	if err := h.Update(cfg); err != nil {
		return nil, err
	}
	return h, nil
}

func (h *Capabilities) Gate() *pluginpoc.CapabilityGate { return h.gate }

func (h *Capabilities) Owns(id pluginpoc.ExtensionIdentity) bool {
	return h != nil && id.Instance == h.owner.Instance && id.PluginID == h.owner.PluginID &&
		id.ArtifactID == h.owner.ArtifactID && id.ArtifactDigest == h.owner.ArtifactDigest &&
		(h.owner.Generation == 0 || h.owner.Generation == id.Generation)
}

func (h *Capabilities) Update(cfg Config) error {
	cfg.Endpoint = strings.TrimRight(cfg.Endpoint, "/")
	if cfg.APIKey == "" || strings.TrimSpace(cfg.Model) == "" || strings.ContainsAny(cfg.APIKey, "\r\n") {
		return pluginpoc.ErrInvalid
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.current.Revision != 0 && h.current.Endpoint != cfg.Endpoint {
		return pluginpoc.ErrDenied
	}
	if h.current.Config == cfg {
		return nil
	}
	// A credential rotation changes the catalog revision, never the vector space.
	space := sha256.Sum256([]byte(cfg.Endpoint + "\x00" + cfg.Model))
	h.current = configSnapshot{Config: cfg, Revision: h.current.Revision + 1, Fingerprint: "ts-extension-v1-" + hex.EncodeToString(space[:])}
	return nil
}

func (h *Capabilities) snapshot() configSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.current
}

// A session owns an immutable configuration. Only the random dispatch token
// crosses the service boundary. Each capability still needs an explicit grant.
func (h *Capabilities) begin(ctx context.Context, id pluginpoc.CapabilityIdentity, config configSnapshot, emit func(context.Context, string) error) (string, func(), error) {
	if !h.Owns(pluginpoc.ExtensionIdentity(id)) || id.Generation == 0 {
		return "", nil, pluginpoc.ErrDenied
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	network, err := pluginpoc.NewHTTPCall(ctx, config.Endpoint)
	if err != nil {
		return "", nil, err
	}
	token := rand.Text()
	h.mu.Lock()
	h.calls[token] = &invocation{owner: id, config: config, network: network, emit: emit}
	h.mu.Unlock()
	return token, func() {
		h.mu.Lock()
		delete(h.calls, token)
		h.mu.Unlock()
		network.Close()
	}, nil
}

func (h *Capabilities) Call(ctx context.Context, req pluginpoc.CapabilityRequest) (string, error) {
	scope, ok := pluginpoc.CapabilityScopeFromContext(ctx)
	if !ok {
		return "", pluginpoc.ErrDenied
	}
	var input struct {
		Token string `json:"token"`
		Text  string `json:"text"`
	}
	if json.Unmarshal([]byte(req.Input), &input) != nil || input.Token == "" {
		return "", pluginpoc.ErrInvalid
	}
	h.mu.Lock()
	call := h.calls[input.Token]
	h.mu.Unlock()
	if call == nil || call.owner != scope.Identity {
		return "", pluginpoc.ErrDenied
	}
	switch req.Capability {
	case "model.config":
		if req.Operation != "get" {
			return "", pluginpoc.ErrDenied
		}
		raw, err := json.Marshal(call.config)
		return string(raw), err
	case "network.http":
		if req.Operation == "open" && call.emit == nil {
			return "", pluginpoc.ErrDenied
		}
		return call.network.Call(ctx, req)
	case "model.emit":
		if req.Operation != "emit" || call.emit == nil {
			return "", pluginpoc.ErrDenied
		}
		if err := call.emit(ctx, input.Text); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return "", err
			}
			return "", pluginpoc.ErrDenied
		}
		return "{}", nil
	default:
		return "", pluginpoc.ErrDenied
	}
}

func (h *Capabilities) ReleaseCapability(id pluginpoc.CapabilityIdentity) {
	var calls []*invocation
	h.mu.Lock()
	for token, call := range h.calls {
		if call.owner == id {
			delete(h.calls, token)
			calls = append(calls, call)
		}
	}
	h.mu.Unlock()
	for _, call := range calls {
		call.network.Close()
	}
}
