package main

import (
	"os"
	"path/filepath"

	"github.com/jullury/akama/internal/daemon"
)

func main() {
	home, _ := os.UserHomeDir()
	cfgPath := filepath.Join(home, ".akama", "config.yaml")
	daemon.Run(cfgPath)
}
