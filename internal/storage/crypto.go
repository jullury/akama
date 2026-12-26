package storage

import (
	"database/sql"
	"fmt"

	"github.com/jullury/akama/internal/crypto"
)

var encKey []byte

func SetEncryptionKey(key []byte) {
	encKey = key
}

// encryptToken chiffre un jeton de manière fail-closed : si la clé est absente
// ou que le chiffrement échoue, une erreur est retournée et le jeton n'est JAMAIS
// stocké en clair. Un jeton vide reste vide.
func encryptToken(tok string) (string, error) {
	if tok == "" {
		return "", nil
	}
	if len(encKey) == 0 {
		return "", fmt.Errorf("encryption key not set")
	}
	enc, err := crypto.Encrypt(encKey, tok)
	if err != nil {
		return "", fmt.Errorf("encrypt token: %w", err)
	}
	return enc, nil
}

// decryptToken déchiffre un jeton. Si aucune clé n'est configurée, le jeton est
// retourné tel quel (pas de chiffrement activé). Si une clé est configurée mais
// que le déchiffrement échoue, une erreur est retournée (fail-closed).
func decryptToken(tok string) (string, error) {
	if tok == "" {
		return "", nil
	}
	if len(encKey) == 0 {
		return tok, nil
	}
	dec, err := crypto.Decrypt(encKey, tok)
	if err != nil {
		return "", fmt.Errorf("decrypt token: %w", err)
	}
	return dec, nil
}

func MigrateTokenEncryption(db *sql.DB) error {
	if len(encKey) == 0 {
		return nil
	}
	var version string
	err := db.QueryRow(`SELECT value FROM meta WHERE key = 'encryption_version'`).Scan(&version)
	if err == nil && version == "1" {
		return nil // already migrated
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Migrate connections
	rows, err := tx.Query(`SELECT id, git_token FROM connections`)
	if err != nil {
		return err
	}
	var connIDs []int64
	var connToks []string
	for rows.Next() {
		var id int64
		var tok string
		if err := rows.Scan(&id, &tok); err != nil {
			rows.Close()
			return err
		}
		connIDs = append(connIDs, id)
		connToks = append(connToks, tok)
	}
	rows.Close()
	for i, id := range connIDs {
		enc, err := encryptToken(connToks[i])
		if err != nil {
			return fmt.Errorf("encrypt connection token id=%d: %w", id, err)
		}
		if _, err := tx.Exec(`UPDATE connections SET git_token = $1 WHERE id = $2`, enc, id); err != nil {
			return err
		}
	}

	// Migrate jobs
	rows, err = tx.Query(`SELECT id, git_token FROM jobs`)
	if err != nil {
		return err
	}
	var jobIDs []int64
	var jobToks []string
	for rows.Next() {
		var id int64
		var tok string
		if err := rows.Scan(&id, &tok); err != nil {
			rows.Close()
			return err
		}
		jobIDs = append(jobIDs, id)
		jobToks = append(jobToks, tok)
	}
	rows.Close()
	for i, id := range jobIDs {
		enc, err := encryptToken(jobToks[i])
		if err != nil {
			return fmt.Errorf("encrypt job token id=%d: %w", id, err)
		}
		if _, err := tx.Exec(`UPDATE jobs SET git_token = $1 WHERE id = $2`, enc, id); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(`INSERT INTO meta (key, value) VALUES ('encryption_version', '1') ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`); err != nil {
		return err
	}

	return tx.Commit()
}
