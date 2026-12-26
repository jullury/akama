package storage

import (
	"database/sql"
	"fmt"
	"log"
	"strings"
)

// OpenCodeProvider represents a saved OpenCode provider credential.
type OpenCodeProvider struct {
	ID        int64
	Provider  string // e.g. "google", "openrouter", "moonshot", or a custom id
	APIKey    string // decrypted API key
	BaseURL   string // optional custom base URL
	CreatedAt string
}

// envVarForProvider returns the environment variable name OpenCode reads for
// a provider's API key. OpenCode uses the convention
// `<PROVIDER_ID_UPPER>_API_KEY` for most providers (Google, NVIDIA, Moonshot,
// OpenRouter, DeepSeek, Groq, etc.), so a custom provider id works without a
// hardcoded list. Known exceptions are mapped below.
func envVarForProvider(provider string) string {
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

// SaveOpenCodeProvider stores an OpenCode provider credential globally.
// The API key is encrypted at rest if an encryption key is configured,
// otherwise it is stored in plain text (a warning is logged).
func SaveOpenCodeProvider(db *sql.DB, provider, apiKey, baseURL string) error {
	encTok, err := encryptProviderKey(apiKey)
	if err != nil {
		return fmt.Errorf("encrypt provider key: %w", err)
	}
	_, err = db.Exec(`
		INSERT INTO opencode_providers (provider, api_key, base_url, created_at)
		VALUES (?, ?, ?, datetime('now'))
		ON CONFLICT(provider) DO UPDATE SET
			api_key   = EXCLUDED.api_key,
			base_url  = EXCLUDED.base_url,
			created_at = datetime('now')`,
		provider, encTok, baseURL)
	return err
}

// GetOpenCodeProviders returns all saved OpenCode providers with decrypted keys.
func GetOpenCodeProviders(db *sql.DB) ([]*OpenCodeProvider, error) {
	rows, err := db.Query(`SELECT id, provider, api_key, base_url, created_at FROM opencode_providers ORDER BY provider`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*OpenCodeProvider
	for rows.Next() {
		p := &OpenCodeProvider{}
		var encKey sql.NullString
		var baseURL sql.NullString
		if err := rows.Scan(&p.ID, &p.Provider, &encKey, &baseURL, &p.CreatedAt); err != nil {
			return nil, err
		}
		if encKey.Valid {
			key, err := decryptProviderKey(encKey.String)
			if err != nil {
				log.Printf("[opencode_providers] decrypt key for %s: %v", p.Provider, err)
				key = encKey.String
			}
			p.APIKey = key
		}
		if baseURL.Valid {
			p.BaseURL = baseURL.String
		}
		out = append(out, p)
	}
	return out, nil
}

// GetOpenCodeProvider returns a single provider by ID with decrypted key.
func GetOpenCodeProvider(db *sql.DB, provider string) (*OpenCodeProvider, error) {
	row := db.QueryRow(`SELECT id, provider, api_key, base_url, created_at FROM opencode_providers WHERE provider = ?`, provider)
	p := &OpenCodeProvider{}
	var encKey sql.NullString
	var baseURL sql.NullString
	if err := row.Scan(&p.ID, &p.Provider, &encKey, &baseURL, &p.CreatedAt); err == sql.ErrNoRows {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if encKey.Valid {
		key, err := decryptProviderKey(encKey.String)
		if err != nil {
			log.Printf("[opencode_providers] decrypt key for %s: %v", p.Provider, err)
			key = encKey.String
		}
		p.APIKey = key
	}
	if baseURL.Valid {
		p.BaseURL = baseURL.String
	}
	return p, nil
}

// DeleteOpenCodeProvider removes a saved OpenCode provider credential.
func DeleteOpenCodeProvider(db *sql.DB, provider string) error {
	_, err := db.Exec(`DELETE FROM opencode_providers WHERE provider = ?`, provider)
	return err
}

// GetOpenCodeEnvVars returns environment variable name -> value for all saved
// OpenCode providers, ready to be passed to the agent process.
func GetOpenCodeEnvVars(db *sql.DB) (map[string]string, error) {
	providers, err := GetOpenCodeProviders(db)
	if err != nil {
		return nil, err
	}
	env := make(map[string]string, len(providers))
	for _, p := range providers {
		if p.APIKey == "" {
			continue
		}
		env[envVarForProvider(p.Provider)] = p.APIKey
	}
	return env, nil
}

// encryptProviderKey encrypts an API key if an encryption key is configured,
// otherwise stores it in plain text with a warning.
func encryptProviderKey(key string) (string, error) {
	if key == "" {
		return "", nil
	}
	enc, err := encryptToken(key)
	if err != nil {
		// No encryption key configured — store in plain text with a warning.
		log.Printf("[opencode_providers] no encryption key configured, storing API key for provider in plain text")
		return key, nil
	}
	return enc, nil
}

// decryptProviderKey decrypts an API key if possible, otherwise returns as-is.
func decryptProviderKey(enc string) (string, error) {
	if enc == "" {
		return "", nil
	}
	dec, err := decryptToken(enc)
	if err != nil {
		// If decryption fails (e.g. stored in plain text before encryption was enabled),
		// return the raw value.
		return enc, nil
	}
	return dec, nil
}
