package file

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestYAMLWriter(t *testing.T) {
	var nilWriter *YAMLWriter
	_, err := nilWriter.Write(map[string]string{"k": "v"})
	require.ErrorIs(t, err, errNilYAMLWriter)
	require.NoError(t, nilWriter.Close())

	zeroWriter := &YAMLWriter{}
	_, err = zeroWriter.Write(map[string]string{"k": "v"})
	require.ErrorIs(t, err, errNilYAMLWriter)
	require.NoError(t, zeroWriter.Close())

	path := filepath.Join(t.TempDir(), "snapshot.yaml")
	w, err := NewYAMLWriter(path)
	require.NoError(t, err)

	n, err := w.Write(map[string]string{"kind": "Pod"})
	require.NoError(t, err)
	require.Greater(t, n, 0)
	require.NoError(t, w.Close())

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(content), "kind: Pod\n---\n")
}

func TestGenerateUniqueFileNameForSnapshot(t *testing.T) {
	_, err := GenerateUniqueFileNameForSnapshot("")
	require.Error(t, err)

	_, err = GenerateUniqueFileNameForSnapshot(".")
	require.Error(t, err)

	dir := t.TempDir()
	t.Chdir(dir)

	first, err := GenerateUniqueFileNameForSnapshot("yaml")
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(first, "-00.yaml"))

	require.NoError(t, os.WriteFile(first, []byte("x"), 0o600))

	second, err := GenerateUniqueFileNameForSnapshot(".yaml")
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(second, "-01.yaml"))
}
