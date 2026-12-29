package bot

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/jullury/akama/internal/agent"
	"github.com/jullury/akama/internal/config"
	"github.com/jullury/akama/internal/git"
	"github.com/jullury/akama/internal/job"
	"github.com/jullury/akama/internal/provider"
	"github.com/jullury/akama/internal/storage"
)

var (
	githubIssueRegex = regexp.MustCompile(`github\.com/[^/]+/[^/]+/issues/\d+`)
	gitlabIssueRegex = regexp.MustCompile(`gitlab\.com/[^/]+/[^/]+(?:/-)?/(?:issues|work_items)/\d+`)
)

func (b *Bot) handleMessage(msg *tgbotapi.Message) {
	chatID := msg.Chat.ID

	if msg.ReplyToMessage != nil {
		b.handleReply(chatID, msg)
		return
	}

	text := strings.TrimSpace(msg.Text)

	switch {
	case strings.HasPrefix(text, "/start"):
		b.handleStart(chatID)
	case strings.HasPrefix(text, "/help"):
		b.handleHelp(chatID)
	case strings.HasPrefix(text, "/config"):
		b.handleConfig(chatID)
	case strings.HasPrefix(text, "/newissue"):
		b.handleNewIssue(chatID)
	case strings.HasPrefix(text, "/quickfix"):
		b.handleQuickFix(chatID)
	case strings.HasPrefix(text, "/connections"):
		b.handleConnections(chatID)
	case strings.HasPrefix(text, "/delete_connection"):
		b.handleDeleteConnection(chatID)
	case strings.HasPrefix(text, "/connect"):
		b.handleConnect(chatID)
	case strings.HasPrefix(text, "/disconnect"):
		b.handleDisconnect(chatID)
	case strings.HasPrefix(text, "/issues"):
		keyboard := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("Open", "issues:open"),
				tgbotapi.NewInlineKeyboardButtonData("Running", "issues:running"),
				tgbotapi.NewInlineKeyboardButtonData("Failed", "issues:failed"),
			),
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("Pending", "issues:pending"),
				tgbotapi.NewInlineKeyboardButtonData("All", "issues:all"),
			),
		)
		msg := tgbotapi.NewMessage(chatID, "Show jobs:")
		msg.ReplyMarkup = keyboard
		b.API.Send(msg)
	case strings.HasPrefix(text, "/metrics"):
		b.handleMetrics(chatID)
	case strings.HasPrefix(text, "/queue"):
		b.handleQueue(chatID)
	case strings.HasPrefix(text, "/status"):
		b.handleStatus(chatID, 0)
	case strings.HasPrefix(text, "/logs"):
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_logs", nil)
		b.send(chatID, "Enter the job ID to view logs:")
	case strings.HasPrefix(text, "/preview"):
		parts := strings.Fields(text)
		if len(parts) > 1 {
			var jobID int64
			fmt.Sscanf(parts[1], "%d", &jobID)
			if jobID > 0 {
				b.handlePreview(chatID, jobID)
				return
			}
		}
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_preview", nil)
		b.send(chatID, "Enter the job ID to preview:")
	case strings.HasPrefix(text, "/retry_all"):
		b.handleRetryAll(chatID)
	case strings.HasPrefix(text, "/retry"):
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_retry", nil)
		b.send(chatID, "Enter the job ID to retry:")
	case strings.HasPrefix(text, "/restart"):
		if !storage.IsAdmin(b.JobsDB, chatID) {
			b.send(chatID, "Only the admin can restart the server.")
			return
		}
		b.handleRestartCommand(chatID)
	case strings.HasPrefix(text, "/done"):
		// Check if user is in issue image collection mode first
		conv, err := storage.GetConversation(b.JobsDB, chatID, "telegram")
		if err == nil && conv.State == "await_issue_images" {
			title, _ := conv.Data["title"].(string)
			body, _ := conv.Data["body"].(string)
			images, _ := conv.Data["images"].(string)

			reposInterface, hasRepos := conv.Data["repos"].([]interface{})
			if hasRepos && len(reposInterface) > 0 {
				// Multi-repo image skipper
				repos := make([]map[string]interface{}, 0, len(reposInterface))
				for _, ri := range reposInterface {
					if m, ok := ri.(map[string]interface{}); ok {
						repos = append(repos, m)
					}
				}
				storage.ResetConversation(b.JobsDB, chatID, "telegram")

				firstRepo := repos[0]
				firstRepoURL := firstRepo["repo_url"].(string)
				firstProvider := firstRepo["provider"].(string)
				firstToken := firstRepo["token"].(string)

				fullBody := embedImages(body, images, firstProvider, firstToken, firstRepoURL)
				var issueURL string
				var issueErr error
				switch firstProvider {
				case "github":
					issueURL, issueErr = provider.CreateGitHubIssue(firstRepoURL, firstToken, title, fullBody)
				case "gitlab":
					issueURL, issueErr = provider.CreateGitLabIssue(firstRepoURL, firstToken, title, fullBody)
				}
				if issueErr != nil {
					if provider.IsAuthError(issueErr) {
						b.send(chatID, fmt.Sprintf(
							"❌ Authentication failed for %s. Your token may have expired.\n"+
								"Use /connect to refresh your token, then /newissue to try again.",
							firstProvider,
						))
						return
					}
					b.send(chatID, fmt.Sprintf("❌ Failed to create issue: %v", issueErr))
					return
				}
				b.send(chatID, fmt.Sprintf("✅ Issue created: %s\n\nProcessing it across %d repositories...", issueURL, len(repos)))
				b.processMultiIssue(chatID, issueURL, repos, images)
				return
			}

			// Single-repo image skipper
			repoURL, _ := conv.Data["repo_url"].(string)
			providerName, _ := conv.Data["provider"].(string)
			token, _ := conv.Data["token"].(string)

			storage.ResetConversation(b.JobsDB, chatID, "telegram")

			var issueURL string
			var issueErr error
			fullBody := embedImages(body, images, providerName, token, repoURL)
			switch providerName {
			case "github":
				issueURL, issueErr = provider.CreateGitHubIssue(repoURL, token, title, fullBody)
			case "gitlab":
				issueURL, issueErr = provider.CreateGitLabIssue(repoURL, token, title, fullBody)
			}
			if issueErr != nil {
				if provider.IsAuthError(issueErr) {
					pendingData := map[string]interface{}{
						"pending_action": "create_issue",
						"title":          title,
						"body":           body,
						"repo_url":       repoURL,
						"provider_name":  providerName,
						"token":          token,
						"images":         images,
					}
					if saveErr := storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_token_refresh", pendingData); saveErr != nil {
						log.Printf("[await_issue_images] Failed to save pending action: %v", saveErr)
					}
					b.send(chatID, fmt.Sprintf(
						"❌ Authentication failed for %s. Your token may have expired or been revoked.\n\n"+
							"Use /connect to refresh your token, then /newissue to try again.",
						providerName,
					))
					return
				}
				b.send(chatID, fmt.Sprintf("❌ Failed to create issue: %v", issueErr))
				return
			}
			b.send(chatID, fmt.Sprintf("✅ Issue created: %s", issueURL))
			return
		}
		// Normal /done command: mark job as done
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_done", nil)
		b.send(chatID, "Enter the job ID to mark as done, or type 'all' to clean up all completed jobs:")
	case strings.HasPrefix(text, "/followup"):
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_followup_id", nil)
		b.send(chatID, "Enter the job ID for follow-up:")
	case strings.HasPrefix(text, "/skills"):
		b.handleSkills(chatID)
	case strings.HasPrefix(text, "/cancel"):
		// Stop any in-flight device-flow (OAuth) polling for this chat.
		if cancel, ok := b.popDeviceCancel(chatID); ok {
			cancel()
		}
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		b.send(chatID, "Conversation reset.")
	case strings.HasPrefix(text, "/users"):
		b.handleUsers(chatID)
	case strings.HasPrefix(text, "/add_user"):
		if !storage.IsAdmin(b.JobsDB, chatID) {
			b.send(chatID, "Only the admin can add users.")
			return
		}
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_add_user", nil)
		b.send(chatID, "Send the Telegram user ID to add:")
	case strings.HasPrefix(text, "/delete_user"):
		if !storage.IsAdmin(b.JobsDB, chatID) {
			b.send(chatID, "Only the admin can delete users.")
			return
		}
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_delete_user", nil)
		b.send(chatID, "Send the Telegram user ID to delete:")
	case strings.HasPrefix(text, "/update_agents"):
		if !storage.IsAdmin(b.JobsDB, chatID) {
			b.send(chatID, "Only the admin can update agents.")
			return
		}
		go b.handleUpdateAgents(chatID)
	case strings.HasPrefix(text, "/version"):
		b.handleVersionCommand(chatID)
	case strings.HasPrefix(text, "/update"):
		if !storage.IsAdmin(b.JobsDB, chatID) {
			b.send(chatID, "Only the admin can update the server.")
			return
		}
		go b.handleUpdateCommand(chatID)
	default:
		if msg.Photo != nil {
			b.handlePhoto(chatID, msg)
		} else {
			b.handleText(chatID, text)
		}
	}
}

func (b *Bot) handlePhoto(chatID int64, msg *tgbotapi.Message) {
	conv, err := storage.GetConversation(b.JobsDB, chatID, "telegram")
	if err != nil {
		log.Printf("get conversation: %v", err)
		return
	}

	if conv.State == "await_issue_desc" {
		b.send(chatID, "Please describe the issue first before sending images. Send the issue description (first line = title, rest = description).")
		return
	}

	if conv.State != "idle" && conv.State != "await_issue_images" {
		b.send(chatID, "Images can only be sent when creating a new issue. Use /newissue to start.")
		return
	}

	if conv.State == "idle" {
		b.send(chatID, "Use /newissue to create a new issue first, then you can attach images.")
		return
	}

	// Get the highest resolution photo
	photos := msg.Photo
	photo := photos[len(photos)-1]

	fileConfig := tgbotapi.FileConfig{FileID: photo.FileID}
	file, err := b.API.GetFile(fileConfig)
	if err != nil {
		log.Printf("[handlePhoto] Failed to get file: %v", err)
		b.send(chatID, "Failed to download image. Please try again.")
		return
	}

	fileURL := file.Link(b.API.Token)

	resp, err := http.Get(fileURL)
	if err != nil {
		log.Printf("[handlePhoto] Failed to download: %v", err)
		b.send(chatID, "Failed to download image. Please try again.")
		return
	}
	defer resp.Body.Close()

	imageData, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Printf("[handlePhoto] Failed to read: %v", err)
		b.send(chatID, "Failed to read image. Please try again.")
		return
	}

	// Store image info in conversation data: URL|size in bytes
	imagesInterface, _ := conv.Data["images"]
	images := ""
	if imagesInterface != nil {
		images, _ = imagesInterface.(string)
	}

	imageEntry := fmt.Sprintf("%s|%d", fileURL, len(imageData))
	if images != "" {
		images += ";"
	}
	images += imageEntry

	conv.Data["images"] = images
	if err := storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_issue_images", conv.Data); err != nil {
		log.Printf("[handlePhoto] Failed to save: %v", err)
		b.send(chatID, "Failed to save image. Please try again.")
		return
	}

	b.send(chatID, fmt.Sprintf("✅ Image received (%d bytes). Send more images or /done to finish.", len(imageData)))
}

func (b *Bot) handleReply(chatID int64, msg *tgbotapi.Message) {
	replyMsgID := msg.ReplyToMessage.MessageID

	j, err := storage.GetJobByNotifMsgID(b.JobsDB, int64(replyMsgID))
	if err != nil {
		log.Printf("lookup job by notif: %v", err)
		return
	}
	if j == nil {
		return
	}

	if j.Status == "pr_created" || j.Status == "updating" {
		agentCfg := &agent.Config{
			APIKeys:           b.Config.APIKeys,
			TimeoutMins:       b.Config.AgentTimeoutMins,
			OpenCodeProviders: b.opencodeEnv(),
		}
		go job.RunFollowUp(b.ctx, j.ID, msg.Text, b.JobsDB, b.API, agentCfg)
		b.send(chatID, fmt.Sprintf("[%s] Updating...", j.Provider))
	} else if j.Status == "awaiting_input" {
		// Agent asked a question — treat this reply as the answer.
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_agent_input",
			map[string]interface{}{"job_id": float64(j.ID)})
		agentCfg := &agent.Config{
			APIKeys:           b.Config.APIKeys,
			TimeoutMins:       b.Config.AgentTimeoutMins,
			OpenCodeProviders: b.opencodeEnv(),
		}
		go job.RunFollowUp(b.ctx, j.ID, msg.Text, b.JobsDB, b.API, agentCfg)
		b.send(chatID, fmt.Sprintf("[%s] Got it, continuing work...", j.Provider))
	} else if j.Status == "running" {
		// Queue the follow-up — it will be processed when the job finishes.
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_followup", map[string]interface{}{
			"job_id":      float64(j.ID),
			"queued":      true,
			"queued_text": msg.Text,
		})
		b.send(chatID, fmt.Sprintf("[%s] Job is still working. Your message has been queued.", j.Provider))
	} else {
		b.send(chatID, fmt.Sprintf("Job is not active (status: %s). Use /followup to try again.", j.Status))
	}
}

func (b *Bot) handleCallback(query *tgbotapi.CallbackQuery) {
	// Answer first — must happen regardless of outcome so Telegram clears the spinner.
	defer func() {
		if _, err := b.API.Request(tgbotapi.NewCallback(query.ID, "")); err != nil {
			log.Printf("callback: answer query: %v", err)
		}
	}()

	if query.Message == nil {
		log.Printf("callback: no message attached")
		return
	}
	chatID := query.Message.Chat.ID
	data := query.Data
	log.Printf("callback: chatID=%d data=%q", chatID, data)

	switch data {
	case "connect:github":
		b.startDeviceFlow(chatID, "github")
	case "connect:gitlab":
		b.startDeviceFlow(chatID, "gitlab")
	case "config:git_name":
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_config", map[string]interface{}{"field": "git_name"})
		b.send(chatID, "Enter your git commit name:")
	case "config:git_email":
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_config", map[string]interface{}{"field": "git_email"})
		b.send(chatID, "Enter your git commit email:")
	case "config:model":
		keyboard := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("Claude", "config:model:claude"),
				tgbotapi.NewInlineKeyboardButtonData("OpenCode", "config:model:opencode"),
			),
		)
		msg := tgbotapi.NewMessage(chatID, "Select AI provider:")
		msg.ReplyMarkup = keyboard
		b.API.Send(msg)
	case "config:model:claude":
		cfg, _ := storage.GetUserConfig(b.JobsDB, chatID)
		if cfg == nil {
			cfg = &storage.UserConfig{ChatID: chatID}
		}
		cfg.Agent = "claude"
		storage.SetUserConfig(b.JobsDB, cfg)
		keyboard, title := buildModelKeyboard(chatID, "claude", 0, b.agentConfig(chatID))
		msg := tgbotapi.NewMessage(chatID, title)
		msg.ReplyMarkup = keyboard
		b.API.Send(msg)
	case "config:model:opencode":
		cfg, _ := storage.GetUserConfig(b.JobsDB, chatID)
		if cfg == nil {
			cfg = &storage.UserConfig{ChatID: chatID}
		}
		cfg.Agent = "opencode"
		storage.SetUserConfig(b.JobsDB, cfg)
		keyboard, title := buildModelKeyboard(chatID, "opencode", 0, b.agentConfig(chatID))
		msg := tgbotapi.NewMessage(chatID, title)
		msg.ReplyMarkup = keyboard
		b.API.Send(msg)
	case "config:opencode_provider":
		if !storage.IsAdmin(b.JobsDB, chatID) {
			b.send(chatID, "Only the admin can manage OpenCode providers.")
			return
		}
		b.sendOpenCodeProviderList(chatID)
	case "config:opencode_provider:add":
		if !storage.IsAdmin(b.JobsDB, chatID) {
			b.send(chatID, "Only the admin can manage OpenCode providers.")
			return
		}
		keyboard := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("Google", "config:opencode_provider:known:google"),
				tgbotapi.NewInlineKeyboardButtonData("OpenRouter", "config:opencode_provider:known:openrouter"),
			),
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("Moonshot", "config:opencode_provider:known:moonshot"),
				tgbotapi.NewInlineKeyboardButtonData("NVIDIA", "config:opencode_provider:known:nvidia"),
			),
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("Other (type id)", "config:opencode_provider:custom"),
			),
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("Back", "config:opencode_provider"),
			),
		)
		msg := tgbotapi.NewMessage(chatID, "Select a provider to connect:")
		msg.ReplyMarkup = keyboard
		b.API.Send(msg)
	case "config:opencode_provider:custom":
		if !storage.IsAdmin(b.JobsDB, chatID) {
			b.send(chatID, "Only the admin can manage OpenCode providers.")
			return
		}
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_opencode_provider_custom_id", nil)
		b.send(chatID, "Enter the OpenCode provider id (e.g. deepseek, groq, anthropic):")
	case "config:back":
		b.handleConfig(chatID)
	default:
		if rest, ok := strings.CutPrefix(data, "config:opencode_provider:known:"); ok {
			if !storage.IsAdmin(b.JobsDB, chatID) {
				b.send(chatID, "Only the admin can manage OpenCode providers.")
				return
			}
			provider := rest
			storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_opencode_provider_key",
				map[string]interface{}{"provider": provider})
			b.send(chatID, fmt.Sprintf("Enter the API key for provider %q:", provider))
		} else if rest, ok := strings.CutPrefix(data, "config:opencode_provider:delete:"); ok {
			if !storage.IsAdmin(b.JobsDB, chatID) {
				b.send(chatID, "Only the admin can manage OpenCode providers.")
				return
			}
			provider := rest
			if err := storage.DeleteOpenCodeProvider(b.JobsDB, provider); err != nil {
				log.Printf("delete opencode provider: %v", err)
				b.send(chatID, fmt.Sprintf("Failed to remove provider %s: %v", provider, err))
				return
			}
			b.send(chatID, fmt.Sprintf("Provider %s removed.", provider))
			b.sendOpenCodeProviderList(chatID)
		} else if data == "config:full_autonomy:toggle" {
			cfg, err := storage.GetUserConfig(b.JobsDB, chatID)
			if err != nil {
				log.Printf("get user config: %v", err)
				return
			}
			if cfg == nil {
				cfg = &storage.UserConfig{ChatID: chatID}
			}
			cfg.FullAutonomy = !cfg.FullAutonomy
			if err := storage.SetUserConfig(b.JobsDB, cfg); err != nil {
				log.Printf("set user config: %v", err)
				return
			}
			state := "off"
			if cfg.FullAutonomy {
				state = "on"
			}
			b.send(chatID, fmt.Sprintf("Full Autonomy set to: %s", state))
			b.handleConfig(chatID)
			return
		} else if connIDStr, ok := strings.CutPrefix(data, "newissue:toggle:"); ok {
			var connID int64
			fmt.Sscanf(connIDStr, "%d", &connID)
			conv, err := storage.GetConversation(b.JobsDB, chatID, "telegram")
			if err != nil || conv.State != "await_repo_select" {
				return
			}
			connsInterface, _ := conv.Data["connections"].([]interface{})
			selInterface, _ := conv.Data["selected_ids"].([]interface{})

			selectedIDs := make([]int64, 0, len(selInterface))
			selSet := make(map[int64]bool)
			for _, s := range selInterface {
				if id, ok := s.(float64); ok {
					selectedIDs = append(selectedIDs, int64(id))
					selSet[int64(id)] = true
				}
			}

			if selSet[connID] {
				// Remove from selection
				newSel := make([]int64, 0, len(selectedIDs)-1)
				for _, id := range selectedIDs {
					if id != connID {
						newSel = append(newSel, id)
					}
				}
				selectedIDs = newSel
			} else {
				selectedIDs = append(selectedIDs, connID)
			}

			selFloats := make([]interface{}, len(selectedIDs))
			for i, id := range selectedIDs {
				selFloats[i] = float64(id)
			}
			conv.Data["selected_ids"] = selFloats
			storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_repo_select", conv.Data)

			// Rebuild connections list
			var conns []*storage.Connection
			for _, ci := range connsInterface {
				if m, ok := ci.(map[string]interface{}); ok {
					c := &storage.Connection{
						ID:            int64(m["id"].(float64)),
						RepoURL:       m["repo_url"].(string),
						Provider:      m["provider"].(string),
						GitToken:      m["token"].(string),
						DefaultBranch: m["default_branch"].(string),
					}
					conns = append(conns, c)
				}
			}

			// Edit the original message with updated keyboard
			editMsg := tgbotapi.NewEditMessageText(chatID, query.Message.MessageID,
				"Select repositories for the new issue (tap to toggle, then press Done):")
			kb := b.buildMultiRepoKeyboard(conns, selectedIDs)
			editMsg.ReplyMarkup = &kb
			b.API.Send(editMsg)
			return
		}
		if data == "newissue:confirm" {
			conv, err := storage.GetConversation(b.JobsDB, chatID, "telegram")
			if err != nil || conv.State != "await_repo_select" {
				b.send(chatID, "No active repository selection. Use /newissue to start over.")
				return
			}
			selInterface, _ := conv.Data["selected_ids"].([]interface{})
			if len(selInterface) == 0 {
				b.send(chatID, "Please select at least one repository.")
				return
			}
			connsInterface, _ := conv.Data["connections"].([]interface{})

			selectedIDs := make([]int64, 0, len(selInterface))
			for _, s := range selInterface {
				if id, ok := s.(float64); ok {
					selectedIDs = append(selectedIDs, int64(id))
				}
			}

			// Build repos array for conversation data
			repos := make([]map[string]interface{}, 0)
			for _, ci := range connsInterface {
				m, ok := ci.(map[string]interface{})
				if !ok {
					continue
				}
				id := int64(m["id"].(float64))
				for _, selID := range selectedIDs {
					if id == selID {
						branch, _ := m["default_branch"].(string)
						if branch == "" {
							branch = "main"
						}
						repo := map[string]interface{}{
							"repo_url":       m["repo_url"],
							"provider":       m["provider"],
							"token":          m["token"],
							"default_branch": branch,
						}
						branches, err := provider.ListBranches(m["repo_url"].(string), m["token"].(string), m["provider"].(string))
						if err == nil && len(branches) > 0 {
							repo["branches"] = buildBranchList(branches, branch)
						}
						repos = append(repos, repo)
						break
					}
				}
			}

			storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_branch_select",
				map[string]interface{}{
					"repos":            repos,
					"current_repo_idx": float64(0),
				})

			firstRepo := repos[0]
			if firstBranches, ok := firstRepo["branches"].([]interface{}); ok && len(firstBranches) > 0 {
				b.sendBranchSelectKeyboard(chatID, fmt.Sprintf("Select branch for [%s] %s:", firstRepo["provider"], firstRepo["repo_url"]), firstBranches, 0)
			} else {
				b.send(chatID, fmt.Sprintf(
					"Select branch for [%s] %s:\nDetected default branch: *%s*\n\n"+
						"Send a branch name or press Enter to use the detected branch.",
					firstRepo["provider"], firstRepo["repo_url"], firstRepo["default_branch"],
				))
			}
			return
		}
		if rest, ok := strings.CutPrefix(data, "config:model:page:"); ok {
			// format: config:model:page:<agentName>:<page>
			parts := strings.SplitN(rest, ":", 2)
			if len(parts) == 2 {
				agentName := parts[0]
				var page int
				fmt.Sscanf(parts[1], "%d", &page)
				cfg := b.agentConfig(chatID)
				keyboard, title := buildModelKeyboard(chatID, agentName, page, cfg)
				// Edit the existing message in place so the picker isn't
				// stranded on the old page if a new send fails and the chat
				// isn't cluttered with a new message per page.
				editMsg := tgbotapi.NewEditMessageText(chatID, query.Message.MessageID, title)
				editMsg.ReplyMarkup = &keyboard
				if _, err := b.API.Send(editMsg); err != nil {
					log.Printf("edit model picker: %v", err)
					msg := tgbotapi.NewMessage(chatID, title)
					msg.ReplyMarkup = keyboard
					b.API.Send(msg)
				}
			}
			return
		}
		if rest, ok := strings.CutPrefix(data, "config:model:set:"); ok {
			// format: config:model:set:<agentName>:<absoluteModelIndex>
			parts := strings.SplitN(rest, ":", 2)
			if len(parts) != 2 {
				log.Printf("model set: malformed callback data %q", data)
				return
			}
			agentName := parts[0]
			var index int
			if _, err := fmt.Sscanf(parts[1], "%d", &index); err != nil {
				log.Printf("model set: invalid index %q: %v", parts[1], err)
				return
			}
			key := fmt.Sprintf("%d:%s", chatID, agentName)
			modelListMu.RLock()
			models := modelListCache[key]
			modelListMu.RUnlock()
			if index < 0 || index >= len(models) {
				log.Printf("model set: index %d out of range (len=%d)", index, len(models))
				return
			}
			model := models[index]
			cfg, _ := storage.GetUserConfig(b.JobsDB, chatID)
			if cfg == nil {
				cfg = &storage.UserConfig{ChatID: chatID}
			}
			cfg.AgentModel = model
			if err := storage.SetUserConfig(b.JobsDB, cfg); err != nil {
				log.Printf("set user config: %v", err)
				b.send(chatID, "Failed to save model.")
			} else {
				clearModelListCache(chatID, "claude")
				clearModelListCache(chatID, "opencode")
				b.send(chatID, fmt.Sprintf("AI model set to: %s", model))
			}
			return
		}
		if rest, ok := strings.CutPrefix(data, "status:page:"); ok {
			var page int
			fmt.Sscanf(rest, "%d", &page)
			b.handleStatus(chatID, page)
			return
		}
		if rest, ok := strings.CutPrefix(data, "issues:"); ok {
			// Parse "status:page:N" or just "status"
			page := 0
			filterStatus := rest
			if idx := strings.LastIndex(rest, ":page:"); idx >= 0 {
				filterStatus = rest[:idx]
				fmt.Sscanf(rest[idx+len(":page:"):], "%d", &page)
			}
			b.showIssues(chatID, filterStatus, page)
			return
		}
		if connIDStr, ok := strings.CutPrefix(data, "connection:delete:"); ok {
			var connID int
			fmt.Sscanf(connIDStr, "%d", &connID)
			if err := storage.DeleteConnection(b.JobsDB, connID); err != nil {
				log.Printf("delete connection: %v", err)
				b.send(chatID, "Failed to delete connection.")
				return
			}
			if err := storage.ResetConversation(b.JobsDB, chatID, "telegram"); err != nil {
				log.Printf("reset conversation: %v", err)
			}
			b.send(chatID, "Connection deleted.")
			return
		}
		if connIDStr, ok := strings.CutPrefix(data, "connection_agent:"); ok {
			var connID int64
			fmt.Sscanf(connIDStr, "%d", &connID)
			row1 := tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("Claude", fmt.Sprintf("set_conn_agent:%d:claude", connID)),
				tgbotapi.NewInlineKeyboardButtonData("OpenCode", fmt.Sprintf("set_conn_agent:%d:opencode", connID)),
				tgbotapi.NewInlineKeyboardButtonData("Use default", fmt.Sprintf("set_conn_agent:%d:", connID)),
			)
			kb := tgbotapi.NewInlineKeyboardMarkup(row1)
			msg := tgbotapi.NewMessage(chatID, "Select agent for this repository:")
			msg.ReplyMarkup = kb
			b.API.Send(msg)
			return
		}
		if rest, ok := strings.CutPrefix(data, "set_conn_agent:"); ok {
			parts := strings.SplitN(rest, ":", 2)
			if len(parts) != 2 {
				return
			}
			var connID int64
			fmt.Sscanf(parts[0], "%d", &connID)
			agentName := parts[1]
			if err := storage.SetConnectionAgent(b.JobsDB, connID, agentName, ""); err != nil {
				log.Printf("set connection agent: %v", err)
				b.send(chatID, "Failed to save agent setting.")
				return
			}
			if agentName == "" {
				b.send(chatID, "Connection will use your default agent.")
			} else {
				b.send(chatID, fmt.Sprintf("Connection agent set to: %s", agentName))
			}
			return
		}
		if rest, ok := strings.CutPrefix(data, "skills:install:"); ok {
			var idx int
			fmt.Sscanf(rest, "%d", &idx)
			s := agent.SkillByIndex(idx)
			if s == nil {
				b.send(chatID, "Unknown skill.")
				return
			}
			b.send(chatID, fmt.Sprintf("Installing %s...", s.Name))
			go b.installSkill(chatID, *s)
			return
		}
		if data == "skills:custom" {
			storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_skill_id", nil)
			b.send(chatID, "Send the skillhub.club skill ID to install:\n\nExample: `massgen-massgen-file-search`")
			return
		}
		if data == "update:confirm" {
			if !storage.IsAdmin(b.JobsDB, chatID) {
				b.send(chatID, "Only the admin can confirm updates.")
				return
			}
			go b.handleUpdateConfirm(chatID)
			return
		}
		if data == "update:cancel" {
			b.send(chatID, "Update cancelled.")
			return
		}
		if data == "restart:confirm" {
			if !storage.IsAdmin(b.JobsDB, chatID) {
				b.send(chatID, "Only the admin can confirm restart.")
				return
			}
			go b.handleRestartConfirm(chatID)
			return
		}
		if data == "restart:cancel" {
			b.send(chatID, "Restart cancelled.")
			return
		}
		if data == "plan:confirm" {
			conv, err := storage.GetConversation(b.JobsDB, chatID, "telegram")
			if err != nil {
				log.Printf("plan confirm: get conversation: %v", err)
				b.send(chatID, "Failed to load conversation state.")
				return
			}
			if conv.State == "await_plan_approval" {
				jobIDFloat, _ := conv.Data["job_id"].(float64)
				jobID := int64(jobIDFloat)
				j, _ := storage.GetJob(b.JobsDB, jobID)
				storage.SetJobStatus(b.JobsDB, jobID, "plan_confirmed")
				storage.ResetConversation(b.JobsDB, chatID, "telegram")
				b.send(chatID, "✅ Plan confirmed. Continuing...")
				if j != nil && j.GroupID != "" {
					jobs, _ := storage.FindJobsByGroupID(b.JobsDB, j.GroupID)
					ids := make([]int64, 0, len(jobs))
					for _, jj := range jobs {
						ids = append(ids, jj.ID)
					}
					go job.RunGrouped(b.ctx, j.GroupID, ids)
				} else {
					go job.Run(b.ctx, jobID)
				}
				return
			}
			if conv.State == "await_plan_regen" {
				b.send(chatID, "⏳ Plan is still being regenerated — please wait.")
				return
			}
			if conv.State != "await_plan_review" {
				b.send(chatID, "No plan to confirm. Use /cancel to reset.")
				return
			}
			if multiRepo, _ := conv.Data["multi_repo"].(bool); multiRepo {
				b.proceedWithMultiPlan(chatID, conv)
			} else {
				b.proceedWithPlan(chatID, conv)
			}
			return
		}
		if data == "plan:revise" {
			conv, err := storage.GetConversation(b.JobsDB, chatID, "telegram")
			if err != nil {
				b.send(chatID, "Failed to load conversation state.")
				return
			}
			if conv.State != "await_plan_approval" {
				b.send(chatID, "No plan awaiting revision.")
				return
			}
			b.send(chatID, "Type your feedback / what's wrong with the plan. It will be used to revise the spec.")
			return
		}
		if data == "plan:cancel" {
			conv, convErr := storage.GetConversation(b.JobsDB, chatID, "telegram")
			if convErr == nil {
				if jobIDFloat, ok := conv.Data["job_id"].(float64); ok {
					storage.SetJobStatus(b.JobsDB, int64(jobIDFloat), "cancelled")
				}
				if jobIDsRaw, ok := conv.Data["job_ids"].([]interface{}); ok {
					for _, raw := range jobIDsRaw {
						switch v := raw.(type) {
						case float64:
							storage.SetJobStatus(b.JobsDB, int64(v), "cancelled")
						case int64:
							storage.SetJobStatus(b.JobsDB, v, "cancelled")
						}
					}
				}
				if ws, _ := conv.Data["plan_workspace"].(string); ws != "" {
					os.RemoveAll(ws)
				}
			}
			storage.ResetConversation(b.JobsDB, chatID, "telegram")
			b.send(chatID, "Plan cancelled. You can send another issue URL to start over.")
			return
		}
		if rest, ok := strings.CutPrefix(data, "bc:"); ok {
			var branchIdx int
			fmt.Sscanf(rest, "%d", &branchIdx)

			conv, err := storage.GetConversation(b.JobsDB, chatID, "telegram")
			if err != nil || conv.State != "await_branch_confirm" {
				return
			}

			branchesInterface, _ := conv.Data["branches"].([]interface{})
			if branchIdx < 0 || branchIdx >= len(branchesInterface) {
				return
			}

			branchName, _ := branchesInterface[branchIdx].(string)
			if branchName == "" {
				return
			}

			issueURL, _ := conv.Data["issue_url"].(string)
			gitToken, _ := conv.Data["git_token"].(string)
			repoURL, _ := conv.Data["repo_url"].(string)

			storage.ResetConversation(b.JobsDB, chatID, "telegram")

			log.Printf("[bc] Using branch %q for %s", branchName, repoURL)
			if err := storage.UpdateConnectionDefaultBranch(b.JobsDB, chatID, repoURL, branchName); err != nil {
				log.Printf("[bc] Failed to persist branch: %v", err)
			}
			b.startJob(chatID, issueURL, gitToken, branchName, "")
			return
		}
		if rest, ok := strings.CutPrefix(data, "bs:"); ok {
			parts := strings.SplitN(rest, ":", 2)
			if len(parts) != 2 {
				return
			}
			var repoIdx, branchIdx int
			fmt.Sscanf(parts[0], "%d", &repoIdx)
			fmt.Sscanf(parts[1], "%d", &branchIdx)

			conv, err := storage.GetConversation(b.JobsDB, chatID, "telegram")
			if err != nil || conv.State != "await_branch_select" {
				return
			}

			reposInterface, _ := conv.Data["repos"].([]interface{})
			if repoIdx < 0 || repoIdx >= len(reposInterface) {
				return
			}

			repoMap, ok := reposInterface[repoIdx].(map[string]interface{})
			if !ok {
				return
			}

			branchesInterface, _ := repoMap["branches"].([]interface{})
			if branchIdx < 0 || branchIdx >= len(branchesInterface) {
				return
			}

			branchName, _ := branchesInterface[branchIdx].(string)
			if branchName == "" {
				return
			}

			repoMap["default_branch"] = branchName
			repoURL, _ := repoMap["repo_url"].(string)

			if err := storage.UpdateConnectionDefaultBranch(b.JobsDB, chatID, repoURL, branchName); err != nil {
				log.Printf("[bs] Failed to persist branch for %s: %v", repoURL, err)
			}

			currentIdx := repoIdx + 1
			repos := make([]map[string]interface{}, len(reposInterface))
			for i, ri := range reposInterface {
				repos[i], _ = ri.(map[string]interface{})
			}

			if currentIdx < len(repos) {
				storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_branch_select",
					map[string]interface{}{
						"repos":            repos,
						"current_repo_idx": float64(currentIdx),
					})
				nextRepo := repos[currentIdx]
				if nextBranches, ok := nextRepo["branches"].([]interface{}); ok && len(nextBranches) > 0 {
					b.sendBranchSelectKeyboard(chatID, fmt.Sprintf("Select branch for [%s] %s:", nextRepo["provider"], nextRepo["repo_url"]), nextBranches, currentIdx)
				} else {
					b.send(chatID, fmt.Sprintf(
						"Select branch for [%s] %s:\nDetected default branch: *%s*\n\n"+
							"Send a branch name or press Enter to use the detected branch.",
						nextRepo["provider"], nextRepo["repo_url"], nextRepo["default_branch"],
					))
				}
			} else {
				storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_issue_desc",
					map[string]interface{}{
						"repos": repos,
					})
				repoBranchList := make([]string, len(repos))
				for i, r := range repos {
					repoBranchList[i] = fmt.Sprintf("%s (branch: %s)", r["repo_url"], r["default_branch"])
				}
				b.send(chatID, fmt.Sprintf("Describe the issue for the selected repositories:\n%s\n\nFirst line = title, rest = description.",
					strings.Join(repoBranchList, "\n")))
			}
			return
		}
		log.Printf("callback: unhandled data: %q", data)
	}
}

func (b *Bot) handleText(chatID int64, text string) {
	conv, err := storage.GetConversation(b.JobsDB, chatID, "telegram")
	if err != nil {
		log.Printf("get conversation: %v", err)
		return
	}

	switch conv.State {
	case "await_issue_desc":
		lines := strings.SplitN(strings.TrimSpace(text), "\n", 2)
		title := strings.TrimSpace(lines[0])
		body := ""
		if len(lines) > 1 {
			body = strings.TrimSpace(lines[1])
		}
		if title == "" {
			b.send(chatID, "Issue title cannot be empty. Use /newissue to try again.")
			return
		}

		reposInterface, hasRepos := conv.Data["repos"].([]interface{})
		if hasRepos && len(reposInterface) > 0 {
			// Multi-repo flow
			repos := make([]map[string]interface{}, 0, len(reposInterface))
			for _, ri := range reposInterface {
				if m, ok := ri.(map[string]interface{}); ok {
					repos = append(repos, m)
				}
			}
			pendingData := map[string]interface{}{
				"repos":  repos,
				"title":  title,
				"body":   body,
				"images": "",
			}
			storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_issue_images", pendingData)
			b.send(chatID, "Now you can send images to attach to the issue. Send images or /done to create the issue.")
			return
		}

		// Single-repo flow (backward compat)
		repoURL, _ := conv.Data["repo_url"].(string)
		providerName, _ := conv.Data["provider"].(string)
		token, _ := conv.Data["token"].(string)
		storage.ResetConversation(b.JobsDB, chatID, "telegram")

		pendingData := map[string]interface{}{
			"repo_url": repoURL,
			"provider": providerName,
			"token":    token,
			"title":    title,
			"body":     body,
			"images":   "",
		}
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_issue_images", pendingData)
		b.send(chatID, "Now you can send images to attach to the issue. Send images or /done to create the issue.")
		return
	case "await_issue_images":
		title, _ := conv.Data["title"].(string)
		body, _ := conv.Data["body"].(string)
		images, _ := conv.Data["images"].(string)

		reposInterface, hasRepos := conv.Data["repos"].([]interface{})
		if hasRepos && len(reposInterface) > 0 {
			// Multi-repo flow
			repos := make([]map[string]interface{}, 0, len(reposInterface))
			for _, ri := range reposInterface {
				if m, ok := ri.(map[string]interface{}); ok {
					repos = append(repos, m)
				}
			}
			storage.ResetConversation(b.JobsDB, chatID, "telegram")

			// Create the issue on the first repo only
			firstRepo := repos[0]
			firstRepoURL := firstRepo["repo_url"].(string)
			firstProvider := firstRepo["provider"].(string)
			firstToken := firstRepo["token"].(string)

			fullBody := embedImages(body, images, firstProvider, firstToken, firstRepoURL)
			var issueURL string
			var err error
			switch firstProvider {
			case "github":
				issueURL, err = provider.CreateGitHubIssue(firstRepoURL, firstToken, title, fullBody)
			case "gitlab":
				issueURL, err = provider.CreateGitLabIssue(firstRepoURL, firstToken, title, fullBody)
			}
			if err != nil {
				if provider.IsAuthError(err) {
					b.send(chatID, fmt.Sprintf(
						"❌ Authentication failed for %s. Your token may have expired.\n"+
							"Use /connect to refresh your token, then /newissue to try again.",
						firstProvider,
					))
					return
				}
				b.send(chatID, fmt.Sprintf("Failed to create issue: %v", err))
				return
			}
			b.send(chatID, fmt.Sprintf("Issue created: %s\n\nProcessing it across %d repositories...", issueURL, len(repos)))
			b.processMultiIssue(chatID, issueURL, repos, images)
			return
		}

		// Single-repo flow
		repoURL, _ := conv.Data["repo_url"].(string)
		providerName, _ := conv.Data["provider"].(string)
		token, _ := conv.Data["token"].(string)

		storage.ResetConversation(b.JobsDB, chatID, "telegram")

		fullBody := embedImages(body, images, providerName, token, repoURL)
		var issueURL string
		var err error
		switch providerName {
		case "github":
			issueURL, err = provider.CreateGitHubIssue(repoURL, token, title, fullBody)
		case "gitlab":
			issueURL, err = provider.CreateGitLabIssue(repoURL, token, title, fullBody)
		}
		if err != nil {
			if provider.IsAuthError(err) {
				pendingData := map[string]interface{}{
					"pending_action": "create_issue",
					"title":          title,
					"body":           body,
					"repo_url":       repoURL,
					"provider_name":  providerName,
					"token":          token,
					"images":         images,
				}
				if saveErr := storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_token_refresh", pendingData); saveErr != nil {
					log.Printf("[await_issue_images] Failed to save pending action: %v", saveErr)
				}
				b.send(chatID, fmt.Sprintf(
					"❌ Authentication failed for %s. Your token may have expired or been revoked.\n\n"+
						"Use /connect to refresh your token, then /newissue to try again.",
					providerName,
				))
				return
			}
			b.send(chatID, fmt.Sprintf("Failed to create issue: %v", err))
			return
		}
		b.send(chatID, fmt.Sprintf("Issue created: %s\n\nProcessing it now...", issueURL))
		b.processIssueWithImages(chatID, issueURL, token, images)
	case "await_config":
		field, _ := conv.Data["field"].(string)
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		cfg, _ := storage.GetUserConfig(b.JobsDB, chatID)
		if cfg == nil {
			cfg = &storage.UserConfig{ChatID: chatID}
		}
		switch field {
		case "git_name":
			cfg.GitName = text
			b.send(chatID, fmt.Sprintf("Git name set to: %s", text))
		case "git_email":
			cfg.GitEmail = text
			b.send(chatID, fmt.Sprintf("Git email set to: %s", text))
		case "model":
			cfg.AgentModel = text
			b.send(chatID, fmt.Sprintf("AI model set to: %s", text))
		}
		if err := storage.SetUserConfig(b.JobsDB, cfg); err != nil {
			log.Printf("set user config: %v", err)
			b.send(chatID, "Failed to save config.")
		}
	case "await_opencode_provider_custom_id":
		provider := strings.TrimSpace(text)
		if provider == "" {
			b.send(chatID, "Provider id cannot be empty. Use /cancel to abort.")
			return
		}
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_opencode_provider_key",
			map[string]interface{}{"provider": provider})
		b.send(chatID, fmt.Sprintf("Enter the API key for provider %q:", provider))
	case "await_opencode_provider_key":
		provider, _ := conv.Data["provider"].(string)
		if provider == "" {
			storage.ResetConversation(b.JobsDB, chatID, "telegram")
			b.send(chatID, "Provider context lost. Use /config to start over.")
			return
		}
		apiKey := strings.TrimSpace(text)
		if apiKey == "" {
			b.send(chatID, "API key cannot be empty. Use /cancel to abort.")
			return
		}
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		if err := storage.SaveOpenCodeProvider(b.JobsDB, provider, apiKey, ""); err != nil {
			log.Printf("save opencode provider: %v", err)
			b.send(chatID, fmt.Sprintf("Failed to save provider %s: %v", provider, err))
			return
		}
		b.send(chatID, fmt.Sprintf("✅ Provider %s connected. Its models will appear in the OpenCode model list.", provider))
		b.sendOpenCodeProviderList(chatID)
	case "await_agent_input":
		jobIDFloat, _ := conv.Data["job_id"].(float64)
		jobID := int64(jobIDFloat)
		j, err := storage.GetJob(b.JobsDB, jobID)
		if err != nil || j == nil {
			storage.ResetConversation(b.JobsDB, chatID, "telegram")
			b.send(chatID, "Job not found.")
			return
		}
		if j.Status != "awaiting_input" && j.Status != "pr_created" && j.Status != "updating" {
			b.send(chatID, fmt.Sprintf("Agent is not waiting for input. Current status: %s", j.Status))
			return
		}
		// Detect whether this pause happened during the spec (clarification) phase
		// rather than the implement phase. Spec pauses have no "implement" output yet.
		po := agent.ParseProfileOutputs(j.ProfileOutputs)
		if _, hasImpl := po["implement"]; !hasImpl {
			// Spec clarification path: fold the answer into the issue body and
			// re-run the whole profile pipeline (spec is the first phase).
			newCount, _ := storage.IncrementQuestionCount(b.JobsDB, jobID)
			log.Printf("[await_agent_input] spec clarification answer received (count: %d)", newCount)
			newBody := j.IssueBody + "\n\n## Clarification\n\n" + strings.TrimSpace(text)
			if err := storage.UpdateJobIssueBody(b.JobsDB, jobID, newBody); err != nil {
				log.Printf("[await_agent_input] update body: %v", err)
			}
			if err := storage.SetJobProfileOutputs(b.JobsDB, jobID, agent.ProfileOutputs{}.Marshal()); err != nil {
				log.Printf("[await_agent_input] reset profile_outputs: %v", err)
			}
			if err := storage.SetJobStatus(b.JobsDB, jobID, "pending"); err != nil {
				log.Printf("[await_agent_input] set status: %v", err)
			}
			storage.ResetConversation(b.JobsDB, chatID, "telegram")

			grouped, _ := conv.Data["grouped"].(bool)
			if grouped {
				jobs, err := storage.FindJobsByGroupID(b.JobsDB, j.GroupID)
				if err == nil && len(jobs) > 0 {
					jobIDs := make([]int64, 0, len(jobs))
					for _, jj := range jobs {
						storage.SetJobStatus(b.JobsDB, jj.ID, "pending")
						jobIDs = append(jobIDs, jj.ID)
					}
					b.send(chatID, "Got it, re-running spec with clarification across repositories...")
					job.RunGrouped(b.ctx, j.GroupID, jobIDs)
					return
				}
			}
			b.send(chatID, "Got it, re-running spec with clarification...")
			job.Run(b.ctx, jobID)
			return
		}

		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_followup", conv.Data)
		agentCfg := &agent.Config{
			APIKeys:           b.Config.APIKeys,
			TimeoutMins:       b.Config.AgentTimeoutMins,
			WorkspaceBaseDir:  b.Config.WorkspaceDir,
			OpenCodeProviders: b.opencodeEnv(),
		}
		go job.RunFollowUp(b.ctx, jobID, text, b.JobsDB, b.API, agentCfg)
		b.send(chatID, "Got it, continuing work on the issue...")
	case "await_clarifying_questions":
		answers := strings.TrimSpace(text)
		if answers == "" {
			b.send(chatID, "Please answer the questions to help me create a plan.")
			return
		}

		conv.Data["answers"] = answers
		title, _ := conv.Data["title"].(string)
		body, _ := conv.Data["body"].(string)
		agentName, _ := conv.Data["agent_name"].(string)
		agentModel, _ := conv.Data["agent_model"].(string)

		if agentName == "" {
			agentName = b.Config.DefaultAgent
		}

		agentCfg := &agent.Config{
			APIKeys:           b.Config.APIKeys,
			TimeoutMins:       b.Config.AgentTimeoutMins,
			WorkspaceBaseDir:  b.Config.WorkspaceDir,
			OpenCodeProviders: b.opencodeEnv(),
		}

		b.send(chatID, "Generating implementation plan...")

		planWorkspace, _ := conv.Data["plan_workspace"].(string)
		repoSources, _ := conv.Data["repo_sources"].([]string)
		prompt := agent.BuildPlanFromAnswers(title, body, answers, repoSources...)
		planOutput, agentErr := agent.RunPlanAgent(b.ctx, agentName, agentModel, planWorkspace, prompt, agentCfg)
		if agentErr != nil {
			log.Printf("[await_clarifying_questions] Failed to generate plan: %v", agentErr)
			b.send(chatID, fmt.Sprintf("Failed to generate plan: %v. Please try again or use /cancel to abort.", agentErr))
			return
		}

		issueURL, _ := conv.Data["issue_url"].(string)
		providerName, _ := conv.Data["provider"].(string)

		multiRepo, _ := conv.Data["multi_repo"].(bool)
		var gitToken string
		if multiRepo {
			reposInterface, _ := conv.Data["repos"].([]interface{})
			if len(reposInterface) > 0 {
				if firstRepo, ok := reposInterface[0].(map[string]interface{}); ok {
					gitToken, _ = firstRepo["token"].(string)
				}
			}
		} else {
			gitToken, _ = conv.Data["git_token"].(string)
			repoURL, _ := conv.Data["repo_url"].(string)
			if conn, err := storage.FindConnectionByRepo(b.JobsDB, chatID, repoURL); err == nil && conn != nil {
				gitToken = conn.GitToken
			}
		}

		comment := fmt.Sprintf("## Implementation Plan\n\n%s", planOutput)
		if err := provider.PostIssueComment(providerName, issueURL, gitToken, comment); err != nil {
			log.Printf("[await_clarifying_questions] Failed to post plan comment: %v", err)
			b.send(chatID, "⚠️ Couldn't post plan as a GitHub comment (check token permissions), but it's shown below.")
		} else {
			b.send(chatID, "Plan posted as comment on the issue.")
		}

		conv.Data["plan"] = planOutput
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_plan_review", conv.Data)

		keyboard := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("Confirm", "plan:confirm"),
				tgbotapi.NewInlineKeyboardButtonData("Cancel", "plan:cancel"),
			),
		)

		b.sendChunked(chatID, "Implementation plan ready:", planOutput)
		confirm := tgbotapi.NewMessage(chatID, "Do you want to proceed with this plan? Reply with changes or tap Confirm.")
		confirm.ReplyMarkup = keyboard
		b.API.Send(confirm)

	case "await_plan_review":
		mods := strings.TrimSpace(text)
		modsLower := strings.ToLower(mods)

		// Detect confirmation intent — user sent text instead of tapping Confirm button
		confirmPhrases := []string{
			"yes", "confirm", "proceed", "go ahead", "start", "execute",
			"do it", "looks good", "ship it", "lgtm", "approved", "approve",
			"start executing", "begin", "run", "execute it", "apply",
		}
		for _, phrase := range confirmPhrases {
			if modsLower == phrase || strings.HasPrefix(modsLower, phrase+" ") || strings.HasPrefix(modsLower, phrase+"!") {
				log.Printf("[await_plan_review] Text match confirm intent: %q", mods)
				// Treat as button tap — proceed with execution
				if multiRepo, _ := conv.Data["multi_repo"].(bool); multiRepo {
					b.proceedWithMultiPlan(chatID, conv)
				} else {
					b.proceedWithPlan(chatID, conv)
				}
				return
			}
		}

		title, _ := conv.Data["title"].(string)
		body, _ := conv.Data["body"].(string)
		answers, _ := conv.Data["answers"].(string)
		agentName, _ := conv.Data["agent_name"].(string)
		agentModel, _ := conv.Data["agent_model"].(string)

		if agentName == "" {
			agentName = b.Config.DefaultAgent
		}

		agentCfg := &agent.Config{
			APIKeys:           b.Config.APIKeys,
			TimeoutMins:       b.Config.AgentTimeoutMins,
			WorkspaceBaseDir:  b.Config.WorkspaceDir,
			OpenCodeProviders: b.opencodeEnv(),
		}

		updatedAnswers := answers
		if mods != "" {
			updatedAnswers = fmt.Sprintf("%s\n\nUser requested changes:\n%s", answers, mods)
			conv.Data["answers"] = updatedAnswers
		}

		// Persist modifications before running the agent so a daemon restart
		// doesn't lose the user's changes.
		storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_plan_regen", conv.Data)

		b.send(chatID, "⏳ Regenerating plan with your changes...")

		savedData := conv.Data
		go func() {
			heartbeatStop := make(chan struct{})
			go func() {
				ticker := time.NewTicker(30 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-heartbeatStop:
						return
					case <-ticker.C:
						b.send(chatID, "⏳ Still thinking...")
					}
				}
			}()

			planWorkspace, _ := savedData["plan_workspace"].(string)
			repoSources, _ := savedData["repo_sources"].([]string)
			prompt := agent.BuildPlanFromAnswers(title, body, updatedAnswers, repoSources...)
			planOutput, agentErr := agent.RunPlanAgent(b.ctx, agentName, agentModel, planWorkspace, prompt, agentCfg)
			close(heartbeatStop)

			if agentErr != nil {
				log.Printf("[await_plan_review] Failed to regenerate plan: %v", agentErr)
				// Restore state so the user can try again
				storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_plan_review", savedData)
				b.send(chatID, fmt.Sprintf("❌ Failed to regenerate plan: %v\n\nReply again to retry.", agentErr))
				return
			}

			savedData["plan"] = planOutput
			storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_plan_review", savedData)

			keyboard := tgbotapi.NewInlineKeyboardMarkup(
				tgbotapi.NewInlineKeyboardRow(
					tgbotapi.NewInlineKeyboardButtonData("Confirm", "plan:confirm"),
					tgbotapi.NewInlineKeyboardButtonData("Cancel", "plan:cancel"),
				),
			)
			b.sendChunked(chatID, "Updated plan:", planOutput)
			confirm := tgbotapi.NewMessage(chatID, "Reply with further changes or tap Confirm.")
			confirm.ReplyMarkup = keyboard
			b.API.Send(confirm)
		}()

	case "await_plan_regen":
		b.send(chatID, "⏳ Still regenerating the plan — please wait a moment.")

	case "await_clarifying_questions_gen":
		b.send(chatID, "⏳ Still analyzing the issue — please wait a moment.")

	case "await_followup":
		jobIDFloat, _ := conv.Data["job_id"].(float64)
		jobID := int64(jobIDFloat)
		j, err := storage.GetJob(b.JobsDB, jobID)
		if err != nil || j == nil {
			storage.ResetConversation(b.JobsDB, chatID, "telegram")
			b.send(chatID, "Job not found.")
			return
		}
		if j.Status == "updating" {
			b.send(chatID, "A follow-up is already in progress. Please wait for it to complete.")
			return
		}
		if j.Status == "running" {
			// Queue the follow-up — it will be processed when the job finishes.
			storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_followup", map[string]interface{}{
				"job_id":      float64(jobID),
				"queued":      true,
				"queued_text": text,
			})
			b.send(chatID, fmt.Sprintf("Job #%d is still working. Your message has been queued and will be processed when it completes.", jobID))
			return
		}
		if j.Status != "pr_created" {
			storage.ResetConversation(b.JobsDB, chatID, "telegram")
			b.send(chatID, fmt.Sprintf("Follow-up not available for job with status '%s'.", j.Status))
			return
		}
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		agentCfg := &agent.Config{
			APIKeys:     b.Config.APIKeys,
			TimeoutMins: b.Config.AgentTimeoutMins,
		}
		go job.RunFollowUp(b.ctx, jobID, text, b.JobsDB, b.API, agentCfg)
		b.send(chatID, "Got it, continuing work on the issue...")
	case "await_quickfix_url":
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		if !isIssueURL(text) {
			b.send(chatID, "That doesn't look like a valid GitHub or GitLab issue URL. Use /quickfix to try again.")
			return
		}
		issueURL := strings.TrimSpace(text)
		providerName := detectProvider(issueURL)
		lookupURL := extractRepoURL(issueURL)
		conn, _ := storage.FindConnectionByRepo(b.JobsDB, chatID, lookupURL)
		if conn == nil {
			b.send(chatID, "No connection found for this repository. Use /connect to add it first.")
			return
		}
		if existing := storage.FindActiveJobByIssue(b.JobsDB, chatID, issueURL); existing != nil {
			b.send(chatID, fmt.Sprintf("⚠️ Job #%d is already working on this issue (status: %s).", existing.ID, existing.Status))
			return
		}
		var title, body, issueID string
		var fetchErr error
		switch providerName {
		case "github":
			issue, e := provider.FetchGitHubIssue(issueURL, conn.GitToken)
			if e != nil {
				fetchErr = e
			} else {
				title = issue.Title
				body = issue.Body
				issueID = fmt.Sprintf("%d", issue.Number)
			}
		case "gitlab":
			issue, e := provider.FetchGitLabIssue(issueURL, conn.GitToken)
			if e != nil {
				fetchErr = e
			} else {
				title = issue.Title
				body = issue.Description
				issueID = fmt.Sprintf("%d", issue.IID)
			}
		}
		if fetchErr != nil {
			if provider.IsAuthError(fetchErr) {
				b.send(chatID, fmt.Sprintf("Authentication failed for %s. Use /connect to refresh your token.", providerName))
				return
			}
			b.send(chatID, fmt.Sprintf("Failed to fetch issue: %v", fetchErr))
			return
		}
		if issueID == "" {
			b.send(chatID, "Failed to parse issue ID from fetched issue.")
			return
		}
		if body != "" {
			body = provider.EnrichIssueBody(providerName, issueURL, conn.GitToken, body)
		}
		defaultBranch := conn.DefaultBranch
		if defaultBranch == "" {
			defaultBranch = "main"
		}
		userCfg, _ := storage.GetUserConfig(b.JobsDB, chatID)
		agentName := b.Config.DefaultAgent
		agentModel := b.Config.DefaultModel
		if userCfg != nil {
			if userCfg.Agent != "" {
				agentName = userCfg.Agent
			}
			if userCfg.AgentModel != "" {
				agentModel = userCfg.AgentModel
			}
		}

		// Intelligent routing: override with category-based recommendation
		// when no explicit user preference is set.
		if userCfg == nil || userCfg.Agent == "" || userCfg.AgentModel == "" {
			recAgent, recModel, recPhaseModels := agent.SelectAgentAndModel(title, body, agentName, agentModel, nil)
			if userCfg == nil || userCfg.Agent == "" {
				agentName = recAgent
			}
			if userCfg == nil || userCfg.AgentModel == "" {
				agentModel = recModel
			}
			_ = recPhaseModels
		}
		j := &storage.Job{
			ChatID:        chatID,
			IssueID:       issueID,
			IssueTitle:    title,
			IssueBody:     body,
			IssueURL:      issueURL,
			RepoURL:       lookupURL,
			Provider:      providerName,
			GitToken:      conn.GitToken,
			Agent:         agentName,
			AgentModel:    agentModel,
			DefaultBranch: defaultBranch,
		}
		jobID, err := storage.CreateJob(b.JobsDB, j)
		if err != nil {
			b.send(chatID, fmt.Sprintf("Failed to create job: %v", err))
			return
		}
		b.send(chatID, fmt.Sprintf("⚡ QuickFix started for job #%d — PR incoming shortly.", jobID))
		job.Run(b.ctx, jobID)
	case "idle":
		if isIssueURL(text) {
			b.processIssueWithImages(chatID, text, "", "")
		} else {
			b.send(chatID, "Send an issue URL or use /connect to add a repository.")
		}
	case "await_repo":
		// Device flow already obtained the token; user is now supplying the repo URL.
		providerName, _ := conv.Data["provider"].(string)
		token, _ := conv.Data["token"].(string)
		if providerName == "" || token == "" {
			storage.ResetConversation(b.JobsDB, chatID, "telegram")
			b.send(chatID, "Something went wrong. Use /connect to start over.")
			return
		}
		repoURL := extractRepoURL(strings.TrimSpace(text))
		defaultBranch := provider.GetDefaultBranch(repoURL, token, providerName)

		// Update existing connection if one exists for this repo, otherwise create new.
		existing, _ := storage.FindConnectionByRepo(b.JobsDB, chatID, repoURL)
		if existing != nil {
			if err := storage.UpdateConnectionToken(b.JobsDB, chatID, repoURL, token); err != nil {
				log.Printf("update connection token: %v", err)
				b.send(chatID, "Failed to update connection. Please try again.")
				return
			}
			if defaultBranch != "" {
				storage.UpdateConnectionDefaultBranch(b.JobsDB, chatID, repoURL, defaultBranch)
			}
			b.send(chatID, fmt.Sprintf("✅ Token refreshed for %s! Send an issue URL to start a job.", repoURL))
		} else {
			if err := storage.SaveConnection(b.JobsDB, chatID, providerName, repoURL, token, defaultBranch); err != nil {
				log.Printf("save connection: %v", err)
				b.send(chatID, "Failed to save connection. Please try again.")
				return
			}
			b.send(chatID, fmt.Sprintf("Connected! Send a %s issue URL to start a job.", providerName))
		}
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
	case "await_plan_approval":
		jobIDFloat, _ := conv.Data["job_id"].(float64)
		jobID := int64(jobIDFloat)
		j, err := storage.GetJob(b.JobsDB, jobID)
		if err != nil || j == nil {
			storage.ResetConversation(b.JobsDB, chatID, "telegram")
			b.send(chatID, "Job not found.")
			return
		}
		mods := strings.TrimSpace(text)
		modsLower := strings.ToLower(mods)
		confirmPhrases := []string{"yes", "confirm", "proceed", "go ahead", "start", "execute", "do it", "looks good", "ship it", "lgtm", "approved", "approve", "ok", "okay"}
		isConfirm := mods == ""
		for _, phrase := range confirmPhrases {
			if modsLower == phrase {
				isConfirm = true
				break
			}
		}
		if isConfirm {
			storage.SetJobStatus(b.JobsDB, jobID, "plan_confirmed")
			storage.ResetConversation(b.JobsDB, chatID, "telegram")
			b.send(chatID, "✅ Plan confirmed. Continuing...")
			if j != nil && j.GroupID != "" {
				jobs, _ := storage.FindJobsByGroupID(b.JobsDB, j.GroupID)
				ids := make([]int64, 0, len(jobs))
				for _, jj := range jobs {
					ids = append(ids, jj.ID)
				}
				go job.RunGrouped(b.ctx, j.GroupID, ids)
			} else {
				go job.Run(b.ctx, jobID)
			}
			return
		}
		// Otherwise treat as feedback -> revision requested
		newBody := j.IssueBody + "\n\n## Plan Feedback (user requested changes)\n\n" + mods
		if err := storage.UpdateJobIssueBody(b.JobsDB, jobID, newBody); err != nil {
			log.Printf("[await_plan_approval] update body: %v", err)
		}
		if err := storage.SetJobProfileOutputs(b.JobsDB, jobID, "{}"); err != nil {
			log.Printf("[await_plan_approval] reset outputs: %v", err)
		}
		storage.SetJobStatus(b.JobsDB, jobID, "plan_revision_requested")
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		b.send(chatID, "🔄 Revising spec with your feedback...")
		if j != nil && j.GroupID != "" {
			jobs, _ := storage.FindJobsByGroupID(b.JobsDB, j.GroupID)
			ids := make([]int64, 0, len(jobs))
			for _, jj := range jobs {
				ids = append(ids, jj.ID)
			}
			go job.RunGrouped(b.ctx, j.GroupID, ids)
		} else {
			go job.Run(b.ctx, jobID)
		}

	case "await_branch_confirm":
		issueURL, _ := conv.Data["issue_url"].(string)
		gitToken, _ := conv.Data["git_token"].(string)
		detectedBranch, _ := conv.Data["detected_branch"].(string)
		repoURL, _ := conv.Data["repo_url"].(string)
		storage.ResetConversation(b.JobsDB, chatID, "telegram")

		chosenBranch := strings.TrimSpace(text)
		if chosenBranch == "" {
			chosenBranch = detectedBranch
		}
		log.Printf("[await_branch_confirm] Using branch %q for %s", chosenBranch, repoURL)
		if err := storage.UpdateConnectionDefaultBranch(b.JobsDB, chatID, repoURL, chosenBranch); err != nil {
			log.Printf("[await_branch_confirm] Failed to persist branch: %v", err)
		}
		b.startJob(chatID, issueURL, gitToken, chosenBranch, "")
	case "await_branch_select":
		reposInterface, _ := conv.Data["repos"].([]interface{})
		repos := make([]map[string]interface{}, 0, len(reposInterface))
		for _, ri := range reposInterface {
			if m, ok := ri.(map[string]interface{}); ok {
				repos = append(repos, m)
			}
		}
		currentIdxFloat, _ := conv.Data["current_repo_idx"].(float64)
		currentIdx := int(currentIdxFloat)

		if currentIdx >= len(repos) {
			storage.ResetConversation(b.JobsDB, chatID, "telegram")
			b.send(chatID, "Something went wrong. Use /newissue to start over.")
			return
		}

		repo := repos[currentIdx]
		chosenBranch := strings.TrimSpace(text)
		if chosenBranch == "" {
			chosenBranch, _ = repo["default_branch"].(string)
			if chosenBranch == "" {
				chosenBranch = "main"
			}
		}
		repo["default_branch"] = chosenBranch

		repoURL := repo["repo_url"].(string)
		if err := storage.UpdateConnectionDefaultBranch(b.JobsDB, chatID, repoURL, chosenBranch); err != nil {
			log.Printf("[await_branch_select] Failed to persist branch for %s: %v", repoURL, err)
		}

		currentIdx++
		if currentIdx < len(repos) {
			storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_branch_select",
				map[string]interface{}{
					"repos":            repos,
					"current_repo_idx": float64(currentIdx),
				})
			nextRepo := repos[currentIdx]
			if nextBranches, ok := nextRepo["branches"].([]interface{}); ok && len(nextBranches) > 0 {
				b.sendBranchSelectKeyboard(chatID, fmt.Sprintf("Select branch for [%s] %s:", nextRepo["provider"], nextRepo["repo_url"]), nextBranches, currentIdx)
			} else {
				b.send(chatID, fmt.Sprintf(
					"Select branch for [%s] %s:\nDetected default branch: *%s*\n\n"+
						"Send a branch name or press Enter to use the detected branch.",
					nextRepo["provider"], nextRepo["repo_url"], nextRepo["default_branch"],
				))
			}
		} else {
			storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_issue_desc",
				map[string]interface{}{
					"repos": repos,
				})
			repoBranchList := make([]string, len(repos))
			for i, r := range repos {
				repoBranchList[i] = fmt.Sprintf("%s (branch: %s)", r["repo_url"], r["default_branch"])
			}
			b.send(chatID, fmt.Sprintf("Describe the issue for the selected repositories:\n%s\n\nFirst line = title, rest = description.",
				strings.Join(repoBranchList, "\n")))
		}
		return
	case "await_repo_select":
		b.send(chatID, "Please select repositories using the buttons above, then tap \"Done\".")
		return
	case "await_logs":
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		var jobID int64
		fmt.Sscanf(text, "%d", &jobID)
		if jobID == 0 {
			b.send(chatID, "Invalid job ID. Use /logs to try again.")
			return
		}
		b.showLogs(chatID, jobID)
	case "await_preview":
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		var jobID int64
		fmt.Sscanf(text, "%d", &jobID)
		if jobID == 0 {
			b.send(chatID, "Invalid job ID. Use /preview to try again.")
			return
		}
		b.handlePreview(chatID, jobID)
	case "await_retry":
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		var jobID int64
		fmt.Sscanf(text, "%d", &jobID)
		if jobID == 0 {
			b.send(chatID, "Invalid job ID. Use /retry to try again.")
			return
		}
		b.retryJob(chatID, jobID)
	case "await_done":
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		if strings.TrimSpace(text) == "all" {
			b.doneAll(chatID)
			return
		}
		var jobID int64
		fmt.Sscanf(text, "%d", &jobID)
		if jobID == 0 {
			b.send(chatID, "Invalid job ID. Use /done to try again.")
			return
		}
		b.doneJob(chatID, jobID)
	case "await_followup_id":
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		var jobID int64
		fmt.Sscanf(text, "%d", &jobID)
		if jobID == 0 {
			b.send(chatID, "Invalid job ID. Use /followup to try again.")
			return
		}
		b.startFollowUp(chatID, jobID)
	case "await_cancel":
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		var jobID int64
		fmt.Sscanf(text, "%d", &jobID)
		if jobID == 0 {
			b.send(chatID, "Invalid job ID. Use /cancel to try again.")
			return
		}
		b.handleCancelJob(chatID, jobID)
	case "await_skill_id":
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		skillID := strings.TrimSpace(text)
		b.send(chatID, fmt.Sprintf("Installing skill %s...", skillID))
		go b.installSkill(chatID, agent.Skill{ID: skillID})
	case "await_issues_filter":
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		filterStatus := strings.ToLower(strings.TrimSpace(text))
		if filterStatus == "" {
			filterStatus = "open"
		}
		b.showIssues(chatID, filterStatus, 0)
	case "await_add_user":
		if !storage.IsAdmin(b.JobsDB, chatID) {
			storage.ResetConversation(b.JobsDB, chatID, "telegram")
			b.send(chatID, "Only the admin can add users.")
			return
		}
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		var userID int64
		fmt.Sscanf(text, "%d", &userID)
		if userID == 0 {
			b.send(chatID, "Invalid user ID. Use /add_user to try again.")
			return
		}
		if err := storage.AddAuthorizedUser(b.JobsDB, userID, "user", chatID); err != nil {
			b.send(chatID, fmt.Sprintf("Failed to add user: %v", err))
			return
		}
		b.send(chatID, fmt.Sprintf("User %d added.", userID))
	case "await_delete_user":
		if !storage.IsAdmin(b.JobsDB, chatID) {
			storage.ResetConversation(b.JobsDB, chatID, "telegram")
			b.send(chatID, "Only the admin can delete users.")
			return
		}
		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		var userID int64
		fmt.Sscanf(text, "%d", &userID)
		if userID == 0 {
			b.send(chatID, "Invalid user ID. Use /delete_user to try again.")
			return
		}
		if userID == chatID {
			b.send(chatID, "You cannot delete yourself.")
			return
		}
		if err := storage.RemoveAuthorizedUser(b.JobsDB, userID); err != nil {
			b.send(chatID, fmt.Sprintf("Failed to delete user: %v", err))
			return
		}
		b.send(chatID, fmt.Sprintf("User %d removed.", userID))
	}
}

// embedImages downloads images from Telegram URLs and embeds them in the issue
// body by uploading to the provider's hosting. Images that fail to upload or
// would exceed the body size limit are skipped.
func embedImages(body, images, providerName, token, repoURL string) string {
	if images == "" {
		return body
	}

	entries := strings.Split(images, ";")
	var imageMarkdown strings.Builder
	for _, entry := range entries {
		parts := strings.SplitN(entry, "|", 2)
		if len(parts) < 1 || parts[0] == "" {
			continue
		}
		url := parts[0]

		resp, err := http.Get(url)
		if err != nil {
			log.Printf("[embedImages] Failed to download image: %v", err)
			continue
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			log.Printf("[embedImages] Failed to read image data: %v", err)
			continue
		}

		var imgURL string
		switch providerName {
		case "github":
			imgURL, err = provider.UploadGitHubImage(token, repoURL, data)
		case "gitlab":
			imgURL, err = provider.UploadGitLabImage(token, repoURL, data)
		default:
			log.Printf("[embedImages] Unknown provider: %s", providerName)
			continue
		}
		if err != nil {
			log.Printf("[embedImages] Failed to upload image: %v", err)
			continue
		}

		markdown := fmt.Sprintf("\n\n![image](%s)", imgURL)

		// GitHub API accepts body up to 65536 chars — skip if we'd exceed that
		if len(body)+imageMarkdown.Len()+len(markdown) > 64000 {
			log.Printf("[embedImages] Skipping image, body would exceed size limit")
			continue
		}

		imageMarkdown.WriteString(markdown)
	}

	if imageMarkdown.Len() == 0 {
		return body
	}

	return body + imageMarkdown.String()
}

func (b *Bot) processIssueWithImages(chatID int64, issueURL, gitToken, images string) {
	providerName := detectProvider(issueURL)
	if providerName == "" {
		b.send(chatID, "Unsupported provider. Use GitHub or GitLab issue URL.")
		return
	}

	lookupURL := extractRepoURL(issueURL)
	log.Printf("[processIssue] Looking up connection for chatID=%d, repoURL=%q", chatID, lookupURL)
	conn, _ := storage.FindConnectionByRepo(b.JobsDB, chatID, lookupURL)

	var token string
	if gitToken != "" {
		token = gitToken
	} else if conn != nil {
		token = conn.GitToken
	} else {
		log.Printf("[processIssue] No connection found for repoURL=%q", lookupURL)
	}

	if token == "" {
		b.send(chatID, "No git token found. Use /connect to add a repository first.")
		return
	}

	if existing := storage.FindActiveJobByIssue(b.JobsDB, chatID, issueURL); existing != nil {
		b.send(chatID, fmt.Sprintf("⚠️ Job #%d is already working on this issue (status: %s).", existing.ID, existing.Status))
		return
	}

	defaultBranch := "main"
	if conn != nil && conn.DefaultBranch != "" {
		defaultBranch = conn.DefaultBranch
	}

	jobCount, _ := storage.CountJobsByRepo(b.JobsDB, chatID, lookupURL)
	if jobCount == 0 && conn != nil {
		log.Printf("[processIssue] First issue for repo, prompting for branch confirmation")
		data := map[string]interface{}{
			"issue_url":       issueURL,
			"git_token":       token,
			"detected_branch": defaultBranch,
			"repo_url":        lookupURL,
		}

		branches, err := provider.ListBranches(lookupURL, token, providerName)
		if err == nil && len(branches) > 0 {
			branchList := buildBranchList(branches, defaultBranch)
			data["branches"] = branchList
			storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_branch_confirm", data)
			b.sendBranchKeyboard(chatID, "This is the first issue for this repository.\nSelect a branch:", branchList)
		} else {
			storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_branch_confirm", data)
			b.send(chatID, fmt.Sprintf(
				"This is the first issue for this repository.\n"+
					"Detected default branch: *%s*\n\n"+
					"Send a different branch name to override, or press Enter to use the detected branch.",
				defaultBranch,
			))
		}
		return
	}

	b.startJob(chatID, issueURL, token, defaultBranch, images)
}

func (b *Bot) startJob(chatID int64, issueURL, gitToken, defaultBranch, images string) {
	providerName := detectProvider(issueURL)
	repoURL := extractRepoURL(issueURL)

	var title, body, issueID string
	var err error

	switch providerName {
	case "github":
		issue, e := provider.FetchGitHubIssue(issueURL, gitToken)
		if e != nil {
			err = e
		} else {
			title = issue.Title
			body = issue.Body
			issueID = fmt.Sprintf("%d", issue.Number)
		}
	case "gitlab":
		issue, e := provider.FetchGitLabIssue(issueURL, gitToken)
		if e != nil {
			err = e
		} else {
			title = issue.Title
			body = issue.Description
			issueID = fmt.Sprintf("%d", issue.IID)
		}
	}

	if err != nil {
		if provider.IsAuthError(err) {
			pendingData := map[string]interface{}{
				"pending_action": "process_issue",
				"issue_url":      issueURL,
				"repo_url":       repoURL,
				"provider_name":  providerName,
			}
			if saveErr := storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_token_refresh", pendingData); saveErr != nil {
				log.Printf("[startPlanMode] Failed to save pending action: %v", saveErr)
			}
			b.send(chatID, fmt.Sprintf(
				"Authentication failed for %s. Your token may have expired or been revoked.\n\n"+
					"Use /connect to refresh your token for this repository.", providerName,
			))
			return
		}
		b.send(chatID, fmt.Sprintf("Failed to fetch issue: %v", err))
		return
	}
	if issueID == "" {
		b.send(chatID, "Failed to parse issue ID from fetched issue.")
		return
	}

	if body != "" {
		body = provider.EnrichIssueBody(providerName, issueURL, gitToken, body)
	}

	userCfg, _ := storage.GetUserConfig(b.JobsDB, chatID)
	agentName := b.Config.DefaultAgent
	agentModel := b.Config.DefaultModel
	if userCfg != nil {
		if userCfg.Agent != "" {
			agentName = userCfg.Agent
		}
		if userCfg.AgentModel != "" {
			agentModel = userCfg.AgentModel
		}
	}

	// Intelligent routing: override with category-based recommendation
	// when no explicit user preference is set.
	if userCfg == nil || userCfg.Agent == "" || userCfg.AgentModel == "" {
		recAgent, recModel, recPhaseModels := agent.SelectAgentAndModel(title, body, agentName, agentModel, nil)
		if userCfg == nil || userCfg.Agent == "" {
			agentName = recAgent
		}
		if userCfg == nil || userCfg.AgentModel == "" {
			agentModel = recModel
		}
		_ = recPhaseModels
	}

	repoParsed, _ := url.Parse(repoURL)
	pathParts := strings.Split(strings.Trim(repoParsed.Path, "/"), "/")
	var workspacePath string
	if len(pathParts) >= 2 {
		workspacePath = filepath.Join(b.Config.WorkspaceDir, providerName, pathParts[0], pathParts[1], issueID)
	} else {
		workspacePath = filepath.Join(b.Config.WorkspaceDir, "repo", issueID)
	}

	j := &storage.Job{
		ChatID:        chatID,
		IssueID:       issueID,
		IssueTitle:    title,
		IssueBody:     body,
		IssueURL:      issueURL,
		RepoURL:       repoURL,
		Provider:      providerName,
		GitToken:      gitToken,
		Agent:         agentName,
		AgentModel:    agentModel,
		DefaultBranch: defaultBranch,
		Images:        images,
		Status:        "planning",
	}
	jobID, jerr := storage.CreateJob(b.JobsDB, j)
	if jerr != nil {
		b.send(chatID, fmt.Sprintf("❌ Failed to create job: %v", jerr))
		return
	}
	storage.SetJobWorkspace(b.JobsDB, jobID, workspacePath)

	b.send(chatID, "🔍 Cloning repository...")

	os.MkdirAll(workspacePath, 0755)
	if cloneErr := git.Clone(repoURL, gitToken, workspacePath, defaultBranch); cloneErr != nil {
		log.Printf("[startJob] Failed to clone repo: %v", cloneErr)
		b.send(chatID, fmt.Sprintf("❌ Failed to clone repository: %v", cloneErr))
		storage.SetJobStatus(b.JobsDB, jobID, "failed")
		return
	}
	job.ChmodWorkspace(workspacePath)

	storage.ResetConversation(b.JobsDB, chatID, "telegram")
	storage.SetJobStatus(b.JobsDB, jobID, "pending")
	b.send(chatID, "✅ Starting implementation (profile pipeline)...")
	job.Run(b.ctx, jobID)
}

// generateAndReviewPlan runs plan generation with the given answers (may be empty)
// and presents the result to the user for confirmation or modification.
func (b *Bot) generateAndReviewPlan(chatID int64, title, body, answers, agentName, agentModel, planWorkspace, issueURL, providerName, gitToken string, agentCfg *agent.Config, convData map[string]interface{}, repoSources ...string) {
	b.send(chatID, "Generating implementation plan...")

	prompt := agent.BuildPlanFromAnswers(title, body, answers, repoSources...)
	planOutput, err := agent.RunPlanAgent(b.ctx, agentName, agentModel, planWorkspace, prompt, agentCfg)
	if err != nil {
		log.Printf("[generateAndReviewPlan] Failed to generate plan: %v", err)
		b.send(chatID, fmt.Sprintf("❌ Failed to generate plan: %v. Please try again.", err))
		return
	}

	comment := fmt.Sprintf("## Implementation Plan\n\n%s", planOutput)
	if err := provider.PostIssueComment(providerName, issueURL, gitToken, comment); err != nil {
		log.Printf("[generateAndReviewPlan] Failed to post plan comment: %v", err)
		b.send(chatID, "⚠️ Couldn't post plan as a comment (check token permissions), but it's shown below.")
	} else {
		b.send(chatID, "Plan posted as comment on the issue.")
	}

	convData["plan"] = planOutput
	storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_plan_review", convData)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("Confirm", "plan:confirm"),
			tgbotapi.NewInlineKeyboardButtonData("Cancel", "plan:cancel"),
		),
	)
	b.sendChunked(chatID, "Implementation plan ready:", planOutput)
	confirm := tgbotapi.NewMessage(chatID, "Do you want to proceed with this plan? Reply with changes or tap Confirm.")
	confirm.ReplyMarkup = keyboard
	b.API.Send(confirm)
}

func (b *Bot) proceedWithPlan(chatID int64, conv *storage.Conversation) {
	body, _ := conv.Data["body"].(string)
	plan, _ := conv.Data["plan"].(string)

	jobIDFloat, _ := conv.Data["job_id"].(float64)
	jobID := int64(jobIDFloat)

	storage.ResetConversation(b.JobsDB, chatID, "telegram")

	fullBody := body
	if plan != "" {
		planSection := fmt.Sprintf("\n\n## Implementation Plan\n\n%s", plan)
		fullBody = body + planSection
	}

	if jobID > 0 {
		storage.SetJobPlan(b.JobsDB, jobID, plan)
		storage.UpdateJobIssueBody(b.JobsDB, jobID, fullBody)
		storage.SetJobStatus(b.JobsDB, jobID, "pending")
		b.send(chatID, "✅ Plan confirmed! Starting implementation...")
		job.Run(b.ctx, jobID)
		return
	}

	b.send(chatID, "❌ No job found for this plan. Please start over with a new issue URL.")
	log.Printf("[proceedWithPlan] missing job_id in conversation data for chat %d", chatID)
}

func (b *Bot) proceedWithMultiPlan(chatID int64, conv *storage.Conversation) {
	title, _ := conv.Data["title"].(string)
	body, _ := conv.Data["body"].(string)
	plan, _ := conv.Data["plan"].(string)
	groupID, _ := conv.Data["group_id"].(string)

	jobIDsRaw, _ := conv.Data["job_ids"].([]interface{})

	storage.ResetConversation(b.JobsDB, chatID, "telegram")

	fullBody := body
	if plan != "" {
		fullBody = body + fmt.Sprintf("\n\n## Implementation Plan\n\n%s", plan)
	}

	var existingIDs []int64
	for _, raw := range jobIDsRaw {
		switch v := raw.(type) {
		case float64:
			existingIDs = append(existingIDs, int64(v))
		case int64:
			existingIDs = append(existingIDs, v)
		}
	}

	if len(existingIDs) > 0 {
		for _, jobID := range existingIDs {
			storage.SetJobPlan(b.JobsDB, jobID, plan)
			storage.UpdateJobIssueBody(b.JobsDB, jobID, fullBody)
			storage.SetJobStatus(b.JobsDB, jobID, "pending")
		}
		b.send(chatID, "✅ Plan confirmed! Starting implementation across all repositories...")
		job.RunGrouped(b.ctx, groupID, existingIDs)
		return
	}

	// Fallback: create new jobs if no existing job_ids were found
	issueURL, _ := conv.Data["issue_url"].(string)
	issueID, _ := conv.Data["issue_id"].(string)
	images, _ := conv.Data["images"].(string)
	reposInterface, _ := conv.Data["repos"].([]interface{})
	createdIDs := make([]int64, 0, len(reposInterface))
	for _, ri := range reposInterface {
		repo, ok := ri.(map[string]interface{})
		if !ok {
			continue
		}
		rURL, _ := repo["repo_url"].(string)
		rProvider, _ := repo["provider"].(string)
		rToken, _ := repo["token"].(string)
		rBranch, _ := repo["default_branch"].(string)
		if rBranch == "" {
			rBranch = "main"
		}

		j := &storage.Job{
			ChatID:        chatID,
			IssueID:       issueID,
			IssueTitle:    title,
			IssueBody:     fullBody,
			IssueURL:      issueURL,
			RepoURL:       rURL,
			Provider:      rProvider,
			GitToken:      rToken,
			Agent:         b.Config.DefaultAgent,
			AgentModel:    b.Config.DefaultModel,
			DefaultBranch: rBranch,
			Images:        images,
			GroupID:       groupID,
			Plan:          plan,
		}
		jobID, err := storage.CreateJob(b.JobsDB, j)
		if err != nil {
			b.send(chatID, fmt.Sprintf("Failed to create job for %s: %v", rURL, err))
			continue
		}
		createdIDs = append(createdIDs, jobID)
	}

	if len(createdIDs) == 0 {
		b.send(chatID, "Failed to create any jobs.")
		return
	}

	b.send(chatID, "✅ Plan confirmed! Starting implementation across all repositories...")
	job.RunGrouped(b.ctx, groupID, createdIDs)
}

func (b *Bot) continueIssueProcessing(chatID int64, issueURL, gitToken, defaultBranch, images string) {
	providerName := detectProvider(issueURL)
	repoURL := extractRepoURL(issueURL)

	var title, body, issueID string
	var err error

	switch providerName {
	case "github":
		issue, e := provider.FetchGitHubIssue(issueURL, gitToken)
		if e != nil {
			err = e
		} else {
			title = issue.Title
			body = issue.Body
			issueID = fmt.Sprintf("%d", issue.Number)
		}
	case "gitlab":
		issue, e := provider.FetchGitLabIssue(issueURL, gitToken)
		if e != nil {
			err = e
		} else {
			title = issue.Title
			body = issue.Description
			issueID = fmt.Sprintf("%d", issue.IID)
		}
	}

	if err != nil {
		if provider.IsAuthError(err) {
			pendingData := map[string]interface{}{
				"pending_action": "process_issue",
				"issue_url":      issueURL,
				"repo_url":       repoURL,
				"provider_name":  providerName,
			}
			if saveErr := storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_token_refresh", pendingData); saveErr != nil {
				log.Printf("[continueIssueProcessing] Failed to save pending action: %v", saveErr)
			}
			b.send(chatID, fmt.Sprintf(
				"❌ Authentication failed for %s. Your token may have expired or been revoked.\n\n"+
					"Use /connect to refresh your token for this repository.",
				providerName,
			))
			return
		}
		b.send(chatID, fmt.Sprintf("Failed to fetch issue: %v", err))
		return
	}
	if issueID == "" {
		b.send(chatID, "Failed to parse issue ID from fetched issue.")
		return
	}

	// Enrich issue body with embedded images from markdown and comments
	if body != "" {
		body = provider.EnrichIssueBody(providerName, issueURL, gitToken, body)
	}

	j := &storage.Job{
		ChatID:        chatID,
		IssueID:       issueID,
		IssueTitle:    title,
		IssueBody:     body,
		IssueURL:      issueURL,
		RepoURL:       repoURL,
		Provider:      providerName,
		GitToken:      gitToken,
		Agent:         b.Config.DefaultAgent,
		AgentModel:    b.Config.DefaultModel,
		DefaultBranch: defaultBranch,
		Images:        images,
	}

	jobID, err := storage.CreateJob(b.JobsDB, j)
	if err != nil {
		b.send(chatID, fmt.Sprintf("Failed to create job: %v", err))
		return
	}

	job.Run(b.ctx, jobID)
}

func (b *Bot) processMultiIssue(chatID int64, issueURL string, repos []map[string]interface{}, images string) {
	providerName := detectProvider(issueURL)

	// Fetch issue details from the first repo
	var title, body, issueID string
	var err error

	switch providerName {
	case "github":
		issue, e := provider.FetchGitHubIssue(issueURL, repos[0]["token"].(string))
		if e != nil {
			err = e
		} else {
			title = issue.Title
			body = issue.Body
			issueID = fmt.Sprintf("%d", issue.Number)
		}
	case "gitlab":
		issue, e := provider.FetchGitLabIssue(issueURL, repos[0]["token"].(string))
		if e != nil {
			err = e
		} else {
			title = issue.Title
			body = issue.Description
			issueID = fmt.Sprintf("%d", issue.IID)
		}
	}

	if err != nil {
		if provider.IsAuthError(err) {
			b.send(chatID, fmt.Sprintf(
				"❌ Authentication failed for %s. Your token may have expired.\n"+
					"Use /connect to refresh your token for this repository.",
				providerName,
			))
			return
		}
		b.send(chatID, fmt.Sprintf("Failed to fetch issue: %v", err))
		return
	}
	if issueID == "" {
		b.send(chatID, "Failed to parse issue ID from fetched issue.")
		return
	}

	// Enrich issue body with embedded images from comments
	if body != "" {
		body = provider.EnrichIssueBody(providerName, issueURL, repos[0]["token"].(string), body)
	}

	userCfg, _ := storage.GetUserConfig(b.JobsDB, chatID)
	agentName := b.Config.DefaultAgent
	agentModel := b.Config.DefaultModel
	if userCfg != nil {
		if userCfg.Agent != "" {
			agentName = userCfg.Agent
		}
		if userCfg.AgentModel != "" {
			agentModel = userCfg.AgentModel
		}
	}

	// Intelligent routing: override with category-based recommendation
	// when no explicit user preference is set.
	if userCfg == nil || userCfg.Agent == "" || userCfg.AgentModel == "" {
		recAgent, recModel, recPhaseModels := agent.SelectAgentAndModel(title, body, agentName, agentModel, nil)
		if userCfg == nil || userCfg.Agent == "" {
			agentName = recAgent
		}
		if userCfg == nil || userCfg.AgentModel == "" {
			agentModel = recModel
		}
		_ = recPhaseModels
	}

	groupID := fmt.Sprintf("group_%d_%s", chatID, issueID)

	// Compute shared issue workspace: {workspaceDir}/{provider}/{owner}/{repo}/{issueID}
	// All repos in a grouped issue live as subdirectories under this path.
	firstRepoURL := repos[0]["repo_url"].(string)
	firstRepoProvider := repos[0]["provider"].(string)
	firstParsed, _ := url.Parse(firstRepoURL)
	firstParts := strings.Split(strings.Trim(firstParsed.Path, "/"), "/")
	var issueWorkspace string
	if len(firstParts) >= 2 {
		issueWorkspace = filepath.Join(b.Config.WorkspaceDir, firstRepoProvider, firstParts[0], firstParts[1], issueID)
	} else {
		issueWorkspace = filepath.Join(b.Config.WorkspaceDir, firstRepoProvider, issueID)
	}

	// Create all jobs — each workspace is a subdirectory under the shared issue workspace
	jobIDs := make([]int64, 0, len(repos))
	for _, repo := range repos {
		rURL, _ := repo["repo_url"].(string)
		rProvider, _ := repo["provider"].(string)
		rToken, _ := repo["token"].(string)
		rBranch, _ := repo["default_branch"].(string)
		if rBranch == "" {
			rBranch = "main"
		}

		owner, rName, err := git.OwnerRepo(rURL)
		if err != nil {
			log.Printf("[processMultiIssue] Failed to parse repo URL %s: %v", rURL, err)
			continue
		}

		wsPath := filepath.Join(issueWorkspace, fmt.Sprintf("%s-%s", owner, rName))

		j := &storage.Job{
			ChatID:        chatID,
			IssueID:       issueID,
			IssueTitle:    title,
			IssueBody:     body,
			IssueURL:      issueURL,
			RepoURL:       rURL,
			Provider:      rProvider,
			GitToken:      rToken,
			Agent:         agentName,
			AgentModel:    agentModel,
			DefaultBranch: rBranch,
			Images:        images,
			GroupID:       groupID,
			Status:        "planning",
		}
		jobID, jerr := storage.CreateJob(b.JobsDB, j)
		if jerr != nil {
			log.Printf("[processMultiIssue] Failed to create job for %s: %v", rURL, jerr)
			continue
		}
		storage.SetJobWorkspace(b.JobsDB, jobID, wsPath)
		jobIDs = append(jobIDs, jobID)
	}

	if len(jobIDs) == 0 {
		b.send(chatID, "Failed to create any jobs.")
		return
	}

	b.send(chatID, "🔍 Cloning repositories...")

	// Clone each repo into its subdirectory under the shared issue workspace
	for _, repo := range repos {
		rURL, _ := repo["repo_url"].(string)
		rToken, _ := repo["token"].(string)
		rBranch, _ := repo["default_branch"].(string)
		owner, rName, err := git.OwnerRepo(rURL)
		if err != nil {
			log.Printf("[processMultiIssue] Failed to parse repo URL %s: %v", rURL, err)
			continue
		}

		clonePath := filepath.Join(issueWorkspace, fmt.Sprintf("%s-%s", owner, rName))
		os.MkdirAll(clonePath, 0755)
		if cloneErr := git.Clone(rURL, rToken, clonePath, rBranch); cloneErr != nil {
			log.Printf("[processMultiIssue] Failed to clone %s: %v", rURL, cloneErr)
		}
		job.ChmodWorkspace(clonePath)
	}

	storage.ResetConversation(b.JobsDB, chatID, "telegram")
	for _, jid := range jobIDs {
		storage.SetJobStatus(b.JobsDB, jid, "pending")
	}
	b.send(chatID, "✅ Starting implementation across repositories (profile pipeline)...")
	job.RunGrouped(b.ctx, groupID, jobIDs)
}

func (b *Bot) send(chatID int64, text string) {
	if _, err := b.API.Send(tgbotapi.NewMessage(chatID, text)); err != nil {
		log.Printf("send to %d: %v", chatID, err)
	}
}

// opencodeEnv returns DB-stored OpenCode provider env vars merged with
// providers configured on the host (e.g. NVIDIA, Google). DB-stored
// providers take precedence over host-detected ones.
func (b *Bot) opencodeEnv() map[string]string {
	opencodeEnv, err := storage.GetOpenCodeEnvVars(b.JobsDB)
	if err != nil {
		log.Printf("load opencode env vars: %v", err)
		opencodeEnv = nil
	}
	if opencodeEnv == nil {
		opencodeEnv = make(map[string]string)
	}
	for k, v := range agent.HostOpenCodeProviders() {
		if _, ok := opencodeEnv[k]; !ok {
			opencodeEnv[k] = v
		}
	}
	return opencodeEnv
}

// agentConfig builds an agent.Config for the given chat, combining the global
// API keys with the chat's saved OpenCode provider credentials. This is used
// when listing available models so that opencode models sees all configured
// providers (and thus all their models).
func (b *Bot) agentConfig(chatID int64) *agent.Config {
	return &agent.Config{
		APIKeys:           b.Config.APIKeys,
		TimeoutMins:       b.Config.AgentTimeoutMins,
		OpenCodeProviders: b.opencodeEnv(),
	}
}

// sendChunked splits body into ≤4000-char messages to stay within Telegram's limit.
func (b *Bot) sendChunked(chatID int64, header, body string) {
	const maxLen = 4000
	prefix := header + "\n\n"
	remaining := strings.TrimSpace(body)
	first := true
	for remaining != "" {
		avail := maxLen
		if first {
			avail -= len(prefix)
		}
		var chunk string
		if len(remaining) <= avail {
			chunk = remaining
			remaining = ""
		} else {
			cutAt := avail
			if idx := strings.LastIndex(remaining[:cutAt], "\n"); idx > 0 {
				cutAt = idx
			}
			chunk = remaining[:cutAt]
			remaining = strings.TrimSpace(remaining[cutAt:])
		}
		text := chunk
		if first {
			text = prefix + chunk
			first = false
		}
		b.send(chatID, text)
	}
}

func (b *Bot) startDeviceFlow(chatID int64, p string) {
	var (
		deviceCode      string
		userCode        string
		verificationURI string
		interval        int
		pollFn          func(clientID, clientSecret, deviceCode string) (string, error, int)
		clientID        string
		clientSecret    string
	)

	switch p {
	case "github":
		clientID = config.GitHubClientID
		clientSecret = config.GitHubClientSecret
		if clientID == "" {
			b.send(chatID, "GitHub OAuth App not configured. Rebuild with GitHub credentials.")
			return
		}
		dc, err := provider.StartGitHubDeviceFlow(clientID)
		if err != nil {
			log.Printf("github device flow: %v", err)
			b.send(chatID, "Failed to start GitHub authorization. Please try again.")
			return
		}
		deviceCode = dc.DeviceCode
		userCode = dc.UserCode
		verificationURI = dc.VerificationURI
		interval = dc.Interval
		if interval < 5 {
			interval = 5
		}
		pollFn = provider.PollGitHubToken
	case "gitlab":
		clientID = config.GitLabClientID
		clientSecret = config.GitLabClientSecret
		if clientID == "" {
			b.send(chatID, "GitLab OAuth App not configured. Rebuild with GitLab credentials.")
			return
		}
		dc, err := provider.StartGitLabDeviceFlow(clientID)
		if err != nil {
			log.Printf("gitlab device flow: %v", err)
			b.send(chatID, "Failed to start GitLab authorization. Please try again.")
			return
		}
		deviceCode = dc.DeviceCode
		userCode = dc.UserCode
		verificationURI = dc.VerificationURI
		interval = dc.Interval
		if interval < 5 {
			interval = 5
		}
		pollFn = provider.PollGitLabToken
	default:
		b.send(chatID, "Unknown provider.")
		return
	}

	msg := tgbotapi.NewMessage(chatID, fmt.Sprintf(
		"Open %s and enter the code:\n\n`%s`\n\nI'll notify you once you've authorized.",
		verificationURI, userCode,
	))
	// Native Telegram "copy to clipboard" button so the user doesn't have to
	// manually select the authorization code.
	msg.ReplyMarkup = map[string]interface{}{
		"inline_keyboard": [][]interface{}{
			{
				map[string]interface{}{
					"text":      "📋 Copier le code",
					"copy_text": map[string]interface{}{"text": userCode},
				},
			},
		},
	}
	// Derive a cancellable context so /cancel can stop the polling loop.
	flowCtx, flowCancel := context.WithCancel(b.ctx)
	b.setDeviceCancel(chatID, flowCancel)

	if _, err := b.API.Send(msg); err != nil {
		log.Printf("send device flow: %v", err)
	}

	go b.pollDeviceAuth(flowCtx, chatID, p, clientID, clientSecret, deviceCode, interval, pollFn)
}

// maxNetworkErrors is how many consecutive network failures are tolerated during
// OAuth polling before aborting. Transient outages are retried silently.
const maxNetworkErrors = 5

func (b *Bot) pollDeviceAuth(ctx context.Context, chatID int64, p, clientID, clientSecret, deviceCode string, intervalSec int, pollFn func(string, string, string) (string, error, int)) {
	log.Printf("[pollDeviceAuth] Starting poll for chatID=%d, provider=%s, interval=%ds", chatID, p, intervalSec)
	interval := intervalSec
	deadline := time.NewTimer(15 * time.Minute)
	defer deadline.Stop()
	// Clean up the registered cancel function when the flow ends for any reason.
	defer b.popDeviceCancel(chatID)

	pollCount := 0
	networkErrCount := 0
	for {
		select {
		case <-ctx.Done():
			log.Printf("[pollDeviceAuth] Authorization cancelled for chatID=%d", chatID)
			return
		case <-deadline.C:
			log.Printf("[pollDeviceAuth] Authorization timed out for chatID=%d", chatID)
			b.send(chatID, "Authorization timed out. Use /connect to try again.")
			return
		default:
			pollCount++
			log.Printf("[pollDeviceAuth] Poll attempt #%d for chatID=%d (interval=%ds)", pollCount, chatID, interval)
			token, err, newInterval := pollFn(clientID, clientSecret, deviceCode)

			if newInterval > 0 && newInterval != interval {
				log.Printf("[pollDeviceAuth] Updating interval from %ds to %ds", interval, newInterval)
				interval = newInterval
			}

			if err == nil {
				log.Printf("[pollDeviceAuth] Authorization successful for chatID=%d, storing token", chatID)
				// Check if there's a pending action waiting for token refresh
				conv, convErr := storage.GetConversation(b.JobsDB, chatID, "telegram")
				if convErr == nil && conv.State == "await_token_refresh" {
					// Update the connection token and retry the pending action
					b.retryAfterTokenRefresh(chatID, p, token)
					return
				}
				// No pending action — proceed with normal flow
				data := map[string]interface{}{"provider": p, "token": token}
				if err := storage.SetConversationState(b.JobsDB, chatID, "telegram", "await_repo", data); err != nil {
					log.Printf("[pollDeviceAuth] Failed to store state for chatID=%d: %v", chatID, err)
					b.send(chatID, "Internal error storing authorization. Use /connect to try again.")
					return
				}
				b.send(chatID, fmt.Sprintf("✅ %s authorized! Now send the repository URL (e.g. https://%s.com/owner/repo):", strings.Title(p), p))
				return
			}

			switch err {
			case provider.ErrAuthPending:
				networkErrCount = 0
				log.Printf("[pollDeviceAuth] Poll #%d: still pending", pollCount)
			case provider.ErrAuthExpired:
				log.Printf("[pollDeviceAuth] Poll #%d: expired for chatID=%d", pollCount, chatID)
				b.send(chatID, "Authorization code expired. Use /connect to try again.")
				return
			default:
				// Treat as transient network error — retry up to maxNetworkErrors times.
				networkErrCount++
				log.Printf("[pollDeviceAuth] Poll #%d network error (%d/%d) for chatID=%d: %v",
					pollCount, networkErrCount, maxNetworkErrors, chatID, err)
				if networkErrCount >= maxNetworkErrors {
					b.send(chatID, fmt.Sprintf("Authorization failed after %d network errors: %v\n\nUse /connect to try again.", maxNetworkErrors, err))
					return
				}
			}

			log.Printf("[pollDeviceAuth] Waiting %ds before next poll", interval)
			time.Sleep(time.Duration(interval) * time.Second)
		}
	}
}

func (b *Bot) retryAfterTokenRefresh(chatID int64, providerName, token string) {
	log.Printf("[retryAfterTokenRefresh] Handling pending action for chatID=%d", chatID)
	conv, err := storage.GetConversation(b.JobsDB, chatID, "telegram")
	if err != nil {
		log.Printf("[retryAfterTokenRefresh] Failed to get conversation: %v", err)
		b.send(chatID, "Internal error. Please try again.")
		return
	}

	pendingAction, _ := conv.Data["pending_action"].(string)
	savedProvider, _ := conv.Data["provider_name"].(string)
	if savedProvider != "" {
		providerName = savedProvider
	}

	doResumeJobs := true

	switch pendingAction {
	case "process_issue":
		issueURL, _ := conv.Data["issue_url"].(string)
		repoURL, _ := conv.Data["repo_url"].(string)
		images, _ := conv.Data["images"].(string)

		// Update the connection token
		existing, _ := storage.FindConnectionByRepo(b.JobsDB, chatID, repoURL)
		if existing != nil {
			if err := storage.UpdateConnectionToken(b.JobsDB, chatID, repoURL, token); err != nil {
				log.Printf("[retryAfterTokenRefresh] Failed to update token: %v", err)
			}
		}

		storage.ResetConversation(b.JobsDB, chatID, "telegram")
		b.send(chatID, "✅ Token refreshed! Continuing with your issue...")
		b.processIssueWithImages(chatID, issueURL, token, images)
		doResumeJobs = false

	case "create_issue":
		title, _ := conv.Data["title"].(string)
		body, _ := conv.Data["body"].(string)
		repoURL, _ := conv.Data["repo_url"].(string)
		images, _ := conv.Data["images"].(string)

		// Update the connection token
		existing, _ := storage.FindConnectionByRepo(b.JobsDB, chatID, repoURL)
		if existing != nil {
			if err := storage.UpdateConnectionToken(b.JobsDB, chatID, repoURL, token); err != nil {
				log.Printf("[retryAfterTokenRefresh] Failed to update token: %v", err)
			}
		}

		storage.ResetConversation(b.JobsDB, chatID, "telegram")

		fullBody := embedImages(body, images, providerName, token, repoURL)
		var issueURL string
		switch providerName {
		case "github":
			issueURL, err = provider.CreateGitHubIssue(repoURL, token, title, fullBody)
		case "gitlab":
			issueURL, err = provider.CreateGitLabIssue(repoURL, token, title, fullBody)
		}

		if err != nil {
			b.send(chatID, fmt.Sprintf("Failed to create issue: %v", err))
			storage.ResetConversation(b.JobsDB, chatID, "telegram")
			return
		}

		b.send(chatID, fmt.Sprintf("Issue created: %s\n\nProcessing it now...", issueURL))
		b.processIssueWithImages(chatID, issueURL, token, images)
		doResumeJobs = false

	case "resume_jobs":
		// Fall through to job resume logic below.

	default:
		if pendingAction != "" {
			log.Printf("[retryAfterTokenRefresh] Unknown pending action: %s", pendingAction)
			b.send(chatID, "Unknown pending action. Please try again.")
		}
	}

	// Resume any jobs awaiting token refresh for this chat and provider.
	if doResumeJobs {
		jobs, err := storage.FindJobsByStatus(b.JobsDB, "awaiting_token_refresh")
		if err != nil {
			log.Printf("[retryAfterTokenRefresh] List awaiting jobs: %v", err)
		} else {
			resumed := 0
			for _, j := range jobs {
				if j.ChatID != chatID || j.Provider != providerName {
					continue
				}
				// Sync the job's token from the (refreshed) connection.
				if conn, err := storage.FindConnectionByRepo(b.JobsDB, chatID, j.RepoURL); err == nil && conn != nil {
					if conn.GitToken != j.GitToken {
						j.GitToken = conn.GitToken
						if err := storage.UpdateJobToken(b.JobsDB, j.ID, conn.GitToken); err != nil {
							log.Printf("[retryAfterTokenRefresh] Failed to sync job %d token: %v", j.ID, err)
						}
					}
				}
				storage.SetJobStatus(b.JobsDB, j.ID, "pending")
				go job.Run(b.ctx, j.ID)
				resumed++
				b.send(chatID, fmt.Sprintf("🔄 Resuming job #%d after token refresh...", j.ID))
			}
			if resumed > 0 {
				b.send(chatID, fmt.Sprintf("✅ Resumed %d job(s) after token refresh.", resumed))
			}
		}
	}

	storage.ResetConversation(b.JobsDB, chatID, "telegram")
}

func isIssueURL(text string) bool {
	return githubIssueRegex.MatchString(text) || gitlabIssueRegex.MatchString(text)
}

func detectProvider(url string) string {
	if githubIssueRegex.MatchString(url) {
		return "github"
	}
	if gitlabIssueRegex.MatchString(url) {
		return "gitlab"
	}
	return ""
}

func extractRepoURL(issueURL string) string {
	for _, sep := range []string{"/-/issues/", "/-/work_items/", "/issues/"} {
		if idx := strings.Index(issueURL, sep); idx != -1 {
			return issueURL[:idx]
		}
	}
	return issueURL
}

func buildBranchList(allBranches []string, savedDefault string) []interface{} {
	seen := make(map[string]bool)
	result := make([]interface{}, 0, len(allBranches))
	if savedDefault != "" {
		result = append(result, savedDefault)
		seen[savedDefault] = true
	}
	for _, b := range allBranches {
		if !seen[b] {
			result = append(result, b)
			seen[b] = true
		}
	}
	return result
}

func (b *Bot) sendBranchKeyboard(chatID int64, text string, branches []interface{}) {
	maxBranches := 20
	if len(branches) > maxBranches {
		branches = branches[:maxBranches]
	}
	var rows [][]tgbotapi.InlineKeyboardButton
	for i, br := range branches {
		name, _ := br.(string)
		label := name
		if i == 0 {
			label = "✅ " + label
		}
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(label, fmt.Sprintf("bc:%d", i)),
		))
	}
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(rows...)
	b.API.Send(msg)
}

func (b *Bot) sendBranchSelectKeyboard(chatID int64, text string, branches []interface{}, repoIdx int) {
	maxBranches := 20
	if len(branches) > maxBranches {
		branches = branches[:maxBranches]
	}
	var rows [][]tgbotapi.InlineKeyboardButton
	for i, br := range branches {
		name, _ := br.(string)
		label := name
		if i == 0 {
			label = "✅ " + label
		}
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(label, fmt.Sprintf("bs:%d:%d", repoIdx, i)),
		))
	}
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(rows...)
	b.API.Send(msg)
}
