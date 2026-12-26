package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/jullury/akama/internal/config"
	"github.com/jullury/akama/internal/daemon"
	"github.com/spf13/cobra"
)

var uninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "Uninstall akama, removing config, data, workspaces and the binary",
	Run:   runUninstall,
}

func init() {
	rootCmd.AddCommand(uninstallCmd)
}

func runUninstall(cmd *cobra.Command, args []string) {
	// Load config (if present) to discover paths. A missing config is not fatal.
	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not load config: %v\n", err)
		cfg = config.DefaultConfig()
	}

	// Always stop the daemon first if it's running.
	if pid, _ := daemon.ReadPID(cfg.PIDPath); daemon.IsProcessAlive(pid) {
		fmt.Printf("Stopping daemon (pid %d)...\n", pid)
		if err := daemon.StopDaemon(cfg.PIDPath); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not stop daemon cleanly: %v\n", err)
		}
		fmt.Println("Daemon stopped")
	}

	fmt.Println("This will remove:")
	fmt.Printf("  - config:    %s\n", cfgPath)
	fmt.Printf("  - database:  %s\n", cfg.DBPath)
	fmt.Printf("  - log:       %s\n", cfg.LogPath)
	fmt.Printf("  - pid file:  %s\n", cfg.PIDPath)
	fmt.Printf("  - workspaces: %s\n", cfg.WorkspaceDir)
	fmt.Printf("  - binary:    %s\n", exePath())

	fmt.Print("Proceed? (y/N): ")
	var resp string
	fmt.Scanln(&resp)
	if strings.ToLower(strings.TrimSpace(resp)) != "y" {
		fmt.Println("Aborted.")
		return
	}

	// Remove config, database, log and pid files (ignore missing files).
	removeFile(cfgPath)
	removeFile(cfg.DBPath)
	removeFile(cfg.LogPath)
	removeFile(cfg.PIDPath)

	// Remove the whole workspaces directory.
	if err := os.RemoveAll(cfg.WorkspaceDir); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not remove workspaces: %v\n", err)
	} else {
		fmt.Printf("Removed workspaces: %s\n", cfg.WorkspaceDir)
	}

	// Remove the akama binary itself.
	bin := exePath()
	if err := os.Remove(bin); err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "Warning: could not remove binary %s: %v\n", bin, err)
		}
	} else {
		fmt.Printf("Removed binary: %s\n", bin)
	}

	fmt.Println("akama uninstalled.")
}

func removeFile(path string) {
	if err := os.Remove(path); err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "Warning: could not remove %s: %v\n", path, err)
		}
		return
	}
	fmt.Printf("Removed: %s\n", path)
}

// exePath returns the path of the currently running akama binary.
func exePath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return exe
}
