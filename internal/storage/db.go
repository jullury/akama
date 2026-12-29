package storage

import (
	"database/sql"
	"fmt"
	"log"

	_ "modernc.org/sqlite"
)

// Open opens (and migrates) the SQLite database at dbPath.
//
// SQLite is shared across all concurrent job goroutines, so writes are
// serialized through a single connection (SetMaxOpenConns(1)) and a busy
// timeout is set so a writer waits for the lock instead of immediately
// returning SQLITE_BUSY. WAL mode allows readers to proceed concurrently
// with a single writer.
func Open(dbPath string) (*sql.DB, error) {
	dsn := dbPath + "?_busy_timeout=30000&_journal_mode=WAL&_foreign_keys=on"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	// SQLite (modernc.org/sqlite) handles writes best through a single
	// serialized connection; multiple concurrent write connections collide
	// and produce SQLITE_BUSY errors under concurrent job execution.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("ping db: %w", err)
	}
	if err := Migrate(db); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return db, nil
}

// OpenNoMigrate opens the SQLite database at dbPath without running migrations.
func OpenNoMigrate(dbPath string) (*sql.DB, error) {
	dsn := dbPath + "?_busy_timeout=30000&_journal_mode=WAL&_foreign_keys=on"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("ping db: %w", err)
	}
	return db, nil
}

func Migrate(db *sql.DB) error {
	schema := `
	CREATE TABLE IF NOT EXISTS jobs (
		id                  INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id             INTEGER NOT NULL DEFAULT 0,
		issue_id            TEXT NOT NULL DEFAULT '',
		issue_title         TEXT NOT NULL DEFAULT '',
		issue_body          TEXT NOT NULL DEFAULT '',
		issue_url           TEXT NOT NULL DEFAULT '',
		repo_url            TEXT NOT NULL DEFAULT '',
		provider            TEXT NOT NULL DEFAULT '',
		git_token           TEXT NOT NULL DEFAULT '',
		agent               TEXT NOT NULL DEFAULT 'claude',
		agent_model         TEXT NOT NULL DEFAULT '',
		status              TEXT NOT NULL DEFAULT 'pending',
		workspace_path      TEXT NOT NULL DEFAULT '',
		branch_name         TEXT NOT NULL DEFAULT '',
		pr_url              TEXT NOT NULL DEFAULT '',
		notification_msg_id INTEGER NOT NULL DEFAULT 0,
		error_msg           TEXT NOT NULL DEFAULT '',
		agent_output        TEXT NOT NULL DEFAULT '',
		default_branch      TEXT NOT NULL DEFAULT 'main',
		images              TEXT NOT NULL DEFAULT '',
		group_id            TEXT NOT NULL DEFAULT '',
		plan                TEXT NOT NULL DEFAULT '',
		profile_outputs     TEXT NOT NULL DEFAULT '{}',
		question_count      INTEGER NOT NULL DEFAULT 0,
		last_review_check_at DATETIME,
		created_at          DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at          DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS conversations (
		chat_id    INTEGER NOT NULL,
		platform   TEXT NOT NULL DEFAULT 'telegram',
		state      TEXT NOT NULL DEFAULT 'idle',
		data       TEXT NOT NULL DEFAULT '{}',
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (chat_id, platform)
	);

	CREATE TABLE IF NOT EXISTS connections (
		id             INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id        INTEGER NOT NULL,
		provider       TEXT NOT NULL DEFAULT '',
		repo_url       TEXT NOT NULL DEFAULT '',
		git_token      TEXT NOT NULL DEFAULT '',
		default_branch TEXT NOT NULL DEFAULT '',
		agent          TEXT NOT NULL DEFAULT '',
		agent_model    TEXT NOT NULL DEFAULT '',
		last_polled_at DATETIME,
		created_at     DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE INDEX IF NOT EXISTS idx_jobs_chat  ON jobs(chat_id, status);
	CREATE INDEX IF NOT EXISTS idx_jobs_notif ON jobs(notification_msg_id);
	CREATE INDEX IF NOT EXISTS idx_jobs_group ON jobs(group_id);

	CREATE TABLE IF NOT EXISTS user_config (
		chat_id      INTEGER PRIMARY KEY,
		git_name     TEXT NOT NULL DEFAULT '',
		git_email    TEXT NOT NULL DEFAULT '',
		agent_model  TEXT NOT NULL DEFAULT '',
		agent        TEXT NOT NULL DEFAULT '',
		full_autonomy INTEGER NOT NULL DEFAULT 0,
		updated_at   DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS authorized_users (
		chat_id    INTEGER PRIMARY KEY,
		role       TEXT NOT NULL DEFAULT 'user',
		added_by   INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS meta (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL DEFAULT ''
	);

	CREATE TABLE IF NOT EXISTS opencode_providers (
		id        INTEGER PRIMARY KEY AUTOINCREMENT,
		provider  TEXT NOT NULL DEFAULT '',
		api_key   TEXT NOT NULL DEFAULT '',
		base_url  TEXT NOT NULL DEFAULT '',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(provider)
	);

	CREATE TABLE IF NOT EXISTS knowledge_usage (
		id                 INTEGER PRIMARY KEY AUTOINCREMENT,
		job_id             INTEGER UNIQUE,
		knowledge_file_path TEXT,
		similar_jobs_found  INTEGER DEFAULT 0,
		similar_job_ids     TEXT,
		agent_referenced    INTEGER DEFAULT 0,
		created_at         DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE INDEX IF NOT EXISTS idx_knowledge_usage_job_id
		ON knowledge_usage (job_id);

	CREATE TABLE IF NOT EXISTS job_embeddings (
		job_id       INTEGER PRIMARY KEY,
		embedding    TEXT NOT NULL DEFAULT '',
		model        TEXT NOT NULL DEFAULT '',
		created_at   DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (job_id) REFERENCES jobs(id) ON DELETE CASCADE
	);

	CREATE INDEX IF NOT EXISTS idx_job_embeddings_job_id ON job_embeddings(job_id);
	`
	if _, err := db.Exec(schema); err != nil {
		return err
	}

	// Migrations for existing databases
	if _, err := db.Exec(`ALTER TABLE jobs ADD COLUMN question_count INTEGER NOT NULL DEFAULT 0`); err != nil {
		log.Printf("[migrate] adding question_count column: %v (may already exist)", err)
	}
	if _, err := db.Exec(`ALTER TABLE jobs ADD COLUMN profile_outputs TEXT NOT NULL DEFAULT '{}'`); err != nil {
		log.Printf("[migrate] adding profile_outputs column: %v (may already exist)", err)
	}
	if _, err := db.Exec(`ALTER TABLE user_config ADD COLUMN full_autonomy INTEGER NOT NULL DEFAULT 0`); err != nil {
		log.Printf("[migrate] adding full_autonomy column: %v (may already exist)", err)
	}

	return nil
}

func IncrementQuestionCount(db *sql.DB, jobID int64) (int, error) {
	var count int
	err := db.QueryRow(`UPDATE jobs SET question_count = question_count + 1, updated_at = datetime('now') WHERE id = ? RETURNING question_count`, jobID).Scan(&count)
	return count, err
}

func GetQuestionCount(db *sql.DB, jobID int64) (int, error) {
	var count int
	err := db.QueryRow(`SELECT question_count FROM jobs WHERE id = ?`, jobID).Scan(&count)
	return count, err
}

func FindConnectionsByChat(db *sql.DB, chatID int64) ([]*Connection, error) {
	rows, err := db.Query(`SELECT id, chat_id, provider, repo_url, git_token, default_branch, agent, agent_model, last_polled_at FROM connections WHERE chat_id = ? ORDER BY id`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Connection
	for rows.Next() {
		c := &Connection{}
		var lastPolled sql.NullTime
		if err := rows.Scan(&c.ID, &c.ChatID, &c.Provider, &c.RepoURL, &c.GitToken, &c.DefaultBranch, &c.Agent, &c.AgentModel, &lastPolled); err != nil {
			return nil, err
		}
		decTok, err := decryptToken(c.GitToken)
		if err != nil {
			return nil, err
		}
		c.GitToken = decTok
		if lastPolled.Valid {
			c.LastPolledAt = &lastPolled.Time
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func DeleteConnection(db *sql.DB, id int) error {
	_, err := db.Exec(`DELETE FROM connections WHERE id = ?`, id)
	return err
}

func ResetConversationState(db *sql.DB, chatID int64) error {
	_, err := db.Exec(`UPDATE conversations SET state = 'idle', data = '{}', updated_at = datetime('now') WHERE chat_id = ?`, chatID)
	return err
}
