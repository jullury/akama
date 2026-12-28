//go:build windows

package agent

// HostOpenCodeProviders returns providers configured on the host via
// `opencode auth export`. On Windows this is not supported, so it returns
// an empty map.
func HostOpenCodeProviders() map[string]string {
	return map[string]string{}
}
