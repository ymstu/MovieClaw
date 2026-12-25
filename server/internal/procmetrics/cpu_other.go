//go:build !unix

package procmetrics

import (
	"errors"
	"time"
)

func readProcessCPU() (time.Duration, error) {
	return 0, errors.New("process CPU metrics are unsupported on this platform")
}
