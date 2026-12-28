package storage

import "database/sql"

type UserConfig struct {
	ChatID       int64
	GitName      string
	GitEmail     string
	AgentModel   string
	Agent        string
	FullAutonomy bool
}

func GetUserConfig(db *sql.DB, chatID int64) (*UserConfig, error) {
	row := db.QueryRow(`SELECT chat_id, git_name, git_email, agent_model, agent, full_autonomy FROM user_config WHERE chat_id = ?`, chatID)
	c := &UserConfig{}
	err := row.Scan(&c.ChatID, &c.GitName, &c.GitEmail, &c.AgentModel, &c.Agent, &c.FullAutonomy)
	if err == sql.ErrNoRows {
		return &UserConfig{ChatID: chatID}, nil
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

func SetUserConfig(db *sql.DB, cfg *UserConfig) error {
	_, err := db.Exec(`
		INSERT INTO user_config (chat_id, git_name, git_email, agent_model, agent, full_autonomy)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(chat_id) DO UPDATE SET
			git_name      = EXCLUDED.git_name,
			git_email     = EXCLUDED.git_email,
			agent_model   = EXCLUDED.agent_model,
			agent         = EXCLUDED.agent,
			full_autonomy = EXCLUDED.full_autonomy,
			updated_at    = datetime('now')`,
		cfg.ChatID, cfg.GitName, cfg.GitEmail, cfg.AgentModel, cfg.Agent, boolToInt(cfg.FullAutonomy))
	return err
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
