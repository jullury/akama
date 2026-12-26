package config

import "os"

// OAuth App credentials for device flow authorization.
// Rien n'est injecté à la build : les quatre valeurs doivent être fournies
// à l'exécution par l'utilisateur via les variables d'environnement
// GITHUB_CLIENT_ID, GITHUB_CLIENT_SECRET, GITLAB_CLIENT_ID,
// GITLAB_CLIENT_SECRET (ou les secrets Docker correspondants), ou via la
// configuration de l'instance avant de connecter un repository.
//
// GitHub OAuth App: https://github.com/settings/developers (enable Device Flow)
// GitLab Application: https://gitlab.com/-/user_settings/applications (enable Device Authorization Grant)

var (
	GitHubClientID     string
	GitHubClientSecret string
	GitLabClientID     string
	GitLabClientSecret string
)

// init allows OAuth client credentials to be supplied at runtime via environment
// variables when they were not baked in at build time. Build-time values
// (injected via -ldflags) take precedence and are never overwritten.
func init() {
	if GitHubClientID == "" {
		GitHubClientID = os.Getenv("GITHUB_CLIENT_ID")
	}
	if GitHubClientSecret == "" {
		GitHubClientSecret = os.Getenv("GITHUB_CLIENT_SECRET")
	}
	if GitLabClientID == "" {
		GitLabClientID = os.Getenv("GITLAB_CLIENT_ID")
	}
	if GitLabClientSecret == "" {
		GitLabClientSecret = os.Getenv("GITLAB_CLIENT_SECRET")
	}
}
