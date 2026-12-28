package daemon

import (
	"context"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jullury/akama/internal/agent"
	"github.com/jullury/akama/internal/bot"
	"github.com/jullury/akama/internal/config"
	"github.com/jullury/akama/internal/crypto"
	"github.com/jullury/akama/internal/job"
	"github.com/jullury/akama/internal/knowledge"
	"github.com/jullury/akama/internal/logger"
	"github.com/jullury/akama/internal/metrics"
	"github.com/jullury/akama/internal/storage"
)

// Run starts the Telegram bot daemon and blocks until it is shut down.
// cfgPath is the path to the akama config file.
func Run(cfgPath string) {
	home, _ := os.UserHomeDir()

	// Redirect log output to a file immediately so that crashes before the
	// rotating logger is ready are not silently swallowed into /dev/null.
	earlyLogDir := filepath.Join(home, ".akama", "logs")
	os.MkdirAll(earlyLogDir, 0755)
	if f, err := os.OpenFile(
		filepath.Join(earlyLogDir, "akama-startup.log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644,
	); err == nil {
		log.SetOutput(f)
		defer f.Close()
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalf("Load config: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		log.Fatalf("Invalid config: %v", err)
	}

	// Fail fast with an actionable message if the workspace directory is missing
	// or not writable, instead of surfacing a confusing "permission denied"
	// deep inside a clone later.
	if cfg.WorkspaceDir != "" {
		if err := os.MkdirAll(cfg.WorkspaceDir, 0755); err != nil {
			log.Fatalf("Workspace dir %s is not writable: %v (check ownership/permissions)", cfg.WorkspaceDir, err)
		}
		tmp, err := os.CreateTemp(cfg.WorkspaceDir, ".akama-writecheck-*")
		if err != nil {
			log.Fatalf("Workspace dir %s is not writable: %v (check ownership/permissions)", cfg.WorkspaceDir, err)
		}
		tmp.Close()
		os.Remove(tmp.Name())
	}

	// Environment variables override config when present.
	if v := os.Getenv("OLLAMA_URL"); v != "" {
		cfg.OllamaURL = v
	}

	lw, err := logger.NewRotatingWriter(logger.Config{
		LogPath: cfg.LogPath,
	})
	if err != nil {
		log.Fatalf("Create logger: %v", err)
	}
	defer lw.Close()
	if os.Getpid() == 1 {
		log.SetOutput(io.MultiWriter(os.Stdout, lw))
	} else {
		log.SetOutput(lw)
	}

	pidPath := cfg.PIDPath
	if strings.HasPrefix(pidPath, "~/") {
		pidPath = filepath.Join(home, pidPath[2:])
	}
	// When running as PID 1 (inside a container) Docker manages the lifecycle,
	// so skip the host-side PID file guard entirely.
	if os.Getpid() == 1 {
		os.Remove(pidPath)
	} else {
		if IsRunning(pidPath) {
			log.Fatalf("Another akama daemon is already running; run 'akama stop' first")
		}
		if err := WritePID(pidPath, os.Getpid()); err != nil {
			log.Fatalf("Write PID: %v", err)
		}
		defer RemovePID(pidPath)
	}

	dbPath := cfg.DBPath
	if strings.HasPrefix(dbPath, "~/") {
		h, _ := os.UserHomeDir()
		dbPath = filepath.Join(h, dbPath[2:])
	}
	db, err := storage.Open(dbPath)
	if err != nil {
		log.Fatalf("Open DB: %v", err)
	}
	defer db.Close()

	if err := storage.RecoverInterruptedJobs(db); err != nil {
		log.Printf("recover interrupted jobs: %v", err)
	}

	keyPath := filepath.Join(home, ".akama", "keyfile")
	encKey, err := crypto.LoadOrCreateKey(keyPath)
	if err != nil {
		log.Fatalf("Load encryption key: %v", err)
	}
	storage.SetEncryptionKey(encKey)
	if err := storage.MigrateTokenEncryption(db); err != nil {
		log.Printf("migrate token encryption: %v", err)
	}

	if cfg.AdminUserID != 0 {
		if err := storage.AddAuthorizedUser(db, cfg.AdminUserID, "admin", cfg.AdminUserID); err != nil {
			log.Printf("add admin user: %v", err)
		}
	}

	b, err := bot.New(cfg.TelegramToken)
	if err != nil {
		log.Fatalf("Create bot: %v", err)
	}
	b.JobsDB = db
	b.Config = cfg

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigChan
		log.Println("Received shutdown signal")
		cancel()
	}()

	opencodeEnv, _ := storage.GetOpenCodeEnvVars(db)
	// Merge in providers configured on the host (e.g. NVIDIA, Google) so
	// agents use the host's OpenCode configuration without requiring the
	// user to re-enter API keys through Telegram. DB-stored providers take
	// precedence over host-detected ones.
	hostEnv := agent.HostOpenCodeProviders()
	for k, v := range hostEnv {
		if _, ok := opencodeEnv[k]; !ok {
			opencodeEnv[k] = v
		}
	}
	agentCfg := &agent.Config{
		APIKeys:           cfg.APIKeys,
		TimeoutMins:       cfg.AgentTimeoutMins,
		WorkspaceBaseDir:  cfg.WorkspaceDir,
		OpenCodeProviders: opencodeEnv,
		AutoConfirmPlan:        cfg.AutoConfirmPlan,
		AutoResolveQuestions:   cfg.AutoResolveQuestions,
		QAMaxFixIterations:     cfg.QAMaxFixIterations,
		JobTimeoutMins:         cfg.JobTimeoutMins,
		PhaseModels:            cfg.PhaseModels,
	}
	job.InitScheduler(db, b.API, agentCfg, cfg.WorkspaceDir, cfg.MaxConcurrentJobs, cfg.QuietHoursStart, cfg.QuietHoursEnd, cfg.OllamaURL)
	job.StartLabelPoller(ctx, db, b.API, agentCfg, cfg)
	job.StartReviewPoller(ctx, db, b.API, agentCfg, cfg)

	// Pull the Ollama embedding model in the background so it's ready
	// when the first job needs knowledge retrieval.
	go knowledge.EnsureModel(ctx, cfg.OllamaURL, knowledge.EmbeddingModel)

	go func() {
		job.CleanOldWorkspaces(cfg.WorkspaceDir, cfg.MaxWorkspaceAgeDays)
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				job.CleanOldWorkspaces(cfg.WorkspaceDir, cfg.MaxWorkspaceAgeDays)
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				log.Printf("[metrics] %s", metrics.Summary())
			case <-ctx.Done():
				return
			}
		}
	}()
	b.RunCtx(ctx)

	log.Println("Waiting for in-flight jobs (30s timeout)...")
	job.WaitForJobs(30)

	log.Println("Daemon stopped cleanly")
}
