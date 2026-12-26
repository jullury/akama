//go:build windows

package cmd

import (
	"fmt"
	"os"
	"os/exec"
)

// startDetachedDaemon forks `path start --daemon` as a detached process,
// mirroring daemon.ForkDaemon but starting from `path` instead of os.Args[0].
func startDetachedDaemon(path string) error {
	cmd := exec.Command(path, "start", "--daemon")
	cmd.Env = os.Environ()
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start daemon: %w", err)
	}
	return nil
}
