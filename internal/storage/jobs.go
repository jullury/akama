package storage

import (
	"database/sql"
	"fmt"
	"time"
)

type Job struct {
	ID                int64
	ChatID            int64
	IssueID           string
	IssueTitle        string
	IssueBody         string
	IssueURL          string
	RepoURL           string
	Provider          string
	GitToken          string
	Agent             string
	AgentModel        string
	Status            string
	WorkspacePath     string
	BranchName        string
	PRURL             string
	NotificationMsgID int64
	ErrorMsg          string
	AgentOutput       string
	DefaultBranch     string
	Images            string
	GroupID           string
	Plan              string
	ProfileOutputs    string
	LastReviewCheckAt *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

func CreateJob(db *sql.DB, j *Job) (int64, error) {
	var id int64
	status := j.Status
	if status == "" {
		status = "pending"
	}
	encTok, err := encryptToken(j.GitToken)
	if err != nil {
		return 0, fmt.Errorf("encrypt token: %w", err)
	}
	err = db.QueryRow(`
		INSERT INTO jobs (chat_id, issue_id, issue_title, issue_body, issue_url, repo_url, provider, git_token, agent, agent_model, status, default_branch, images, group_id, plan)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?5)
		RETURNING id`,
		j.ChatID, j.IssueID, j.IssueTitle, j.IssueBody, j.IssueURL, j.RepoURL, j.Provider, encTok, j.Agent, j.AgentModel, status, j.DefaultBranch, j.Images, j.GroupID, j.Plan).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("create job: %w", err)
	}
	return id, nil
}

const jobColumns = `id, chat_id, issue_id, issue_title, issue_body, issue_url, repo_url, provider, git_token, agent, agent_model, status, workspace_path, branch_name, pr_url, notification_msg_id, error_msg, agent_output, default_branch, images, group_id, plan, profile_outputs, created_at, updated_at, last_review_check_at`

func GetJob(db *sql.DB, id int64) (*Job, error) {
	row := db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id)
	return scanJob(row)
}

func GetJobByNotifMsgID(db *sql.DB, notifMsgID int64) (*Job, error) {
	row := db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE notification_msg_id = ?`, notifMsgID)
	return scanJob(row)
}

func scanJob(row *sql.Row) (*Job, error) {
	j := &Job{}
	var createdAt, updatedAt time.Time
	var lastReview sql.NullTime
	err := row.Scan(&j.ID, &j.ChatID, &j.IssueID, &j.IssueTitle, &j.IssueBody, &j.IssueURL,
		&j.RepoURL, &j.Provider, &j.GitToken, &j.Agent, &j.AgentModel, &j.Status,
		&j.WorkspacePath, &j.BranchName, &j.PRURL, &j.NotificationMsgID, &j.ErrorMsg,
		&j.AgentOutput, &j.DefaultBranch, &j.Images, &j.GroupID, &j.Plan, &j.ProfileOutputs, &createdAt, &updatedAt, &lastReview)
	if err != nil {
		return nil, err
	}
	decTok, err := decryptToken(j.GitToken)
	if err != nil {
		return nil, err
	}
	j.GitToken = decTok
	j.CreatedAt = createdAt
	j.UpdatedAt = updatedAt
	if lastReview.Valid {
		j.LastReviewCheckAt = &lastReview.Time
	}
	return j, nil
}

func SetJobRunning(db *sql.DB, id int64, workspacePath string) error {
	_, err := db.Exec(`UPDATE jobs SET status = 'running', workspace_path = ?, updated_at = datetime('now') WHERE id = ?`,
		workspacePath, id)
	return err
}

func SetJobPRCreated(db *sql.DB, id int64, branch, prURL string) error {
	_, err := db.Exec(`UPDATE jobs SET status = 'pr_created', branch_name = ?, pr_url = ?, updated_at = datetime('now') WHERE id = ?`,
		branch, prURL, id)
	return err
}

func RecoverInterruptedJobs(db *sql.DB) error {
	rows, err := db.Query(`SELECT chat_id FROM jobs WHERE status IN ('planning','awaiting_input')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var chatID int64
		if rows.Scan(&chatID) == nil {
			ResetConversation(db, chatID, "telegram")
		}
	}
	// Jobs awaiting user input (awaiting_input) are intentionally NOT failed:
	// they will resume when the user answers. Only in-flight jobs are reset.
	_, err = db.Exec(`UPDATE jobs SET status = 'failed', error_msg = 'interrupted by daemon restart', updated_at = datetime('now') WHERE status IN ('planning','running')`)
	if err != nil {
		return err
	}
	db.Exec(`UPDATE conversations SET state = 'idle', data = '{}', updated_at = datetime('now') WHERE state IN ('await_branch_confirm','await_clarifying_questions','await_plan_review','await_plan_regen')`)
	return nil
}

func FindActiveJobByIssue(db *sql.DB, chatID int64, issueURL string) *Job {
	row := db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE chat_id = ? AND issue_url = ? AND status IN ('planning','pending','running','awaiting_input') ORDER BY created_at DESC LIMIT 1`,
		chatID, issueURL)
	j, _ := scanJob(row)
	return j
}

func SetJobAgentOutput(db *sql.DB, id int64, output string) error {
	_, err := db.Exec(`UPDATE jobs SET agent_output = ?, updated_at = datetime('now') WHERE id = ?`, output, id)
	return err
}

func SetJobAwaitingInput(db *sql.DB, id int64, agentOutput string) error {
	_, err := db.Exec(`UPDATE jobs SET status = 'awaiting_input', agent_output = ?, updated_at = datetime('now') WHERE id = ?`,
		agentOutput, id)
	return err
}

func SetJobFailed(db *sql.DB, id int64, errMsg string) error {
	_, err := db.Exec(`UPDATE jobs SET status = 'failed', error_msg = ?, updated_at = datetime('now') WHERE id = ?`,
		errMsg, id)
	return err
}

func SetJobStatus(db *sql.DB, id int64, status string) error {
	_, err := db.Exec(`UPDATE jobs SET status = ?, updated_at = datetime('now') WHERE id = ?`,
		status, id)
	return err
}

func SetJobNotifMsgID(db *sql.DB, id int64, msgID int64) error {
	_, err := db.Exec(`UPDATE jobs SET notification_msg_id = ?, updated_at = datetime('now') WHERE id = ?`,
		msgID, id)
	return err
}

func UpdateJobToken(db *sql.DB, id int64, token string) error {
	encTok, err := encryptToken(token)
	if err != nil {
		return fmt.Errorf("encrypt token: %w", err)
	}
	_, err = db.Exec(`UPDATE jobs SET git_token = ?, updated_at = datetime('now') WHERE id = ?`,
		encTok, id)
	return err
}

func CountJobsByRepo(db *sql.DB, chatID int64, repoURL string) (int, error) {
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE chat_id = ? AND repo_url = ?`, chatID, repoURL).Scan(&count)
	return count, err
}

func FindJobsByGroupID(db *sql.DB, groupID string) ([]*Job, error) {
	rows, err := db.Query(`SELECT `+jobColumns+` FROM jobs WHERE group_id = ? ORDER BY id`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []*Job
	for rows.Next() {
		j := &Job{}
		var createdAt, updatedAt time.Time
		var lastReview sql.NullTime
		err := rows.Scan(&j.ID, &j.ChatID, &j.IssueID, &j.IssueTitle, &j.IssueBody, &j.IssueURL,
			&j.RepoURL, &j.Provider, &j.GitToken, &j.Agent, &j.AgentModel, &j.Status,
			&j.WorkspacePath, &j.BranchName, &j.PRURL, &j.NotificationMsgID, &j.ErrorMsg,
			&j.AgentOutput, &j.DefaultBranch, &j.Images, &j.GroupID, &j.Plan, &j.ProfileOutputs, &createdAt, &updatedAt, &lastReview)
		if err != nil {
			return nil, err
		}
		decTok, err := decryptToken(j.GitToken)
		if err != nil {
			return nil, err
		}
		j.GitToken = decTok
		j.CreatedAt = createdAt
		j.UpdatedAt = updatedAt
		if lastReview.Valid {
			j.LastReviewCheckAt = &lastReview.Time
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

func SetJobPlan(db *sql.DB, id int64, plan string) error {
	_, err := db.Exec(`UPDATE jobs SET plan = ?, updated_at = datetime('now') WHERE id = ?`, plan, id)
	return err
}

func SetJobProfileOutputs(db *sql.DB, id int64, outputs string) error {
	_, err := db.Exec(`UPDATE jobs SET profile_outputs = ?, updated_at = datetime('now') WHERE id = ?`, outputs, id)
	return err
}

func CountActiveJobsByGroupID(db *sql.DB, groupID string) (int, error) {
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE group_id = ? AND status IN ('planning', 'pending', 'running', 'awaiting_input', 'updating')`, groupID).Scan(&count)
	return count, err
}

func CountActiveJobs(db *sql.DB) (int, error) {
	row := db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE status IN ('planning', 'pending', 'running', 'updating')`)
	var count int
	err := row.Scan(&count)
	return count, err
}

func CountJobsByChatIDAndStatus(db *sql.DB, chatID int64, filterStatus string) (int, error) {
	var count int
	var err error
	switch filterStatus {
	case "", "open":
		err = db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE chat_id = ? AND status != 'done'`, chatID).Scan(&count)
	case "all":
		err = db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE chat_id = ?`, chatID).Scan(&count)
	default:
		err = db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE chat_id = ? AND status = ?`, chatID, filterStatus).Scan(&count)
	}
	return count, err
}

func ListJobsByChatIDWithOffset(db *sql.DB, chatID int64, filterStatus string, limit, offset int) ([]*Job, error) {
	var query string
	var args []interface{}
	args = append(args, chatID)
	switch filterStatus {
	case "", "open":
		query = `SELECT ` + jobColumns + ` FROM jobs WHERE chat_id = ? AND status != 'done' ORDER BY created_at DESC LIMIT ? OFFSET ?`
	case "all":
		query = `SELECT ` + jobColumns + ` FROM jobs WHERE chat_id = ? ORDER BY created_at DESC LIMIT ? OFFSET ?`
	default:
		query = `SELECT ` + jobColumns + ` FROM jobs WHERE chat_id = ? AND status = ? ORDER BY created_at DESC LIMIT ? OFFSET ?`
		args = append(args, filterStatus)
	}
	args = append(args, limit, offset)
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []*Job
	for rows.Next() {
		j := &Job{}
		var createdAt, updatedAt time.Time
		var lastReview sql.NullTime
		err := rows.Scan(&j.ID, &j.ChatID, &j.IssueID, &j.IssueTitle, &j.IssueBody, &j.IssueURL,
			&j.RepoURL, &j.Provider, &j.GitToken, &j.Agent, &j.AgentModel, &j.Status,
			&j.WorkspacePath, &j.BranchName, &j.PRURL, &j.NotificationMsgID, &j.ErrorMsg,
			&j.AgentOutput, &j.DefaultBranch, &j.Images, &j.GroupID, &j.Plan, &j.ProfileOutputs, &createdAt, &updatedAt, &lastReview)
		if err != nil {
			return nil, err
		}
		decTok, err := decryptToken(j.GitToken)
		if err != nil {
			return nil, err
		}
		j.GitToken = decTok
		j.CreatedAt = createdAt
		j.UpdatedAt = updatedAt
		if lastReview.Valid {
			j.LastReviewCheckAt = &lastReview.Time
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

func ListJobsByChatID(db *sql.DB, chatID int64, limit int) ([]*Job, error) {
	rows, err := db.Query(`SELECT `+jobColumns+` FROM jobs WHERE chat_id = ? ORDER BY created_at DESC LIMIT ?`, chatID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []*Job
	for rows.Next() {
		j := &Job{}
		var createdAt, updatedAt time.Time
		var lastReview sql.NullTime
		err := rows.Scan(&j.ID, &j.ChatID, &j.IssueID, &j.IssueTitle, &j.IssueBody, &j.IssueURL,
			&j.RepoURL, &j.Provider, &j.GitToken, &j.Agent, &j.AgentModel, &j.Status,
			&j.WorkspacePath, &j.BranchName, &j.PRURL, &j.NotificationMsgID, &j.ErrorMsg,
			&j.AgentOutput, &j.DefaultBranch, &j.Images, &j.GroupID, &j.Plan, &j.ProfileOutputs, &createdAt, &updatedAt, &lastReview)
		if err != nil {
			return nil, err
		}
		decTok, err := decryptToken(j.GitToken)
		if err != nil {
			return nil, err
		}
		j.GitToken = decTok
		j.CreatedAt = createdAt
		j.UpdatedAt = updatedAt
		if lastReview.Valid {
			j.LastReviewCheckAt = &lastReview.Time
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

func ListFailedJobsByChatID(db *sql.DB, chatID int64) ([]*Job, error) {
	rows, err := db.Query(`SELECT `+jobColumns+` FROM jobs WHERE chat_id = ? AND status = 'failed' ORDER BY created_at DESC`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []*Job
	for rows.Next() {
		j := &Job{}
		var createdAt, updatedAt time.Time
		var lastReview sql.NullTime
		err := rows.Scan(&j.ID, &j.ChatID, &j.IssueID, &j.IssueTitle, &j.IssueBody, &j.IssueURL,
			&j.RepoURL, &j.Provider, &j.GitToken, &j.Agent, &j.AgentModel, &j.Status,
			&j.WorkspacePath, &j.BranchName, &j.PRURL, &j.NotificationMsgID, &j.ErrorMsg,
			&j.AgentOutput, &j.DefaultBranch, &j.Images, &j.GroupID, &j.Plan, &j.ProfileOutputs, &createdAt, &updatedAt, &lastReview)
		if err != nil {
			return nil, err
		}
		decTok, err := decryptToken(j.GitToken)
		if err != nil {
			return nil, err
		}
		j.GitToken = decTok
		j.CreatedAt = createdAt
		j.UpdatedAt = updatedAt
		if lastReview.Valid {
			j.LastReviewCheckAt = &lastReview.Time
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

func CountAllJobs(db *sql.DB) (int, error) {
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&count)
	return count, err
}

func ListJobs(db *sql.DB, limit, offset int) ([]*Job, error) {
	rows, err := db.Query(`SELECT `+jobColumns+` FROM jobs ORDER BY created_at DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []*Job
	for rows.Next() {
		j := &Job{}
		var createdAt, updatedAt time.Time
		var lastReview sql.NullTime
		err := rows.Scan(&j.ID, &j.ChatID, &j.IssueID, &j.IssueTitle, &j.IssueBody, &j.IssueURL,
			&j.RepoURL, &j.Provider, &j.GitToken, &j.Agent, &j.AgentModel, &j.Status,
			&j.WorkspacePath, &j.BranchName, &j.PRURL, &j.NotificationMsgID, &j.ErrorMsg,
			&j.AgentOutput, &j.DefaultBranch, &j.Images, &j.GroupID, &j.Plan, &j.ProfileOutputs, &createdAt, &updatedAt, &lastReview)
		if err != nil {
			return nil, err
		}
		decTok, err := decryptToken(j.GitToken)
		if err != nil {
			return nil, err
		}
		j.GitToken = decTok
		j.CreatedAt = createdAt
		j.UpdatedAt = updatedAt
		if lastReview.Valid {
			j.LastReviewCheckAt = &lastReview.Time
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

func GetOldestPendingJob(db *sql.DB) (*Job, error) {
	row := db.QueryRow(`SELECT ` + jobColumns + ` FROM jobs WHERE status = 'pending' ORDER BY created_at LIMIT 1`)
	return scanJob(row)
}

func FindJobsByStatus(db *sql.DB, status string) ([]*Job, error) {
	rows, err := db.Query(`SELECT `+jobColumns+` FROM jobs WHERE status = ? ORDER BY created_at DESC`, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []*Job
	for rows.Next() {
		j := &Job{}
		var createdAt, updatedAt time.Time
		var lastReview sql.NullTime
		err := rows.Scan(&j.ID, &j.ChatID, &j.IssueID, &j.IssueTitle, &j.IssueBody, &j.IssueURL,
			&j.RepoURL, &j.Provider, &j.GitToken, &j.Agent, &j.AgentModel, &j.Status,
			&j.WorkspacePath, &j.BranchName, &j.PRURL, &j.NotificationMsgID, &j.ErrorMsg,
			&j.AgentOutput, &j.DefaultBranch, &j.Images, &j.GroupID, &j.Plan, &j.ProfileOutputs, &createdAt, &updatedAt, &lastReview)
		if err != nil {
			return nil, err
		}
		decTok, err := decryptToken(j.GitToken)
		if err != nil {
			return nil, err
		}
		j.GitToken = decTok
		j.CreatedAt = createdAt
		j.UpdatedAt = updatedAt
		if lastReview.Valid {
			j.LastReviewCheckAt = &lastReview.Time
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

func CreateJobWithPlan(db *sql.DB, j *Job) (int64, error) {
	var id int64
	status := j.Status
	if status == "" {
		status = "pending"
	}
	encTok, err := encryptToken(j.GitToken)
	if err != nil {
		return 0, fmt.Errorf("encrypt token: %w", err)
	}
	err = db.QueryRow(`
		INSERT INTO jobs (chat_id, issue_id, issue_title, issue_body, issue_url, repo_url, provider, git_token, agent, agent_model, status, default_branch, images, group_id, plan)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?5)
		RETURNING id`,
		j.ChatID, j.IssueID, j.IssueTitle, j.IssueBody, j.IssueURL, j.RepoURL, j.Provider, encTok, j.Agent, j.AgentModel, status, j.DefaultBranch, j.Images, j.GroupID, j.Plan).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("create job with plan: %w", err)
	}
	return id, nil
}

func SetJobWorkspace(db *sql.DB, id int64, path string) error {
	_, err := db.Exec(`UPDATE jobs SET workspace_path = ?, updated_at = datetime('now') WHERE id = ?`, path, id)
	return err
}

func UpdateJobIssueBody(db *sql.DB, id int64, body string) error {
	_, err := db.Exec(`UPDATE jobs SET issue_body = ?, updated_at = datetime('now') WHERE id = ?`, body, id)
	return err
}

func FindJobsByPRCreatedStatus(db *sql.DB) ([]*Job, error) {
	rows, err := db.Query(`SELECT ` + jobColumns + ` FROM jobs WHERE status = 'pr_created' AND pr_url != '' ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j := &Job{}
		var createdAt, updatedAt time.Time
		var lastReview sql.NullTime
		err := rows.Scan(&j.ID, &j.ChatID, &j.IssueID, &j.IssueTitle, &j.IssueBody, &j.IssueURL,
			&j.RepoURL, &j.Provider, &j.GitToken, &j.Agent, &j.AgentModel, &j.Status,
			&j.WorkspacePath, &j.BranchName, &j.PRURL, &j.NotificationMsgID, &j.ErrorMsg,
			&j.AgentOutput, &j.DefaultBranch, &j.Images, &j.GroupID, &j.Plan, &j.ProfileOutputs, &createdAt, &updatedAt, &lastReview)
		if err != nil {
			return nil, err
		}
		decTok, err := decryptToken(j.GitToken)
		if err != nil {
			return nil, err
		}
		j.GitToken = decTok
		j.CreatedAt = createdAt
		j.UpdatedAt = updatedAt
		if lastReview.Valid {
			j.LastReviewCheckAt = &lastReview.Time
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func SetJobLastReviewCheck(db *sql.DB, id int64, t time.Time) error {
	_, err := db.Exec(`UPDATE jobs SET last_review_check_at = ? WHERE id = ?`, t, id)
	return err
}
