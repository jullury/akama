//go:build !windows

package agent

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"
)

// openCodeEnvVarForProvider returns the environment variable name OpenCode
// reads for a provider's API key. OpenCode uses the convention
// `<PROVIDER_ID_UPPER>_API_KEY` for most providers (Google, NVIDIA, Moonshot,
// OpenRouter, DeepSeek, Groq, etc.), with a few known exceptions.
func openCodeEnvVarForProvider(provider string) string {
	switch strings.ToLower(provider) {
	case "google":
		return "GOOGLE_API_KEY"
	case "anthropic":
		return "ANTHROPIC_API_KEY"
	case "openai":
		return "OPENAI_API_KEY"
	default:
		return strings.ToUpper(provider) + "_API_KEY"
	}
}

// hostOpencodeProviders caches the providers detected from the host's
// OpenCode credential store so we don't shell out on every request.
var (
	hostOpencodeOnce sync.Once
	hostOpencodeEnv  map[string]string
)

// HostOpenCodeProviders returns OpenCode providers configured on the host
// (via `opencode auth export`), mapped to the environment variable names
// OpenCode reads (e.g. NVIDIA_API_KEY, GOOGLE_API_KEY).
//
// This lets Akama use the host's OpenCode configuration — e.g. a NVIDIA
// provider configured locally — without requiring the user to re-enter API
// keys through Telegram. Providers already stored in Akama's DB take
// precedence and are merged in by the caller.
//
// Results are cached after the first call. If opencode is not installed or
// the user is not logged in, an empty map is returned.
func HostOpenCodeProviders() map[string]string {
	hostOpencodeOnce.Do(func() {
		hostOpencodeEnv = make(map[string]string)
		_ = detectHostOpenCodeProviders(hostOpencodeEnv)
	})
	return hostOpencodeEnv
}

func detectHostOpenCodeProviders(out map[string]string) error {
	cmd := exec.Command("opencode", "auth", "export")
	outBytes, err := cmd.Output()
	if err != nil {
		// opencode may not be installed or the user may not be logged in.
		// That's fine — just return no host providers.
		return nil
	}

	var creds []struct {
		IntegrationID string `json:"integrationID"`
		Value         struct {
			Type string `json:"type"`
			Key  string `json:"key"`
		} `json:"value"`
	}
	if err := json.Unmarshal(outBytes, &creds); err != nil {
		return fmt.Errorf("parse opencode auth export: %w", err)
	}

	for _, c := range creds {
		// Skip OpenCode's own OAuth integration and anything without a key.
		if strings.EqualFold(c.IntegrationID, "opencode") {
			continue
		}
		if c.Value.Type != "key" || c.Value.Key == "" {
			continue
		}
		out[openCodeEnvVarForProvider(c.IntegrationID)] = c.Value.Key
	}
	return nil
}
