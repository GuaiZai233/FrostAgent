package sandbox

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	DefaultBaseURL          = "http://127.0.0.1:3874"
	DefaultSessionNamespace = "frostagent"
	DefaultExecutionTimeout = 30 * time.Second
	MaxExecutionTimeout     = 120 * time.Second
	MaxCommandLength        = 65536 // Maximum command character length matching upstream ShellExecRequest
	MaxCwdLength            = 1024  // Maximum cwd character length matching upstream ShellExecRequest
)

// Config defines the configuration for the sandbox subsystem.
type Config struct {
	Enabled          bool
	BaseURL          string
	AuthToken        string
	SessionNamespace string
	// AllowNetwork lets sandbox workers reach the public internet. Private,
	// loopback and metadata ranges stay blocked by the gateway.
	AllowNetwork bool
	// PolicyOwner identifies this FrostAgent to the gateway's network policy. Empty
	// means SessionNamespace. Instances derive their own SessionNamespace, so the
	// runtime sets it to the shared base namespace.
	PolicyOwner   string
	ClientTimeout time.Duration
}

// ErrSharedOwner is returned when network access is requested under the default
// namespace. The owner scopes the gateway's allow and revoke decisions, and the
// default is the same for every installation, so two installations sharing a
// gateway would grant and destroy each other's public workers.
var ErrSharedOwner = fmt.Errorf("SANDBOX_ALLOW_NETWORK requires a SANDBOX_SESSION_NAMESPACE unique to this deployment; the default %q is shared by every installation", DefaultSessionNamespace)

// SharedOwner reports whether the policy owner is the default namespace.
func (c Config) SharedOwner() bool { return c.Owner() == DefaultSessionNamespace }

// Owner returns the ownership domain used for the gateway network policy.
func (c Config) Owner() string {
	if c.PolicyOwner != "" {
		return c.PolicyOwner
	}
	return c.SessionNamespace
}

// LoadConfig reads sandbox configuration through the supplied lookup function.
func LoadConfig(getenv func(string) string) Config {
	if getenv == nil {
		getenv = os.Getenv
	}
	enabled := ParseBool(getenv("SANDBOX_ENABLED"), false)
	baseURL := strings.TrimSpace(getenv("SANDBOX_BASE_URL"))
	if baseURL == "" {
		baseURL = strings.TrimSpace(getenv("FA_SANDBOX_ENDPOINT"))
	}
	if baseURL == "" {
		baseURL = strings.TrimSpace(getenv("SANDBOX_ENDPOINT"))
	}
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	authToken := strings.TrimSpace(getenv("SANDBOX_AUTH_TOKEN"))
	if authToken == "" {
		authToken = strings.TrimSpace(getenv("FA_SANDBOX_AUTH_TOKEN"))
	}
	sessionNamespace := strings.TrimSpace(getenv("SANDBOX_SESSION_NAMESPACE"))
	if sessionNamespace == "" {
		sessionNamespace = DefaultSessionNamespace
	}

	return Config{
		Enabled:          enabled,
		BaseURL:          baseURL,
		AuthToken:        authToken,
		SessionNamespace: sessionNamespace,
		AllowNetwork:     ParseBool(getenv("SANDBOX_ALLOW_NETWORK"), false),
		ClientTimeout:    135 * time.Second, // Max execution timeout (120s) + 15s envelope
	}
}

// LoadConfigFromEnv reads sandbox configuration from process environment variables.
func LoadConfigFromEnv() Config { return LoadConfig(os.Getenv) }

// LoadConfigFromMap reads sandbox configuration from a key-value map.
func LoadConfigFromMap(values map[string]string) Config {
	return LoadConfig(func(key string) string { return values[key] })
}

// Validate checks whether the configuration is valid when sandbox execution is enabled.
func (c Config) Validate() error {
	if !c.Enabled {
		return nil
	}

	if err := c.ValidateGatewayURL(); err != nil {
		return err
	}

	if c.AuthToken == "" {
		return errors.New("SANDBOX_AUTH_TOKEN cannot be empty when SANDBOX_ENABLED is true")
	}

	if c.SessionNamespace == "" {
		return errors.New("SANDBOX_SESSION_NAMESPACE cannot be empty when SANDBOX_ENABLED is true")
	}
	if c.AllowNetwork && c.SharedOwner() {
		return ErrSharedOwner
	}

	return nil
}

// ValidateGatewayURL checks the address independently of execution enablement;
// network policy synchronization also uses it when execution is disabled.
func (c Config) ValidateGatewayURL() error {
	if c.BaseURL == "" {
		return errors.New("SANDBOX_BASE_URL cannot be empty when SANDBOX_ENABLED is true")
	}
	parsed, err := url.Parse(c.BaseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return errors.New("SANDBOX_BASE_URL is not a valid HTTP or HTTPS URL")
	}
	return nil
}

// ParseBool parses common boolean string representations.
func ParseBool(val string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "1", "t", "true", "yes", "on":
		return true
	case "0", "f", "false", "no", "off":
		return false
	default:
		return fallback
	}
}
