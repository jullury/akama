package bot

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/jullury/akama/internal/agent"
	"github.com/jullury/akama/internal/config"
	"github.com/jullury/akama/internal/git"
	"github.com/jullury/akama/internal/job"
	"github.com/jullury/akama/internal/metrics"
	"github.com/jullury/akama/internal/storage"
)

const modelsPerPage = 8

// modelListCache holds the fetched model list per chat+agent so pagination
// stays consistent across page navigations. FetchModels re-launches
// `opencode models` on every call and can return a different total each
// time (or fail intermittently), which made the picker appear stuck on a
// page whose "Next" button no longer matched the actual list length.
var (
	modelListCache = make(map[string][]string)
	modelListMu    sync.RWMutex
)

func buildModelKeyboard(chatID int64, agentName string, page int, cfg *agent.Config) (tgbotapi.InlineKeyboardMarkup, string) {
	key := fmt.Sprintf("%d:%s", chatID, agentName)

	modelListMu.RLock()
	models, ok := modelListCache[key]
	modelListMu.RUnlock()

	if !ok {
		models = agent.FetchModels(agentName, cfg)
		modelListMu.Lock()
		modelListCache[key] = models
		modelListMu.Unlock()
	}
	total := len(models)
	if total == 0 {
		return tgbotapi.NewInlineKeyboardMarkup(), fmt.Sprintf("No models available for %s.", agentName)
	}

	// Clamp page to a valid range so navigation can never run off the end
	// of the list and silently reset back to page 1.
	maxPage := (total + modelsPerPage - 1) / modelsPerPage - 1
	if page < 0 {
		page = 0
	} else if page > maxPage {
		page = maxPage
	}

	start := page * modelsPerPage
	end := start + modelsPerPage
	if end > total {
		end = total
	}

	var rows [][]tgbotapi.InlineKeyboardButton
	for _, m := range models[start:end] {
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(m, "config:model:set:"+m),
		))
	}

	// Navigation row
	var navRow []tgbotapi.InlineKeyboardButton
	if page > 0 {
		navRow = append(navRow, tgbotapi.NewInlineKeyboardButtonData(
			"← Back", fmt.Sprintf("config:model:page:%s:%d", agentName, page-1),
		))
	}
	if end < total {
		navRow = append(navRow, tgbotapi.NewInlineKeyboardButtonData(
			"Next →", fmt.Sprintf("config:model:page:%s:%d", agentName, page+1),
		))
	}
	if len(navRow) > 0 {
		rows = append(rows, navRow)
	}

	// Action row: refresh model list or close the picker
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData("🔄 Rafraîchir", fmt.Sprintf("config:model:refresh:%s", agentName)),
		tgbotapi.NewInlineKeyboardButtonData("✕ Fermer", "config:model:close"),
	))

	title := fmt.Sprintf("Select %s model (page %d/%d):", agentName, page+1, (total+modelsPerPage-1)/modelsPerPage)
	return tgbotapi.NewInlineKeyboardMarkup(rows...), title
}

// clearModelListCache drops any cached model list for a chat+agent so the
// next picker open re-fetches the current list (e.g. after a model is set).
func clearModelListCache(chatID int64, agentName string) {
	modelListMu.Lock()
	delete(modelListCache, fmt.Sprintf("%d:%s", chatID, agentName))
	modelListMu.Unlock()
}

// refreshModelListCache drops the cached model list for a chat+agent and
// re-fetches it so the picker shows the current list of available models.
func refreshModelListCache(chatID int64, agentName string, cfg *agent.Config) []string {
	modelListMu.Lock()
	delete(modelListCache, fmt.Sprintf("%d:%s", chatID, agentName))
	models := agent.FetchModels(agentName, cfg)
	modelListCache[fmt.Sprintf("%d:%s", chatID, agentName)] = models
	modelListMu.Unlock()
	return models
}

func (b *Bot) handleQuickFix(chatID int64) {
	storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_quickfix_url", nil)
	b.send(chatID, "Paste the issue URL and I'll fix it immediately (no plan review):")
}

func (b *Bot) handleStart(chatID int64) {
	b.handleHelp(chatID)
}

func (b *Bot) handleHelp(chatID int64) {
	msg := `Akama — Coding agent orchestration system

Akama is a coding agent orchestration system controlled via Telegram. Send it a GitHub or GitLab issue URL — Akama clones the repo, runs an agent to fix the issue, pushes a branch, and opens a pull request, then notifies you when done.

Repository
/connect — connect repository account
/connections — list saved repo connections
/delete_connection — delete a specific connection
/disconnect — delete all connections for this chat

Jobs
/newissue — create a new issue
/issues — list completed issues
/queue — list pending and running jobs
/status — show last 10 jobs
/logs — view agent output for a job
/retry — retry a failed job
/cancel — reset conversation state
/done — mark job done and clean up
/followup — continue working on a job
/preview — preview diff for a job
/quickfix — fix an issue directly without plan review
/retry_all — retry all failed jobs

Settings
/config — configure git name, email, and model
/metrics — show internal metrics
/skills — browse and install skillhub.club skills
/update — update Akama server binary to the latest version
/update_agents — update agents to latest version
/version — show version information

Admin
/restart — restart the daemon (admin only)
/users — list authorized users
/add_user — add a user by Telegram user ID
/delete_user — delete a user by Telegram user ID

/start — welcome message
/help — show this message`
	b.send(chatID, msg)
}

func (b *Bot) handleConfig(chatID int64) {
	cfg, err := storage.GetUserConfig(b.JobsDB, chatID)
	if err != nil {
		b.send(chatID, fmt.Sprintf("Error loading config: %v", err))
		return
	}
	gitName := cfg.GitName
	if gitName == "" {
		gitName = "(not set — default: Akama)"
	}
	gitEmail := cfg.GitEmail
	if gitEmail == "" {
		gitEmail = "(not set — default: akama@bot)"
	}
	agentDisplay := cfg.Agent
	if agentDisplay == "" {
		agentDisplay = fmt.Sprintf("(not set — using %s)", b.Config.DefaultAgent)
	}
	model := cfg.AgentModel
	if model == "" {
		model = "(not set — using default)"
	}
	fullAutonomy := "off"
	if cfg.FullAutonomy {
		fullAutonomy = "on"
	}

	text := fmt.Sprintf("Current settings:\n\nGit Name:      %s\nGit Email:     %s\nAgent:         %s\nAI Model:      %s\nFull Autonomy: %s\n\nWhat would you like to change?",
		gitName, gitEmail, agentDisplay, model, fullAutonomy)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("Git Name", "config:git_name"),
			tgbotapi.NewInlineKeyboardButtonData("Git Email", "config:git_email"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("AI Model", "config:model"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(fmt.Sprintf("Full Autonomy: %s", strings.Title(fullAutonomy)), "config:full_autonomy:toggle"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("OpenCode providers", "config:opencode_provider"),
		),
	)
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ReplyMarkup = keyboard
	b.API.Send(msg)

	// Pré-charge les listes de modèles des deux agents en arrière-plan
	// pour que le sélecteur de modèle soit instantané à l'ouverture.
	go prefetchModelLists(chatID, b.agentConfig(chatID))
}

// prefetchModelLists récupère et met en cache la liste complète des modèles
// pour claude et opencode, afin que le sélecteur serve les pages depuis le
// cache sans avoir à appeler l'API à la volée.
func prefetchModelLists(chatID int64, cfg *agent.Config) {
	for _, agentName := range []string{"claude", "opencode"} {
		key := fmt.Sprintf("%d:%s", chatID, agentName)
		modelListMu.RLock()
		_, ok := modelListCache[key]
		modelListMu.RUnlock()
		if ok {
			continue // déjà en cache
		}
		models := agent.FetchModels(agentName, cfg)
		modelListMu.Lock()
		modelListCache[key] = models
		modelListMu.Unlock()
		log.Printf("prefetched %d models for %s (chat %d)", len(models), agentName, chatID)
	}
}

func (b *Bot) sendOpenCodeProviderList(chatID int64) {
	dbProviders, err := storage.GetOpenCodeProviders(b.JobsDB)
	if err != nil {
		b.send(chatID, fmt.Sprintf("Failed to load OpenCode providers: %v", err))
		return
	}

	// Combine DB-stored providers with providers configured on the host
	// (e.g. NVIDIA, Google) so the user sees everything that is connected.
	// Host-detected providers are marked "(host)" and cannot be removed from
	// Telegram; manage them in the local OpenCode install instead.
	byProvider := make(map[string]*storage.OpenCodeProvider)
	for _, p := range dbProviders {
		byProvider[p.Provider] = p
	}
	hostEnv := agent.HostOpenCodeProviders()
	for env, key := range hostEnv {
		provider := openCodeProviderFromEnv(env)
		if _, ok := byProvider[provider]; ok {
			continue // DB-stored provider takes precedence
		}
		byProvider[provider] = &storage.OpenCodeProvider{
			Provider: provider,
			APIKey:   key,
		}
	}

	// Stable ordering: DB-stored providers first, then host-detected ones.
	var ordered []*storage.OpenCodeProvider
	var hostOrdered []*storage.OpenCodeProvider
	hostSet := make(map[string]bool)
	for env := range hostEnv {
		hostSet[openCodeProviderFromEnv(env)] = true
	}
	for _, p := range dbProviders {
		ordered = append(ordered, p)
	}
	for _, p := range byProvider {
		if hostSet[p.Provider] {
			hostOrdered = append(hostOrdered, p)
		}
	}
	ordered = append(ordered, hostOrdered...)

	var lines []string
	lines = append(lines, "OpenCode providers")
	lines = append(lines, "")
	if len(ordered) == 0 {
		lines = append(lines, "No providers connected yet.")
	} else {
		lines = append(lines, "Connected providers:")
		for _, p := range ordered {
			keyDisplay := "—"
			if p.APIKey != "" {
				keyDisplay = strings.Repeat("*", 8)
			}
			suffix := ""
			if hostSet[p.Provider] {
				suffix = " (host)"
			}
			lines = append(lines, fmt.Sprintf("• %s%s — %s", p.Provider, suffix, keyDisplay))
		}
	}
	lines = append(lines, "")
	lines = append(lines, "Tap \"Add\" to connect a new provider.")

	var rows [][]tgbotapi.InlineKeyboardButton
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData("Add provider", "config:opencode_provider:add"),
	))
	if len(dbProviders) > 0 {
		var delRow []tgbotapi.InlineKeyboardButton
		for _, p := range dbProviders {
			delRow = append(delRow, tgbotapi.NewInlineKeyboardButtonData(
				fmt.Sprintf("Remove %s", p.Provider),
				fmt.Sprintf("config:opencode_provider:delete:%s", p.Provider),
			))
		}
		rows = append(rows, delRow)
	}
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData("Back", "config:back"),
	))

	msg := tgbotapi.NewMessage(chatID, strings.Join(lines, "\n"))
	msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(rows...)
	b.API.Send(msg)
}

// openCodeProviderFromEnv derives a provider id from an OpenCode env var
// name (e.g. "NVIDIA_API_KEY" -> "nvidia").
func openCodeProviderFromEnv(env string) string {
	env = strings.TrimSuffix(env, "_API_KEY")
	return strings.ToLower(env)
}

func (b *Bot) handleNewIssue(chatID int64) {
	conns, err := storage.ListConnections(b.JobsDB, chatID)
	if err != nil || len(conns) == 0 {
		b.send(chatID, "No repositories connected. Use /connect to add one first.")
		return
	}

	// Store connections in conv data so toggle callbacks can look them up.
	connData := make([]map[string]interface{}, 0, len(conns))
	for _, c := range conns {
		branch := c.DefaultBranch
		if branch == "" {
			branch = "main"
		}
		connData = append(connData, map[string]interface{}{
			"id":             float64(c.ID),
			"repo_url":       c.RepoURL,
			"provider":       c.Provider,
			"token":          c.GitToken,
			"default_branch": branch,
		})
	}
	storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_repo_select",
		map[string]interface{}{
			"connections":  connData,
			"selected_ids": []interface{}{},
		})

	msg := tgbotapi.NewMessage(chatID, "Select repositories for the new issue (tap to toggle, then press Done):")
	msg.ReplyMarkup = b.buildMultiRepoKeyboard(conns, nil)
	b.API.Send(msg)
}

func (b *Bot) buildMultiRepoKeyboard(conns []*storage.Connection, selectedIDs []int64) tgbotapi.InlineKeyboardMarkup {
	var rows [][]tgbotapi.InlineKeyboardButton
	selectedSet := make(map[int64]bool)
	for _, id := range selectedIDs {
		selectedSet[id] = true
	}
	for _, c := range conns {
		check := "☐"
		if selectedSet[c.ID] {
			check = "☑"
		}
		label := fmt.Sprintf("%s [%s] %s", check, c.Provider, c.RepoURL)
		data := fmt.Sprintf("newissue:toggle:%d", c.ID)
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(label, data),
		))
	}
	confirmLabel := "✓ Done selecting"
	if len(selectedIDs) > 0 {
		confirmLabel = fmt.Sprintf("✓ Done selecting (%d)", len(selectedIDs))
	}
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData(confirmLabel, "newissue:confirm"),
	))
	return tgbotapi.NewInlineKeyboardMarkup(rows...)
}

func (b *Bot) handleConnect(chatID int64) {
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("GitHub", "connect:github"),
			tgbotapi.NewInlineKeyboardButtonData("GitLab", "connect:gitlab"),
		),
	)
	msg := tgbotapi.NewMessage(chatID, "Select provider:")
	msg.ReplyMarkup = keyboard
	b.API.Send(msg)
}

func (b *Bot) handleConnections(chatID int64) {
	conns, err := storage.ListConnections(b.JobsDB, chatID)
	if err != nil {
		b.send(chatID, fmt.Sprintf("Error: %v", err))
		return
	}
	if len(conns) == 0 {
		b.send(chatID, "No saved connections. Use /connect to add one.")
		return
	}
	var rows [][]tgbotapi.InlineKeyboardButton
	for _, c := range conns {
		label := fmt.Sprintf("[%s] %s", c.Provider, c.RepoURL)
		agentLabel := "⚙️ Agent"
		if c.Agent != "" {
			agentLabel = fmt.Sprintf("⚙️ %s", c.Agent)
		}
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(label, fmt.Sprintf("connection_agent:%d", c.ID)),
			tgbotapi.NewInlineKeyboardButtonData(agentLabel, fmt.Sprintf("connection_agent:%d", c.ID)),
		))
	}
	msg := tgbotapi.NewMessage(chatID, "Saved connections:")
	msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(rows...)
	b.API.Send(msg)
}

func (b *Bot) handleDisconnect(chatID int64) {
	if err := storage.DeleteAllConnections(b.JobsDB, chatID); err != nil {
		b.send(chatID, fmt.Sprintf("Error: %v", err))
		return
	}
	b.send(chatID, "All connections removed.")
}

func (b *Bot) handleDeleteConnection(chatID int64) {
	conns, err := storage.FindConnectionsByChat(b.JobsDB, chatID)
	if err != nil {
		b.send(chatID, fmt.Sprintf("Error: %v", err))
		return
	}
	if len(conns) == 0 {
		b.send(chatID, "No saved connections. Use /connect to add one.")
		return
	}
	var rows [][]tgbotapi.InlineKeyboardButton
	for _, c := range conns {
		label := fmt.Sprintf("[%s] %s", c.Provider, c.RepoURL)
		data := fmt.Sprintf("connection:delete:%d", c.ID)
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(label, data),
		))
	}
	msg := tgbotapi.NewMessage(chatID, "Select a connection to delete:")
	msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(rows...)
	b.API.Send(msg)
}

func (b *Bot) showIssues(chatID int64, filterStatus string, page int) {
	const issuesPerPage = 5

	total, err := storage.CountJobsByChatIDAndStatus(b.JobsDB, chatID, filterStatus)
	if err != nil {
		b.send(chatID, fmt.Sprintf("Error: %v", err))
		return
	}

	if total == 0 {
		switch filterStatus {
		case "all":
			b.send(chatID, "No jobs.")
		case "", "open":
			b.send(chatID, "No active jobs.")
		default:
			b.send(chatID, fmt.Sprintf("No %s jobs.", filterStatus))
		}
		return
	}

	offset := page * issuesPerPage
	if offset >= total {
		page = 0
		offset = 0
	}

	jobs, err := storage.ListJobsByChatIDWithOffset(b.JobsDB, chatID, filterStatus, issuesPerPage, offset)
	if err != nil {
		b.send(chatID, fmt.Sprintf("Error: %v", err))
		return
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Jobs (%s) - page %d/%d:\n", filterStatus, page+1, (total+issuesPerPage-1)/issuesPerPage))
	for _, j := range jobs {
		sb.WriteString(fmt.Sprintf("\n[#%d] %s — %s (%s)", j.ID, j.IssueTitle, j.Status, j.Provider))
		if j.PRURL != "" {
			sb.WriteString("\n  " + j.PRURL)
		}
		if j.ErrorMsg != "" {
			sb.WriteString("\n  Error: " + j.ErrorMsg)
		}
		sb.WriteString("\n")
	}

	var rows [][]tgbotapi.InlineKeyboardButton
	var navRow []tgbotapi.InlineKeyboardButton
	if page > 0 {
		navRow = append(navRow, tgbotapi.NewInlineKeyboardButtonData("← Back", fmt.Sprintf("issues:%s:page:%d", filterStatus, page-1)))
	}
	if offset+issuesPerPage < total {
		navRow = append(navRow, tgbotapi.NewInlineKeyboardButtonData("Next →", fmt.Sprintf("issues:%s:page:%d", filterStatus, page+1)))
	}
	if len(navRow) > 0 {
		rows = append(rows, navRow)
	}

	msg := tgbotapi.NewMessage(chatID, sb.String())
	if len(rows) > 0 {
		msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(rows...)
	}
	b.API.Send(msg)
}

func (b *Bot) handleQueue(chatID int64) {
	jobs, err := storage.ListJobsByChatID(b.JobsDB, chatID, 20)
	if err != nil {
		b.send(chatID, fmt.Sprintf("Error: %v", err))
		return
	}

	var active []*storage.Job
	for _, j := range jobs {
		if j.Status == "pending" || j.Status == "running" || j.Status == "awaiting_input" {
			active = append(active, j)
		}
	}

	if len(active) == 0 {
		b.send(chatID, "No jobs in queue.")
		return
	}

	var sb strings.Builder
	sb.WriteString("Active jobs:\n")
	for _, j := range active {
		sb.WriteString(fmt.Sprintf("- [#%d] %s — %s (%s)\n", j.ID, j.IssueTitle, j.Status, j.Provider))
	}
	b.send(chatID, sb.String())
}

const jobsPerPage = 10

func (b *Bot) handleStatus(chatID int64, page int) {

	total, err := storage.CountAllJobs(b.JobsDB)
	if err != nil {
		b.send(chatID, fmt.Sprintf("Error: %v", err))
		return
	}

	if total == 0 {
		b.send(chatID, "No jobs yet.")
		return
	}

	offset := page * jobsPerPage
	if offset >= total {
		page = 0
		offset = 0
	}

	jobs, err := storage.ListJobs(b.JobsDB, jobsPerPage, offset)
	if err != nil {
		b.send(chatID, fmt.Sprintf("Error: %v", err))
		return
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Recent jobs (page %d/%d):\n", page+1, (total+jobsPerPage-1)/jobsPerPage))
	for _, j := range jobs {
		repoDisplay := j.RepoURL
		if owner, repo, err := git.OwnerRepo(j.RepoURL); err == nil {
			repoDisplay = owner + "/" + repo
		}
		sb.WriteString(fmt.Sprintf("- [#%d] %s - %s - %s (%s)\n", j.ID, j.IssueTitle, repoDisplay, j.Status, j.Provider))
	}

	var rows [][]tgbotapi.InlineKeyboardButton
	var navRow []tgbotapi.InlineKeyboardButton
	if page > 0 {
		navRow = append(navRow, tgbotapi.NewInlineKeyboardButtonData("← Back", fmt.Sprintf("status:page:%d", page-1)))
	}
	if offset+jobsPerPage < total {
		navRow = append(navRow, tgbotapi.NewInlineKeyboardButtonData("Next →", fmt.Sprintf("status:page:%d", page+1)))
	}
	if len(navRow) > 0 {
		rows = append(rows, navRow)
	}

	msg := tgbotapi.NewMessage(chatID, sb.String())
	if len(rows) > 0 {
		msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(rows...)
	}
	b.API.Send(msg)
}

func (b *Bot) showLogs(chatID int64, jobID int64) {
	j, err := storage.GetJob(b.JobsDB, jobID)
	if err != nil || j == nil || j.ChatID != chatID {
		b.send(chatID, "Job not found.")
		return
	}

	if j.AgentOutput == "" {
		if j.ErrorMsg != "" {
			b.send(chatID, fmt.Sprintf("Job #%d failed:\n\n%s", jobID, j.ErrorMsg))
		} else {
			b.send(chatID, fmt.Sprintf("Job #%d has no output yet (status: %s).", jobID, j.Status))
		}
		return
	}

	output := agent.ParseOutput(j.Agent, j.AgentOutput)
	if output == "" {
		output = j.AgentOutput
	}
	const maxLen = 4000
	if len(output) > maxLen {
		output = output[:maxLen] + "\n...[truncated]"
	}
	b.send(chatID, fmt.Sprintf("Job #%d output:\n\n%s", jobID, output))
}

func (b *Bot) handlePreview(chatID int64, jobID int64) {
	j, err := storage.GetJob(b.JobsDB, jobID)
	if err != nil || j == nil || j.ChatID != chatID {
		b.send(chatID, "Job not found.")
		return
	}
	if j.WorkspacePath == "" {
		b.send(chatID, fmt.Sprintf("Job #%d has no workspace (already cleaned up).", jobID))
		return
	}
	if _, err := os.Stat(j.WorkspacePath); os.IsNotExist(err) {
		b.send(chatID, fmt.Sprintf("Workspace for job #%d no longer exists.", jobID))
		return
	}
	diff := git.Diff(j.WorkspacePath)
	if diff == "" {
		b.send(chatID, fmt.Sprintf("No diff available for job #%d.", jobID))
		return
	}
	header := fmt.Sprintf("📋 Diff for job #%d: %s", jobID, j.IssueTitle)
	b.send(chatID, header)
	const chunkSize = 4000
	for len(diff) > 0 {
		end := chunkSize
		if end > len(diff) {
			end = len(diff)
		}
		b.send(chatID, "```\n"+diff[:end]+"\n```")
		diff = diff[end:]
	}
}

func (b *Bot) retryJob(chatID int64, jobID int64) {
	j, err := storage.GetJob(b.JobsDB, jobID)
	if err != nil || j == nil || j.ChatID != chatID {
		b.send(chatID, "Job not found.")
		return
	}
	if j.Status != "failed" && j.Status != "awaiting_token_refresh" {
		b.send(chatID, fmt.Sprintf("Job #%d is not retryable (status: %s). Only failed or token-expired jobs can be retried.", jobID, j.Status))
		return
	}

	// If the job was awaiting token refresh, check whether the connection
	// token has been updated since. If so, sync it to the job before resuming.
	if j.Status == "awaiting_token_refresh" {
		if conn, err := storage.FindConnectionByRepo(b.JobsDB, chatID, j.RepoURL); err == nil && conn != nil {
			if conn.GitToken != j.GitToken {
				j.GitToken = conn.GitToken
				if err := storage.UpdateJobToken(b.JobsDB, jobID, conn.GitToken); err != nil {
					log.Printf("retryJob: failed to sync token: %v", err)
				}
			}
		}
	}

	if err := storage.SetJobStatus(b.JobsDB, jobID, "pending"); err != nil {
		b.send(chatID, fmt.Sprintf("Failed to reset job: %v", err))
		return
	}

	b.send(chatID, fmt.Sprintf("Retrying job #%d: %s", jobID, j.IssueTitle))
	job.Run(b.ctx, jobID)
}

func (b *Bot) handleRetryAll(chatID int64) {
	jobs, err := storage.ListFailedJobsByChatID(b.JobsDB, chatID)
	if err != nil || len(jobs) == 0 {
		b.send(chatID, "No failed jobs to retry.")
		return
	}
	var parts []string
	for _, j := range jobs {
		storage.SetJobStatus(b.JobsDB, j.ID, "pending")
		job.Run(b.ctx, j.ID)
		parts = append(parts, fmt.Sprintf("#%d (%s)", j.ID, j.IssueTitle))
	}
	b.send(chatID, fmt.Sprintf("Retrying %d jobs:\n%s", len(jobs), strings.Join(parts, "\n")))
}

func (b *Bot) doneJob(chatID int64, jobID int64) {
	j, err := storage.GetJob(b.JobsDB, jobID)
	if err != nil {
		b.send(chatID, fmt.Sprintf("Error: %v", err))
		return
	}
	if j == nil || j.ChatID != chatID {
		b.send(chatID, "Job not found.")
		return
	}

	storage.SetJobStatus(b.JobsDB, jobID, "done")
	storage.ResetConversation(b.JobsDB, chatID, "telegram")

	// Each job owns its own workspace — clean it up when done
	if j.WorkspacePath != "" {
		os.RemoveAll(j.WorkspacePath)
	}
	b.send(chatID, fmt.Sprintf("Job %d marked as done. Workspace cleaned up.", jobID))
}

func (b *Bot) doneAll(chatID int64) {
	jobs, err := storage.ListJobsByChatID(b.JobsDB, chatID, 200)
	if err != nil {
		b.send(chatID, fmt.Sprintf("Error: %v", err))
		return
	}

	cleanedPaths := make(map[string]bool)
	count := 0
	for _, j := range jobs {
		if j.Status == "pr_created" || j.Status == "failed" || j.Status == "done" {
			storage.SetJobStatus(b.JobsDB, j.ID, "done")

			// Each job owns its own workspace — clean it up
			if j.WorkspacePath != "" && !cleanedPaths[j.WorkspacePath] {
				os.RemoveAll(j.WorkspacePath)
				cleanedPaths[j.WorkspacePath] = true
			}
			count++
		}
	}
	storage.ResetConversation(b.JobsDB, chatID, "telegram")
	b.send(chatID, fmt.Sprintf("Cleaned up %d jobs.", count))
}

func (b *Bot) startFollowUp(chatID int64, jobID int64) {
	j, err := storage.GetJob(b.JobsDB, jobID)
	if err != nil || j == nil || j.ChatID != chatID {
		b.send(chatID, "Job not found.")
		return
	}

	if j.Status == "running" {
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_followup", map[string]interface{}{
			"job_id":    float64(jobID),
			"queued":    true,
		})
		b.send(chatID, fmt.Sprintf("Job #%d is still working. Send your message and it will be processed when the job completes.", jobID))
		return
	}

	if j.Status != "pr_created" && j.Status != "updating" {
		b.send(chatID, fmt.Sprintf("Follow-up not available for job with status '%s'. Use /followup when the job has a PR ready.", j.Status))
		return
	}

	storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_followup", map[string]interface{}{"job_id": float64(jobID)})
	b.send(chatID, fmt.Sprintf("Job #%d is ready for follow-up. Send your message to continue working on it.", jobID))
}

func (b *Bot) handleCancelJob(chatID int64, jobID int64) {
	j, err := storage.GetJob(b.JobsDB, jobID)
	if err != nil || j == nil || j.ChatID != chatID {
		b.send(chatID, "Job not found.")
		return
	}
	if j.Status != "running" && j.Status != "pending" && j.Status != "awaiting_input" {
		b.send(chatID, fmt.Sprintf("Job #%d is not active (status: %s).", jobID, j.Status))
		return
	}
	job.CancelJob(jobID)
	storage.SetJobFailed(b.JobsDB, jobID, "cancelled by user")
	storage.ResetConversation(b.JobsDB, chatID, "telegram")
	b.send(chatID, fmt.Sprintf("Job #%d cancelled.", jobID))
}

func (b *Bot) handleSkills(chatID int64) {
	var sb strings.Builder
	sb.WriteString("Available skills from skillhub.club:\n\n")
	for i, s := range agent.BuiltinSkills {
		prefix := "  "
		suffix := ""
		if s.Required {
			prefix = "★ "
			suffix = " (always active)"
		}
		sb.WriteString(fmt.Sprintf("%s%d. %s — %s%s\n", prefix, i+1, s.Name, s.Description, suffix))
	}
	sb.WriteString("\n★ = required skill, always injected into every agent prompt.\nTap to install, or use + to add a custom skill by ID.")

	var rows [][]tgbotapi.InlineKeyboardButton
	for i, s := range agent.BuiltinSkills {
		label := s.Name
		if s.Required {
			label = "★ " + label
		}
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(label, fmt.Sprintf("skills:install:%d", i)),
		))
	}
	rows = append(rows, tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData("+ Custom skill by ID", "skills:custom"),
	))

	msg := tgbotapi.NewMessage(chatID, sb.String())
	msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(rows...)
	b.API.Send(msg)
}

func (b *Bot) installSkill(chatID int64, s agent.Skill) {
	if err := agent.InstallSkill(s); err != nil {
		b.send(chatID, fmt.Sprintf("Failed to install skill %s: %v", s.Name, err))
	} else {
		b.send(chatID, fmt.Sprintf("✅ Skill installed: %s", s.Name))
	}
}

func (b *Bot) handleUpdateAgents(chatID int64) {
	b.send(chatID, "Updating agents to latest version...")
	results := agent.UpdateAll()
	var msg strings.Builder
	msg.WriteString("Agent update results:\n")
	for name, err := range results {
		if err != nil {
			msg.WriteString(fmt.Sprintf("- %s: failed (%v)\n", name, err))
		} else {
			msg.WriteString(fmt.Sprintf("- %s: updated\n", name))
		}
	}
	b.send(chatID, msg.String())
}

type githubRelease struct {
	TagName string `json:"tag_name"`
}

func getLatestVersion() (string, error) {
	resp, err := http.Get("https://api.github.com/repos/jullury/akama/releases/latest")
	if err != nil {
		return "", fmt.Errorf("fetch release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return "", fmt.Errorf("unexpected status: %d", resp.StatusCode)
	}

	var release githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}

	return strings.TrimPrefix(release.TagName, "v"), nil
}

func isNewerVersion(latest, current string) bool {
	latest = strings.TrimPrefix(latest, "v")
	current = strings.TrimPrefix(current, "v")

	if latest == current {
		return false
	}

	latestParts := strings.Split(latest, ".")
	currentParts := strings.Split(current, ".")

	for i := 0; i < len(latestParts) && i < len(currentParts); i++ {
		l, _ := strconv.Atoi(latestParts[i])
		c, _ := strconv.Atoi(currentParts[i])
		if l > c {
			return true
		}
		if l < c {
			return false
		}
	}

	return len(latestParts) > len(currentParts)
}

func (b *Bot) handleUsers(chatID int64) {
	if !storage.IsAdmin(b.JobsDB, chatID) {
		b.send(chatID, "Only the admin can list users.")
		return
	}
	users, err := storage.ListAuthorizedUsers(b.JobsDB)
	if err != nil {
		b.send(chatID, fmt.Sprintf("Error: %v", err))
		return
	}
	if len(users) == 0 {
		b.send(chatID, "No authorized users.")
		return
	}
	var sb strings.Builder
	sb.WriteString("Authorized users:\n")
	for _, u := range users {
		sb.WriteString(fmt.Sprintf("- %d (%s)\n", u.ChatID, u.Role))
	}
	b.send(chatID, sb.String())
}

func (b *Bot) handleUpdateCommand(chatID int64) {
	currentVersion := config.Version
	if currentVersion == "dev" {
		b.send(chatID, "Running dev build, cannot check for updates.")
		return
	}

	b.send(chatID, fmt.Sprintf("Current version: %s\nChecking for updates...", currentVersion))

	latest, err := getLatestVersion()
	if err != nil {
		b.send(chatID, fmt.Sprintf("Failed to check latest version: %v", err))
		return
	}

	if !isNewerVersion(latest, currentVersion) {
		b.send(chatID, "Already running the latest version.")
		return
	}

	b.send(chatID, fmt.Sprintf("New version available: %s\n\nDo you want to update now?", latest))

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("Yes, update", "update:confirm"),
			tgbotapi.NewInlineKeyboardButtonData("No, cancel", "update:cancel"),
		),
	)
	msg := tgbotapi.NewMessage(chatID, "Press a button to continue:")
	msg.ReplyMarkup = keyboard
	b.API.Send(msg)
}

func (b *Bot) handleUpdateConfirm(chatID int64) {
	b.send(chatID, "Downloading and installing update...")

	finalPath, err := b.downloadUpdate()
	if err != nil {
		b.send(chatID, fmt.Sprintf("Update failed: %v", err))
		return
	}

	exePath, err := os.Executable()
	if err != nil {
		b.send(chatID, fmt.Sprintf("Could not determine binary path: %v", err))
		return
	}

	if finalPath != exePath {
		b.send(chatID, fmt.Sprintf("Note: %s is not writable without elevation.\nUpdated binary installed to: %s\nRun it directly or add %s to your PATH.", filepath.Dir(exePath), finalPath, filepath.Dir(finalPath)))
	}

	if os.Getpid() == 1 {
		// Docker mode: stage the correct host-OS binary so that the next
		// `akama start` on the host picks it up and rebuilds the image.
		if err := stageHostBinaryUpdate(); err != nil {
			b.send(chatID, fmt.Sprintf("Warning: could not stage host binary update: %v\nRun `akama start` to rebuild the container manually.", err))
		} else {
			b.send(chatID, "Update staged. Run `akama start` on the host to rebuild the container with the new version.")
		}
	} else {
		b.send(chatID, "Update installed. Restarting now...")
		if err := spawnDetachedRestart(finalPath); err != nil {
			b.send(chatID, fmt.Sprintf("Failed to schedule restart: %v", err))
			return
		}
	}

	// Signal ourselves to shut down cleanly.
	signalSelf()
}

// stageHostBinaryUpdate reads ~/.akama/.host_info (written by `akama start` on
// the host) to determine the host OS/arch, downloads the matching release
// binary to ~/.akama/akama-update, and writes ~/.akama/.pending-host-update so
// that the next `akama start` applies the update before rebuilding the image.
func stageHostBinaryUpdate() error {
	configDir := "/root/.akama"
	infoPath := filepath.Join(configDir, ".host_info")

	data, err := os.ReadFile(infoPath)
	if err != nil {
		return fmt.Errorf("read host info: %w (run `akama start` once to register host info)", err)
	}

	hostGOOS, hostGOARCH := runtime.GOOS, runtime.GOARCH
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "GOOS":
			hostGOOS = v
		case "GOARCH":
			hostGOARCH = v
		}
	}

	asset := fmt.Sprintf("akama-%s-%s", hostGOOS, hostGOARCH)
	url := fmt.Sprintf("https://github.com/jullury/akama/releases/latest/download/%s", asset)

	resp, err := http.Get(url)
	if err != nil {
		return fmt.Errorf("download %s: %w", asset, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download %s: HTTP %d", asset, resp.StatusCode)
	}

	updatePath := filepath.Join(configDir, "akama-update")
	f, err := os.OpenFile(updatePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)
	if err != nil {
		return fmt.Errorf("create update file: %w", err)
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return fmt.Errorf("write update file: %w", err)
	}
	f.Close()

	sentinelPath := filepath.Join(configDir, ".pending-host-update")
	return os.WriteFile(sentinelPath, []byte("pending"), 0644)
}

func (b *Bot) handleVersionCommand(chatID int64) {
	msg := fmt.Sprintf("Akama %s\nBuild time: %s\nPlatform: %s",
		config.Version, config.BuildTime, config.BuildPlatform)
	b.send(chatID, msg)
}

func (b *Bot) handleMetrics(chatID int64) {
	b.send(chatID, metrics.Summary())
}

func (b *Bot) handleRestartCommand(chatID int64) {
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("Yes, restart", "restart:confirm"),
			tgbotapi.NewInlineKeyboardButtonData("No, cancel", "restart:cancel"),
		),
	)
	msg := tgbotapi.NewMessage(chatID, "Are you sure you want to restart the daemon?")
	msg.ReplyMarkup = keyboard
	b.API.Send(msg)
}

func (b *Bot) handleRestartConfirm(chatID int64) {
	b.send(chatID, "Restarting now...")

	exePath, err := os.Executable()
	if err != nil {
		b.send(chatID, fmt.Sprintf("Could not determine binary path: %v", err))
		return
	}

	if os.Getpid() != 1 {
		if err := spawnDetachedRestart(exePath); err != nil {
			b.send(chatID, fmt.Sprintf("Failed to schedule restart: %v", err))
			return
		}
	}

	signalSelf()
}

func (b *Bot) downloadUpdate() (string, error) {
	goos := runtime.GOOS
	arch := runtime.GOARCH

	asset := fmt.Sprintf("akama-%s-%s", goos, arch)
	url := fmt.Sprintf("https://github.com/jullury/akama/releases/latest/download/%s", asset)

	resp, err := http.Get(url)
	if err != nil {
		return "", fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return "", fmt.Errorf("download failed: %d", resp.StatusCode)
	}

	exePath, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("get executable path: %w", err)
	}

	tmpPath := filepath.Join(os.TempDir(), "akama-update")
	out, err := os.Create(tmpPath)
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	defer out.Close()

	if _, err := io.Copy(out, resp.Body); err != nil {
		return "", fmt.Errorf("write file: %w", err)
	}
	out.Close()

	if err := os.Chmod(tmpPath, 0755); err != nil {
		return "", fmt.Errorf("chmod: %w", err)
	}

	installDir := filepath.Dir(exePath)
	if err := checkWriteAccess(installDir); err == nil {
		if err := os.Rename(tmpPath, exePath); err != nil {
			if mvErr := exec.Command("mv", tmpPath, exePath).Run(); mvErr != nil {
				return "", fmt.Errorf("replace binary: %w", err)
			}
		}
		return exePath, nil
	}

	// Not writable without elevation (e.g. /usr/local/bin owned by root). Fall
	// back to a user-writable directory so updating never requires sudo or
	// admin privileges. Works on Linux and macOS.
	userBin := userBinDir()
	if err := os.MkdirAll(userBin, 0755); err != nil {
		return "", fmt.Errorf("cannot write to %s and cannot create %s: %w", installDir, userBin, err)
	}
	finalPath := filepath.Join(userBin, filepath.Base(exePath))
	if err := os.Rename(tmpPath, finalPath); err != nil {
		if mvErr := exec.Command("mv", tmpPath, finalPath).Run(); mvErr != nil {
			return "", fmt.Errorf("replace binary: %w", err)
		}
	}
	return finalPath, nil
}

// userBinDir returns a user-writable directory for executables, without
// requiring sudo or admin privileges: ~/.local/bin
func userBinDir() string {
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "bin")
	}
	return ""
}

func checkWriteAccess(dir string) error {
	testFile := filepath.Join(dir, ".write-test")
	if err := os.WriteFile(testFile, []byte("test"), 0644); err != nil {
		return err
	}
	os.Remove(testFile)
	return nil
}
