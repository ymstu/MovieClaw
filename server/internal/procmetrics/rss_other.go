//go:build !linux && !darwin

package procmetrics

import "errors"

func readProcessRSS() (uint64, error) {
	return 0, errors.New("process memory metrics are unsupported on this platform")
}
