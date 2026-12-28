package job

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/jullury/akama/internal/agent"
	"github.com/jullury/akama/internal/git"
	"github.com/jullury/akama/internal/provider"
	"github.com/jullury/akama/internal/storage"
)

func RunFollowUp(ctx context.Context, jobID int64, userText string, jobsDB *sql.DB, bot *tgbotapi.BotAPI, agentCfg *agent.Config) {
	j, err := storage.GetJob(jobsDB, jobID)
	if err != nil {
		log.Printf("get job %d: %v", jobID, err)
		return
	}

	// Check if this is part of a group
	if j.GroupID != "" {
		runGroupedFollowUp(ctx, j, userText, jobsDB, bot, agentCfg)
		return
	}

	// Check question limit to prevent infinite loops
	const maxQuestions = 3
	questionCount, err := storage.GetQuestionCount(jobsDB, jobID)
	if err != nil {
		log.Printf("[RunFollowUp] Failed to get question count: %v", err)
	}
	if questionCount >= maxQuestions {
		log.Printf("[RunFollowUp] Job %d hit question limit (%d), forcing completion", jobID, questionCount)
		storage.SetJobStatus(jobsDB, jobID, "running")
		bot.Send(tgbotapi.NewMessage(j.ChatID, fmt.Sprintf("Agent asked %d questions — proceeding with current changes.", questionCount)))
	}

	// Refresh git token from connection so follow-ups pick up refreshed tokens.
	if conn, err := storage.FindConnectionByRepo(jobsDB, j.ChatID, j.RepoURL); err == nil && conn != nil {
		if conn.GitToken != j.GitToken {
			log.Printf("[RunFollowUp] Refreshing token from connection for job %d", jobID)
			j.GitToken = conn.GitToken
			if err := storage.UpdateJobToken(jobsDB, jobID, conn.GitToken); err != nil {
				log.Printf("[RunFollowUp] Failed to update job token: %v", err)
			}
		}
	}

	storage.SetJobStatus(jobsDB, jobID, "updating")

	// Re-clone the workspace if it was cleaned up (e.g. by /done, failJob, or
	// the workspace cleanup cron). Without this, WritePrompt and the agent run
	// would fail with "no such file or directory".
	if err := ensureWorkspace(ctx, j); err != nil {
		failFollowUp(jobsDB, bot, j, fmt.Sprintf("re-clone workspace: %v", err))
		return
	}

	userCfg, err := storage.GetUserConfig(jobsDB, j.ChatID)
	if err != nil {
		log.Printf("get user config: %v", err)
	}
	gitName, gitEmail := "", ""
	if userCfg != nil {
		gitName = userCfg.GitName
		gitEmail = userCfg.GitEmail
	}

	prompt := agent.BuildFollowUpPrompt(userText)
	promptPath, err := agent.WritePrompt(j.WorkspacePath, j.Agent, prompt)
	if err != nil {
		failFollowUp(jobsDB, bot, j, fmt.Sprintf("write prompt: %v", err))
		return
	}

	var followUpOutput string
	if err := withRetry(ctx, "agent run", 3, func() error {
		var e error
		followUpOutput, e = agent.Run(ctx, j.Agent, j.AgentModel, j.WorkspacePath, promptPath, agentCfg)
		return e
	}); err != nil {
		failFollowUp(jobsDB, bot, j, fmt.Sprintf("agent run: %v", err))
		return
	}

	followUpText := agent.ParseOutput(j.Agent, followUpOutput)
	if followUpText != "" {
		notifyChunked(bot, j.ChatID, fmt.Sprintf("📋 [%s] Agent output:", j.Provider), followUpText)
	}

	// QA phase after follow-up implementation (before commit/push).
	qaOutput, qaErr := runProfileWithHeartbeat(ctx, bot, j.ChatID, j.Provider, agent.ProfileQA, j.Agent, j.AgentModel, j.WorkspacePath, agent.ProfilePrompt(agent.ProfileQA, j.IssueTitle, j.IssueBody, j.WorkspacePath, followUpText), agentCfg)
	if qaErr != nil {
		log.Printf("[RunFollowUp] QA phase failed: %v", qaErr)
		notify(bot, j.ChatID, fmt.Sprintf("⚠️ [%s] QA phase could not run: %v", j.Provider, qaErr))
	} else if agent.IsQAFailure(qaOutput) {
		notify(bot, j.ChatID, fmt.Sprintf("🔍 [%s] QA found defects in follow-up changes; attempting auto-repair.", j.Provider))
		notifyChunked(bot, j.ChatID, "QA Report:", qaOutput)

		// One auto-repair iteration: feed QA defects back to the agent.
		repairPrompt := agent.BuildFollowUpPrompt(fmt.Sprintf("Fix the following QA defects:\n\n%s\n\nApply the necessary fixes to the codebase. Do not open a pull request; only make code changes.", qaOutput))
		repairPath, wErr := agent.WritePrompt(j.WorkspacePath, j.Agent, repairPrompt)
		if wErr == nil {
			if rErr := withRetry(ctx, "agent repair", 2, func() error {
				var e error
				_, e = agent.Run(ctx, j.Agent, j.AgentModel, j.WorkspacePath, repairPath, agentCfg)
				return e
			}); rErr != nil {
				log.Printf("[RunFollowUp] auto-repair failed: %v", rErr)
				notify(bot, j.ChatID, fmt.Sprintf("❌ [%s] Auto-repair failed: %v", j.Provider, rErr))
			}
			os.Remove(repairPath)
		}
	}

	// Check if agent asked a question
	if agent.IsQuestion(followUpText) {
		newCount, err := storage.IncrementQuestionCount(jobsDB, jobID)
		if err != nil {
			log.Printf("[RunFollowUp] Failed to increment question count: %v", err)
		}
		log.Printf("[RunFollowUp] Agent asked question (count: %d)", newCount)
	}

	branchName := j.BranchName
	if branchName == "" {
		branchName = fmt.Sprintf("fix/issue-%s", j.IssueID)
	}

	commitMsg, prBody := agent.GenerateSummary(ctx, j.Agent, j.AgentModel, j.WorkspacePath, j.IssueURL, agentCfg)
	if err := git.Commit(j.WorkspacePath, branchName, j.GitToken, gitName, gitEmail, commitMsg); err != nil {
		failFollowUp(jobsDB, bot, j, fmt.Sprintf("git commit: %v", err))
		return
	}
	if err := withRetry(ctx, "git push", 3, func() error {
		return git.Push(j.WorkspacePath, branchName, j.GitToken)
	}); err != nil {
		failFollowUp(jobsDB, bot, j, fmt.Sprintf("git push: %v", err))
		return
	}

	// awaiting_input means no PR was created yet — create it now.
	if j.Status == "awaiting_input" || j.PRURL == "" {
		var prURL string
		if err := withRetry(ctx, "create PR", 3, func() error {
			var e error
			switch j.Provider {
			case "github":
				prURL, e = provider.CreateGitHubPR(j.RepoURL, j.GitToken, j.IssueTitle, branchName, j.DefaultBranch, prBody)
			case "gitlab":
				prURL, e = provider.CreateGitLabMR(j.RepoURL, j.GitToken, j.IssueTitle, branchName, j.DefaultBranch, prBody)
			}
			if e != nil && provider.IsPRAlreadyExists(e) {
				prURL, e = provider.FindExistingPR(j.RepoURL, j.GitToken, branchName, j.Provider)
			}
			return e
		}); err != nil {
			failFollowUp(jobsDB, bot, j, fmt.Sprintf("create PR: %v", err))
			return
		}
		storage.SetJobPRCreated(jobsDB, jobID, branchName, prURL)
		j.PRURL = prURL
	}

	storage.SetJobStatus(jobsDB, jobID, "pr_created")
	msg := tgbotapi.NewMessage(j.ChatID, fmt.Sprintf("[%s] Updated — %s\n\nReply to the PR message or use /followup %d for more changes.", j.Provider, j.PRURL, jobID))
	sent, _ := bot.Send(msg)
	if sent.MessageID != 0 {
		storage.SetJobNotifMsgID(jobsDB, jobID, int64(sent.MessageID))
	}

	storage.ResetConversation(jobsDB, j.ChatID, "telegram")
	os.Remove(promptPath)
}

// resolveGroupWorkspace returns the shared parent directory for a group of jobs.
// Each job's WorkspacePath is a subdirectory under the shared workspace (e.g.
// {shared}/{owner}-{repo}), so the shared workspace is the parent directory of
// any job's WorkspacePath.
func resolveGroupWorkspace(primary *storage.Job, jobs []*storage.Job) string {
	if primary != nil && primary.WorkspacePath != "" {
		return filepath.Dir(primary.WorkspacePath)
	}
	if len(jobs) > 0 && jobs[0] != nil && jobs[0].WorkspacePath != "" {
		return filepath.Dir(jobs[0].WorkspacePath)
	}
	return ""
}

func runGroupedFollowUp(ctx context.Context, primary *storage.Job, userText string, jobsDB *sql.DB, bot *tgbotapi.BotAPI, agentCfg *agent.Config) {
	jobs, err := storage.FindJobsByGroupID(jobsDB, primary.GroupID)
	if err != nil || len(jobs) == 0 {
		log.Printf("runGroupedFollowUp: no jobs found for group %s: %v", primary.GroupID, err)
		return
	}

	chatID := primary.ChatID
	groupWorkspace := resolveGroupWorkspace(primary, jobs)

	// Set all jobs to updating
	for _, j := range jobs {
		storage.SetJobStatus(jobsDB, j.ID, "updating")

		// Refresh tokens
		if conn, err := storage.FindConnectionByRepo(jobsDB, j.ChatID, j.RepoURL); err == nil && conn != nil {
			if conn.GitToken != j.GitToken {
				j.GitToken = conn.GitToken
				storage.UpdateJobToken(jobsDB, j.ID, conn.GitToken)
			}
		}
	}

	// Re-clone each repo's subdirectory if the group workspace was cleaned up.
	for _, j := range jobs {
		owner, repo, _ := git.OwnerRepo(j.RepoURL)
		clonePath := j.WorkspacePath
		if clonePath == "" {
			clonePath = filepath.Join(groupWorkspace, fmt.Sprintf("%s-%s", owner, repo))
			storage.SetJobWorkspace(jobsDB, j.ID, clonePath)
		}
		if _, err := os.Stat(filepath.Join(clonePath, ".git")); err == nil {
			continue // workspace exists
		}
		// Workspace missing — re-clone and checkout the branch we pushed to.
		branch := j.BranchName
		if branch == "" {
			branch = j.DefaultBranch
		}
		os.MkdirAll(clonePath, 0755)
		if err := withRetry(ctx, "git clone", 3, func() error {
			return git.Clone(j.RepoURL, j.GitToken, clonePath, branch)
		}); err != nil {
			failFollowUp(jobsDB, bot, j, fmt.Sprintf("re-clone %s/%s: %v", owner, repo, err))
			continue
		}
		log.Printf("[runGroupedFollowUp] Re-cloned %s/%s at %s (branch %s)", owner, repo, clonePath, branch)
	}

	userCfg, _ := storage.GetUserConfig(jobsDB, chatID)
	gitName, gitEmail := "", ""
	if userCfg != nil {
		gitName = userCfg.GitName
		gitEmail = userCfg.GitEmail
	}

	prompt := agent.BuildFollowUpPrompt(userText)
	promptPath, err := agent.WritePrompt(groupWorkspace, primary.Agent, prompt)
	if err != nil {
		for _, j := range jobs {
			failFollowUp(jobsDB, bot, j, fmt.Sprintf("write prompt: %v", err))
		}
		return
	}

	var followUpOutput string
	if err := withRetry(ctx, "agent run", 3, func() error {
		var e error
		followUpOutput, e = agent.Run(ctx, primary.Agent, primary.AgentModel, groupWorkspace, promptPath, agentCfg)
		return e
	}); err != nil {
		for _, j := range jobs {
			failFollowUp(jobsDB, bot, j, fmt.Sprintf("agent run: %v", err))
		}
		return
	}

	followUpText := agent.ParseOutput(primary.Agent, followUpOutput)
	if followUpText != "" {
		notifyChunked(bot, chatID, "📋 Agent output across all repositories:", followUpText)
	}

	// QA phase after grouped follow-up implementation (before commit/push).
	qaOutput, qaErr := runProfileWithHeartbeat(ctx, bot, chatID, primary.Provider, agent.ProfileQA, primary.Agent, primary.AgentModel, groupWorkspace, agent.ProfilePrompt(agent.ProfileQA, primary.IssueTitle, primary.IssueBody, groupWorkspace, followUpText), agentCfg)
	if qaErr != nil {
		log.Printf("[runGroupedFollowUp] QA phase failed: %v", qaErr)
		notify(bot, chatID, fmt.Sprintf("⚠️ QA phase could not run: %v", qaErr))
	} else if agent.IsQAFailure(qaOutput) {
		notify(bot, chatID, "🔍 QA found defects in follow-up changes; attempting auto-repair.")
		notifyChunked(bot, chatID, "QA Report:", qaOutput)

		// One auto-repair iteration across all repositories.
		repairPrompt := agent.BuildFollowUpPrompt(fmt.Sprintf("Fix the following QA defects across all repositories:\n\n%s\n\nApply the necessary fixes to the codebase. Do not open pull requests; only make code changes.", qaOutput))
		repairPath, wErr := agent.WritePrompt(groupWorkspace, primary.Agent, repairPrompt)
		if wErr == nil {
			if rErr := withRetry(ctx, "agent repair", 2, func() error {
				var e error
				_, e = agent.Run(ctx, primary.Agent, primary.AgentModel, groupWorkspace, repairPath, agentCfg)
				return e
			}); rErr != nil {
				log.Printf("[runGroupedFollowUp] auto-repair failed: %v", rErr)
				notify(bot, chatID, fmt.Sprintf("❌ Auto-repair failed: %v", rErr))
			}
			os.Remove(repairPath)
		}
	}

	// Process each repo's git operations
	var prURLs []string
	for _, j := range jobs {
		owner, repo, _ := git.OwnerRepo(j.RepoURL)
		dirName := owner + "-" + repo
		clonePath := filepath.Join(groupWorkspace, dirName)
		repoName := owner + "/" + repo

		branchName := j.BranchName
		if branchName == "" {
			branchName = fmt.Sprintf("fix/issue-%s", j.IssueID)
		}

		commitMsg, prBody := agent.GenerateSummary(ctx, j.Agent, j.AgentModel, clonePath, j.IssueURL, agentCfg)
		if err := git.Commit(clonePath, branchName, j.GitToken, gitName, gitEmail, commitMsg); err != nil {
			failFollowUp(jobsDB, bot, j, fmt.Sprintf("git commit: %v", err))
			continue
		}
		if err := withRetry(ctx, "git push", 3, func() error {
			return git.Push(clonePath, branchName, j.GitToken)
		}); err != nil {
			failFollowUp(jobsDB, bot, j, fmt.Sprintf("git push: %v", err))
			continue
		}

		if j.Status == "awaiting_input" || j.PRURL == "" {
			var prURL string
			if err := withRetry(ctx, "create PR", 3, func() error {
				var e error
				switch j.Provider {
				case "github":
					prURL, e = provider.CreateGitHubPR(j.RepoURL, j.GitToken, j.IssueTitle, branchName, j.DefaultBranch, prBody)
				case "gitlab":
					prURL, e = provider.CreateGitLabMR(j.RepoURL, j.GitToken, j.IssueTitle, branchName, j.DefaultBranch, prBody)
				}
				if e != nil && provider.IsPRAlreadyExists(e) {
					prURL, e = provider.FindExistingPR(j.RepoURL, j.GitToken, branchName, j.Provider)
				}
				return e
			}); err != nil {
				failFollowUp(jobsDB, bot, j, fmt.Sprintf("create PR: %v", err))
				continue
			}
			storage.SetJobPRCreated(jobsDB, j.ID, branchName, prURL)
			j.PRURL = prURL
		} else {
			storage.SetJobStatus(jobsDB, j.ID, "pr_created")
		}

		prURLs = append(prURLs, fmt.Sprintf("[%s] %s — %s", j.Provider, repoName, j.PRURL))
	}

	if len(prURLs) > 0 {
		msg := tgbotapi.NewMessage(chatID, "Updated across all repositories:\n"+strings.Join(prURLs, "\n"))
		sent, _ := bot.Send(msg)
		if sent.MessageID != 0 {
			storage.SetJobNotifMsgID(jobsDB, primary.ID, int64(sent.MessageID))
		}
	}

	storage.SetJobStatus(jobsDB, primary.ID, "pr_created")
	storage.ResetConversation(jobsDB, primary.ChatID, "telegram")
	os.Remove(promptPath)
}

// ensureWorkspace checks that the job's workspace directory exists with a valid
// .git inside. If the workspace was cleaned up (by /done, failJob, or the
// workspace cleanup cron), it re-clones the repo and checks out the branch
// that was previously pushed to so the follow-up agent can continue on top
// of the latest changes.
func ensureWorkspace(ctx context.Context, j *storage.Job) error {
	if j.WorkspacePath == "" {
		return fmt.Errorf("job has no workspace path")
	}
	if _, err := os.Stat(filepath.Join(j.WorkspacePath, ".git")); err == nil {
		return nil // workspace exists and has .git
	}

	// Workspace missing — re-clone. Pick the branch the agent already pushed to
	// so the follow-up continues on top of those changes (not the default branch).
	branch := j.BranchName
	if branch == "" {
		branch = j.DefaultBranch
	}
	log.Printf("[ensureWorkspace] Workspace %s missing, re-cloning %s (branch %s)", j.WorkspacePath, j.RepoURL, branch)
	os.MkdirAll(j.WorkspacePath, 0755)
	if err := git.Clone(j.RepoURL, j.GitToken, j.WorkspacePath, branch); err != nil {
		return fmt.Errorf("clone %s: %w", j.RepoURL, err)
	}
	return nil
}

func failFollowUp(jobsDB *sql.DB, bot *tgbotapi.BotAPI, j *storage.Job, errMsg string) {
	storage.SetJobStatus(jobsDB, j.ID, "pr_created")
	storage.ResetConversation(jobsDB, j.ChatID, "telegram")
	// Check if the failure is auth-related and give specific guidance
	if provider.IsAuthError(fmt.Errorf("%s", errMsg)) {
		msg := tgbotapi.NewMessage(j.ChatID, fmt.Sprintf(
			"❌ Follow-up failed: authentication error.\n\n"+
				"Your token for %s may have expired or been revoked.\n"+
				"Use /connect to refresh your token, then use /followup %d to try again.",
			j.Provider, j.ID,
		))
		bot.Send(msg)
	} else {
		msg := tgbotapi.NewMessage(j.ChatID, fmt.Sprintf("❌ Follow-up failed: %s\n\nUse /followup %d to try again.", errMsg, j.ID))
		bot.Send(msg)
	}
}
