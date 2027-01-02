package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDefaultConfigReportersAreVisible runs the real reporters: other tests
// replace them, so a config logger that drops everything would go unnoticed.
func TestDefaultConfigReportersAreVisible(t *testing.T) {
	cases := []struct {
		name   string
		report func()
		want   string
	}{
		{"invalid tier-config", func() { defaultReportTierConfigError(ErrInvalidDiscoveryDepth("bad depth")) }, "bad depth"},
		{"malformed whitelist entry", func() { defaultReportInvalidWhitelistEntry("nonsense") }, "nonsense"},
		{"ignored depth entry", func() { defaultReportIgnoredDepthEntry(testSecretsPipeline, "not whitelisted") }, "not whitelisted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Contains(t, captureOutput(t, tc.report), tc.want)
		})
	}
}

// captureOutput returns what run writes to stdout and stderr.
func captureOutput(t *testing.T, run func()) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "output")
	file, err := os.Create(path)
	require.NoError(t, err)
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = file, file
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()
	run()
	require.NoError(t, file.Close())
	written, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(written)
}
