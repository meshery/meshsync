package config

import (
	"time"
)

const MinimumReconcileInterval = 5 * time.Minute

func ParseReconcileInterval(value string) (time.Duration, error) {
	interval, err := time.ParseDuration(value)
	if err != nil {
		return 0, ErrReconcileInterval(value)
	}
	if interval < 0 || (interval > 0 && interval < MinimumReconcileInterval) {
		return 0, ErrReconcileInterval(value)
	}
	return interval, nil
}
