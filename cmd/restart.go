package cmd

import (
	"fmt"
	"os"
	"time"

	"github.com/jullury/akama/internal/config"
	"github.com/jullury/akama/internal/daemon"
	"github.com/spf13/cobra"
)

var restartCmd = &cobra.Command{
	Use:   "restart",
	Short: "Restart the daemon (stop if running, then start)",
	Run:   runRestart,
}

func init() {
	rootCmd.AddCommand(restartCmd)
}

func runRestart(cmd *cobra.Command, args []string) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Load config: %v\n", err)
		os.Exit(1)
	}

	if running := daemon.IsRunning(cfg.PIDPath); running {
		fmt.Println("Stopping akama daemon...")
		if err := daemon.StopDaemon(cfg.PIDPath); err != nil {
			fmt.Fprintf(os.Stderr, "Stop daemon: %v\n", err)
			os.Exit(1)
		}
		// Wait for the process to actually exit.
		deadline := time.Now().Add(35 * time.Second)
		for time.Now().Before(deadline) {
			if !daemon.IsRunning(cfg.PIDPath) {
				break
			}
			time.Sleep(300 * time.Millisecond)
		}
		if daemon.IsRunning(cfg.PIDPath) {
			fmt.Fprintln(os.Stderr, "timed out waiting for daemon to exit")
			os.Exit(1)
		}
		fmt.Println("akama daemon stopped")
	} else {
		fmt.Println("akama daemon is not running")
	}

	pid, err := daemon.ForkDaemon()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Start daemon: %v\n", err)
		os.Exit(1)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if daemon.IsRunning(cfg.PIDPath) {
			fmt.Printf("akama daemon restarted (pid %d)\n", pid)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, "akama daemon did not start in time — check logs")
	os.Exit(1)
}
