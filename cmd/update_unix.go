//go:build !windows

package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// startDetachedDaemon forks `path start --daemon` as a detached session-leader
// process (mirroring daemon.ForkDaemon) but starting from `path` instead of
// os.Args[0], so a binary installed to a fallback location can still run.
func startDetachedDaemon(path string) error {
	cmd := exec.Command(path, "start", "--daemon")
	cmd.Env = os.Environ()
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start daemon: %w", err)
	}
	return nil
}
