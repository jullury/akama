package cmd

import (
	"fmt"
	"os"
	"time"

	"github.com/jullury/akama/internal/config"
	"github.com/jullury/akama/internal/daemon"
	"github.com/spf13/cobra"
)

var startCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the daemon in the background",
	Run:   runStart,
}

func init() {
	startCmd.Flags().Bool("daemon", false, "run the daemon in the foreground (used internally)")
	rootCmd.AddCommand(startCmd)
}

func runStart(cmd *cobra.Command, args []string) {
	isDaemon, _ := cmd.Flags().GetBool("daemon")
	if isDaemon {
		daemon.Run(cfgPath)
		return
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Load config: %v\n", err)
		os.Exit(1)
	}

	if daemon.IsRunning(cfg.PIDPath) {
		fmt.Println("akama daemon is already running")
		return
	}

	pid, err := daemon.ForkDaemon()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Start daemon: %v\n", err)
		os.Exit(1)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if daemon.IsRunning(cfg.PIDPath) {
			fmt.Printf("akama daemon started (pid %d)\n", pid)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, "akama daemon did not start in time — check logs")
	os.Exit(1)
}
