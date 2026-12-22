package meshsync

import (
	"os"
	"testing"
	"time"

	"github.com/meshery/meshsync/internal/config"
)

func TestResolveReconcileIntervalPrecedence(t *testing.T) {
	previous, hadPrevious := os.LookupEnv(config.EnvReconcileInterval)
	if err := os.Unsetenv(config.EnvReconcileInterval); err != nil {
		t.Fatalf("unset reconciliation interval environment variable: %v", err)
	}
	t.Cleanup(func() {
		if hadPrevious {
			_ = os.Setenv(config.EnvReconcileInterval, previous)
		} else {
			_ = os.Unsetenv(config.EnvReconcileInterval)
		}
	})

	options := DefautOptions
	if options.ReconcileInterval != 0 || options.reconcileIntervalSet {
		t.Fatalf("default reconciliation options = (%s, set=%v), want (0, false)",
			options.ReconcileInterval, options.reconcileIntervalSet)
	}
	if got, err := resolveReconcileInterval(options); err != nil || got != 0 {
		t.Fatalf("unset interval resolved to (%s, %v), want (0, nil)", got, err)
	}

	t.Setenv(config.EnvReconcileInterval, "10m")
	if got, err := resolveReconcileInterval(options); err != nil || got != 10*time.Minute {
		t.Fatalf("environment interval resolved to (%s, %v), want (10m, nil)", got, err)
	}

	WithReconcileInterval(5 * time.Minute)(&options)
	if got, err := resolveReconcileInterval(options); err != nil || got != 5*time.Minute {
		t.Fatalf("explicit interval resolved to (%s, %v), want (5m, nil)", got, err)
	}

	WithReconcileInterval(0)(&options)
	if got, err := resolveReconcileInterval(options); err != nil || got != 0 {
		t.Fatalf("explicit zero resolved to (%s, %v), want (0, nil)", got, err)
	}
}
