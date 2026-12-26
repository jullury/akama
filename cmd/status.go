package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jullury/akama/internal/config"
	"github.com/jullury/akama/internal/daemon"
	"github.com/jullury/akama/internal/storage"
	"github.com/spf13/cobra"
)

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show daemon and job status",
	Run:   runStatus,
}

func init() {
	rootCmd.AddCommand(statusCmd)
}

func runStatus(cmd *cobra.Command, args []string) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Load config: %v\n", err)
		os.Exit(1)
	}

	running := daemon.IsRunning(cfg.PIDPath)
	fmt.Printf("daemon:    %s\n", boolStr(running))

	dbPath := expandPath(cfg.DBPath)
	db, err := storage.OpenNoMigrate(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Open DB: %v\n", err)
		return
	}
	defer db.Close()

	count, err := storage.CountActiveJobs(db)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Count jobs: %v\n", err)
		return
	}
	fmt.Printf("active jobs: %d\n", count)
	if !running {
		fmt.Println("daemon is not running")
	}
}

func boolStr(b bool) string {
	if b {
		return "running"
	}
	return "stopped"
}

func expandPath(p string) string {
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		if home != "" {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
