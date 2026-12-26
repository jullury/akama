package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jullury/akama/internal/config"
	"github.com/jullury/akama/internal/daemon"
	"github.com/spf13/cobra"
)

var updateCmd = &cobra.Command{
	Use:   "update",
	Short: "Check for newer version and update the binary",
	Run:   runUpdate,
}

func init() {
	rootCmd.AddCommand(updateCmd)
}

type githubRelease struct {
	TagName string `json:"tag_name"`
}

func runUpdate(cmd *cobra.Command, args []string) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Load config: %v\n", err)
		os.Exit(1)
	}

	currentVersion := config.Version
	if currentVersion == "dev" {
		fmt.Println("Running dev build, cannot check for updates")
		return
	}

	fmt.Printf("Current version: %s\n", currentVersion)
	fmt.Print("Checking for updates...")

	latest, err := getLatestVersion()
	if err != nil {
		fmt.Fprintf(os.Stderr, "\nFailed to check latest version: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf(" %s\n", latest)

	if !isNewerVersionStr(latest, currentVersion) {
		fmt.Println("Already running the latest version")
		return
	}

	fmt.Printf("New version available: %s\n", latest)

	exePath, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "get executable path: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("Downloading and installing...")
	finalPath, err := downloadUpdate(exePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Update failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("Update installed successfully")

	if finalPath != exePath {
		fmt.Printf("Note: %s is not writable without elevation.\n", filepath.Dir(exePath))
		fmt.Printf("Updated binary installed to: %s\n", finalPath)
		fmt.Printf("Run it directly or add %s to your PATH.\n", filepath.Dir(finalPath))
	}

	pid, _ := daemon.ReadPID(cfg.PIDPath)
	if daemon.IsProcessAlive(pid) {
		fmt.Printf("Stopping daemon (pid %d)...\n", pid)
		proc, _ := os.FindProcess(pid)
		if err := proc.Signal(syscall.SIGTERM); err != nil {
			fmt.Fprintf(os.Stderr, "Send SIGTERM: %v\n", err)
		} else {
			deadline := time.After(35 * time.Second)
		wait:
			for {
				select {
				case <-deadline:
					fmt.Fprintln(os.Stderr, "timed out waiting for daemon to exit")
					break wait
				case <-time.After(300 * time.Millisecond):
					if !daemon.IsProcessAlive(pid) {
						fmt.Println("Daemon stopped")
						break wait
					}
				}
			}
		}
	}

	fmt.Println("Starting daemon...")
	var forkErr error
	if finalPath == exePath {
		_, forkErr = daemon.ForkDaemon()
	} else {
		forkErr = startDetachedDaemon(finalPath)
	}
	if forkErr != nil {
		fmt.Fprintf(os.Stderr, "Start daemon: %v\n", forkErr)
		os.Exit(1)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if daemon.IsRunning(cfg.PIDPath) {
			pid, _ := daemon.ReadPID(cfg.PIDPath)
			fmt.Printf("akama daemon started (pid %d)\n", pid)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, "akama daemon did not start in time — check logs with `akama logs`")
	os.Exit(1)
}

func getLatestVersion() (string, error) {
	resp, err := http.Get("https://api.github.com/repos/jullury/akama/releases/latest")
	if err != nil {
		return "", fmt.Errorf("fetch release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status: %d", resp.StatusCode)
	}

	var release githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}

	return strings.TrimPrefix(release.TagName, "v"), nil
}

func isNewerVersionStr(latest, current string) bool {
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

func downloadUpdate(exePath string) (string, error) {
	goos := runtime.GOOS
	arch := runtime.GOARCH

	asset := fmt.Sprintf("akama-%s-%s", goos, arch)
	url := fmt.Sprintf("https://github.com/jullury/akama/releases/latest/download/%s", asset)

	resp, err := http.Get(url)
	if err != nil {
		return "", fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download failed: %d", resp.StatusCode)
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
		// Writable in place: replace the running binary directly.
		if err := os.Rename(tmpPath, exePath); err != nil {
			if mvErr := exec.Command("mv", tmpPath, exePath).Run(); mvErr != nil {
				return "", fmt.Errorf("replace binary: %w", err)
			}
		}
		return exePath, nil
	}

	// Not writable without elevation (e.g. /usr/local/bin owned by root). Fall
	// back to a user-writable directory so updating never requires sudo or
	// admin privileges. Works on Linux, macOS and Windows.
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
// requiring sudo or admin privileges:
//   - Windows: %LOCALAPPDATA%\akama
//   - Linux/macOS: ~/.local/bin
func userBinDir() string {
	if runtime.GOOS == "windows" {
		if v := os.Getenv("LOCALAPPDATA"); v != "" {
			return filepath.Join(v, "akama")
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "bin")
	}
	return ""
}

// startDetachedDaemon forks `path start --daemon` as a detached session-leader
// process (mirroring daemon.ForkDaemon) but starting from `path` instead of
// os.Args[0], so a binary installed to a fallback location can still run.
func startDetachedDaemon(path string) error {
	cmd := exec.Command(path, "start", "--daemon")
	cmd.Env = os.Environ()
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if runtime.GOOS != "windows" {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start daemon: %w", err)
	}
	return nil
}

func checkWriteAccess(dir string) error {
	testFile := filepath.Join(dir, ".write-test")
	if err := os.WriteFile(testFile, []byte("test"), 0644); err != nil {
		return err
	}
	os.Remove(testFile)
	return nil
}
