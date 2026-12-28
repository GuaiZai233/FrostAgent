package modelrouter

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
)

type Workload = modelservice.Workload

const (
	WorkloadDialogue      = modelservice.WorkloadDialogue
	WorkloadSubagent      = modelservice.WorkloadSubagent
	WorkloadVision        = modelservice.WorkloadVision
	WorkloadMedia         = modelservice.WorkloadMedia
	WorkloadReflection    = modelservice.WorkloadReflection
	WorkloadMemoryExtract = modelservice.WorkloadMemoryExtract
	WorkloadGroupCompact  = modelservice.WorkloadGroupCompact
	WorkloadEmbedding     = modelservice.WorkloadEmbedding
)

var Workloads = []Workload{
	WorkloadDialogue,
	WorkloadSubagent,
	WorkloadVision,
	WorkloadMedia,
	WorkloadReflection,
	WorkloadMemoryExtract,
	WorkloadGroupCompact,
	WorkloadEmbedding,
}

type BindingMode = modelservice.BindingMode

const (
	BindingInherit        BindingMode = "inherit"
	BindingModel                      = modelservice.BindingModel
	BindingDisabled                   = modelservice.BindingDisabled
	BindingFollowDialogue             = modelservice.BindingFollowDialogue
)

var ErrDisabled = modelservice.ErrDisabled

type APIKeyStorage string

const (
	APIKeyStorageManual                   APIKeyStorage = "manual"
	APIKeyStorageEnv                      APIKeyStorage = "env"
	APIKeyStorageSecretFile               APIKeyStorage = "secret_file"
	APIKeyStorageWindowsCredentialManager APIKeyStorage = "windows_credential_manager"
	APIKeyEnvironment                                   = "UPSTREAM_API_KEY"
)

type Endpoint struct {
	ID               string        `json:"id"`
	DisplayName      string        `json:"display_name"`
	BaseURL          string        `json:"base_url"`
	APIFormat        string        `json:"api_format,omitempty"`
	APIKeySource     APIKeyStorage `json:"api_key_source"`
	APIKeyRef        string        `json:"api_key_ref,omitempty"`
	APIKeyConfigured bool          `json:"api_key_configured"`
	Enabled          bool          `json:"enabled"`
}

type Model struct {
	ID             string   `json:"id"`
	DisplayName    string   `json:"display_name"`
	EndpointID     string   `json:"endpoint_id"`
	UpstreamModel  string   `json:"upstream_model"`
	Enabled        bool     `json:"enabled"`
	Capabilities   []string `json:"capabilities,omitempty"`
	MaxInputTokens int      `json:"max_input_tokens,omitempty"`
}

type Binding struct {
	Mode    BindingMode `json:"mode"`
	ModelID string      `json:"model_id,omitempty"`
}

type GroupOverride struct {
	Platform string               `json:"platform"`
	GroupID  string               `json:"group_id"`
	Bindings map[Workload]Binding `json:"bindings,omitempty"`
}

type Configuration struct {
	Version        int                  `json:"version"`
	Revision       int64                `json:"revision"`
	Endpoints      []Endpoint           `json:"endpoints"`
	Models         []Model              `json:"models"`
	GlobalBindings map[Workload]Binding `json:"global_bindings"`
	GroupOverrides []GroupOverride      `json:"group_overrides"`
}

// MarshalJSON omits default bindings that older binaries cannot read, so file
// stores and backup exports stay loadable after a rollback. Reading normalizes
// a missing global binding back to its default.
func (c Configuration) MarshalJSON() ([]byte, error) {
	type plain Configuration
	out := plain(c)
	if binding, ok := c.GlobalBindings[WorkloadMedia]; ok && omitDefaultBinding(WorkloadMedia, binding) {
		out.GlobalBindings = maps.Clone(c.GlobalBindings)
		delete(out.GlobalBindings, WorkloadMedia)
	}
	// Group overrides of post-v1 workloads are never stored, because older
	// binaries reject the unknown workload in every override.
	cloned := false
	for i, override := range c.GroupOverrides {
		if _, ok := override.Bindings[WorkloadMedia]; !ok {
			continue
		}
		if !cloned {
			out.GroupOverrides = slices.Clone(c.GroupOverrides)
			cloned = true
		}
		out.GroupOverrides[i].Bindings = maps.Clone(override.Bindings)
		delete(out.GroupOverrides[i].Bindings, WorkloadMedia)
	}
	return json.Marshal(out)
}

type Scope = modelservice.Scope

type Target struct {
	EndpointID          string
	EndpointDisplayName string
	APIKeySource        APIKeyStorage
	APIKeyRef           string
	ModelID             string
	ModelDisplayName    string
	APIFormat           string
	BaseURL             string
	UpstreamModel       string
	MaxInputTokens      int
	Capabilities        []string
}

// DisplayNameOrUpstream returns the label of the selected model, not a lookup
// by upstream name (which can be shared by several catalog entries).
func (t Target) DisplayNameOrUpstream() string {
	if t.ModelDisplayName != "" {
		return t.ModelDisplayName
	}
	return t.UpstreamModel
}

// HasCapability reports whether the resolved model advertises a capability.
// Capability labels are administrator metadata, so matching ignores case and
// surrounding whitespace.
func (t Target) HasCapability(capability string) bool {
	return hasCapability(t.Capabilities, capability)
}

func hasCapability(capabilities []string, capability string) bool {
	return modelservice.Target{Capabilities: capabilities}.HasCapability(capability)
}

type EffectiveBinding struct {
	Workload       Workload
	Binding        Binding
	Inherited      bool
	RuntimeApplied bool
	Target         *Target
}

func RuntimeApplied(Workload) bool {
	return true
}
