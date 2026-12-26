package tools

import (
	"context"
	"os"
	"strings"

	"github.com/mevarx/locus/daemon/internal/runtime"
)

const (
	// OpenConnectorServerName is the canonical MCP server name for the primary Open Connector gateway.
	OpenConnectorServerName = "openconnector"
	// OpenConnectorCloudEndpoint is Open Connector Cloud's Streamable HTTP MCP gateway endpoint.
	OpenConnectorCloudEndpoint = "https://api.openconnector.dev/mcp"
	// OpenConnectorLocalEndpoint is the default Streamable HTTP MCP endpoint for self-hosted Open Connector.
	OpenConnectorLocalEndpoint = "http://localhost:3000/mcp"

	VaultKeyOpenConnectorURL        = "openconnector_mcp_url"
	VaultKeyOpenConnectorAPIKey     = "openconnector_api_key"
	VaultKeyOpenConnectorAuthHeader = "openconnector_auth_header"
)

// OpenConnectorOptions configures how locusd resolves its primary Open Connector MCP gateway.
type OpenConnectorOptions struct {
	Endpoint   string
	AuthHeader string
	Disabled   bool
}

// ResolveOpenConnectorConfig returns the primary MCPServerConfig for Open Connector if configured
// via flags, host environment variables, or Locus's encrypted vault.
func ResolveOpenConnectorConfig(opts OpenConnectorOptions, vaultGet func(string) (string, error)) (MCPServerConfig, bool) {
	if opts.Disabled || strings.TrimSpace(os.Getenv("LOCUS_DISABLE_OPENCONNECTOR")) == "1" {
		return MCPServerConfig{}, false
	}

	readVault := func(key string) string {
		if vaultGet == nil {
			return ""
		}
		v, err := vaultGet(key)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(v)
	}

	endpoint := strings.TrimSpace(opts.Endpoint)
	if endpoint == "" {
		endpoint = strings.TrimSpace(os.Getenv("OPEN_CONNECTOR_MCP_URL"))
	}
	if endpoint == "" {
		endpoint = readVault(VaultKeyOpenConnectorURL)
	}

	hasAPIKey := strings.TrimSpace(os.Getenv("OPEN_CONNECTOR_API_KEY")) != "" || readVault(VaultKeyOpenConnectorAPIKey) != ""
	if endpoint == "" && hasAPIKey {
		endpoint = OpenConnectorCloudEndpoint
	}
	if endpoint == "" {
		return MCPServerConfig{}, false
	}

	authHeader := strings.TrimSpace(opts.AuthHeader)
	if authHeader == "" {
		authHeader = strings.TrimSpace(os.Getenv("OPEN_CONNECTOR_AUTH_HEADER"))
	}
	if authHeader == "" {
		authHeader = readVault(VaultKeyOpenConnectorAuthHeader)
	}
	if authHeader == "" {
		authHeader = "x-api-key"
	}

	return MCPServerConfig{
		Name:           OpenConnectorServerName,
		Transport:      "http",
		Primary:        true,
		Endpoint:       endpoint,
		APIKeyHeader:   authHeader,
		APIKeyVaultKey: VaultKeyOpenConnectorAPIKey,
		APIKeyEnv:      "OPEN_CONNECTOR_API_KEY",
	}, true
}

// ProbeOpenConnector connects temporarily to the configured Open Connector MCP endpoint and returns
// the discovered Locus tool names without mutating a live engine registry.
func ProbeOpenConnector(ctx context.Context, cfg MCPServerConfig, vaultGet func(string) (string, error)) ([]string, error) {
	mgr := NewMCPManager()
	mgr.SetSecretResolver(vaultGet)
	defer func() { _ = mgr.Close() }()
	reg := runtime.NewRegistry()
	return mgr.ConnectAndRegister(ctx, cfg, reg)
}
