package cmd

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jullury/akama/internal/config"
	"github.com/spf13/cobra"
)

var logsFollow bool
var logsAll bool
var logsTail string

var logsCmd = &cobra.Command{
	Use:   "logs",
	Short: "Show daemon log files",
	Run:   runLogs,
}

func init() {
	logsCmd.Flags().BoolVarP(&logsFollow, "follow", "f", false, "Follow log output (tail mode)")
	logsCmd.Flags().BoolVarP(&logsAll, "all", "a", false, "Show all log files, including gzip archives")
	logsCmd.Flags().StringVar(&logsTail, "tail", "100", "Number of lines to show from the end (default 100, use 'all' for everything)")
	rootCmd.AddCommand(logsCmd)
}

func runLogs(cmd *cobra.Command, args []string) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Load config: %v\n", err)
		os.Exit(1)
	}

	logDir := filepath.Join(filepath.Dir(expandPath(cfg.LogPath)), "logs")
	if _, err := os.Stat(logDir); os.IsNotExist(err) {
		fmt.Println("No log files found.")
		return
	}

	today := time.Now().Format("2006-01-02")
	base := filepath.Base(cfg.LogPath)
	ext := filepath.Ext(base)
	name := base[:len(base)-len(ext)]
	todayLog := filepath.Join(logDir, fmt.Sprintf("%s-%s%s", name, today, ext))

	if logsAll {
		// Print all log files (newest first), then optionally follow today's.
		printAllLogs(logDir, name, ext, logsFollow, todayLog)
		return
	}

	if logsFollow {
		followFile(todayLog)
		return
	}

	showTail(todayLog, logsTail)
}

func showTail(path, tail string) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Println("No log file found for today. Run `akama start` to generate logs.")
		} else {
			fmt.Fprintf(os.Stderr, "Open log: %v\n", err)
		}
		return
	}
	defer f.Close()

	lines := readLastLines(f, tail)
	for _, l := range lines {
		fmt.Println(l)
	}
}

func followFile(path string) {
	f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Open log: %v\n", err)
		os.Exit(1)
	}
	defer f.Close()

	// Start at the end of the file.
	f.Seek(0, io.SeekEnd)

	reader := bufio.NewReader(f)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		fmt.Print(strings.TrimRight(line, "\n"))
		fmt.Println()
	}
}

func printAllLogs(logDir, name, ext string, follow bool, todayLog string) {
	entries, err := os.ReadDir(logDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Read log dir: %v\n", err)
		return
	}

	// Collect log files sorted by name (date) ascending.
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if strings.HasPrefix(n, name+"-") && strings.HasSuffix(n, ext) {
			files = append(files, filepath.Join(logDir, n))
		}
	}
	if len(files) == 0 {
		fmt.Println("No log files found.")
		return
	}

	for _, fpath := range files {
		fmt.Printf("=== %s ===\n", filepath.Base(fpath))
		f, err := os.Open(fpath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Open %s: %v\n", fpath, err)
			continue
		}
		if _, err := io.Copy(os.Stdout, f); err != nil {
			fmt.Fprintf(os.Stderr, "Read %s: %v\n", fpath, err)
		}
		f.Close()
		fmt.Println()
	}

	if follow {
		followFile(todayLog)
	}
}

// readLastLines returns the last N lines from r. If n == "all", all lines.
func readLastLines(r io.Reader, n string) []string {
	scanner := bufio.NewScanner(r)
	var lines []string
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	if n == "all" {
		return lines
	}
	// parse tail count
	count := 100
	if parsed, err := parseTail(n); err == nil && parsed > 0 {
		count = parsed
	}
	if count >= len(lines) {
		return lines
	}
	return lines[len(lines)-count:]
}

func parseTail(s string) (int, error) {
	var v int
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("invalid tail value")
		}
		v = v*10 + int(c-'0')
	}
	return v, nil
}
