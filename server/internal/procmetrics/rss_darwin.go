//go:build darwin

package procmetrics

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

func readProcessRSS() (uint64, error) {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return 0, err
	}
	kb, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse ps rss: %w", err)
	}
	return kb * 1024, nil
}
