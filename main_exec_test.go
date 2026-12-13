package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runAsMeshSyncEnv makes the test binary act as the meshsync executable, so
// these tests exercise main(), os.Exit and the real process stdout/stderr.
const runAsMeshSyncEnv = "MESHSYNC_TEST_RUN_AS_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runAsMeshSyncEnv) == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

type processResult struct {
	exitCode int
	stdout   string
	stderr   string
}

// runProcess runs binary with args in an empty working directory and HOME,
// with no reachable cluster or broker. It fails the test if the process
// leaves any file in either directory.
func runProcess(t *testing.T, binary string, extraEnv []string, args ...string) processResult {
	t.Helper()

	workDir, homeDir := t.TempDir(), t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(),
		"HOME="+homeDir,
		"KUBECONFIG="+filepath.Join(homeDir, "missing-kubeconfig"),
		// Empty values disable client-go's in-cluster config fallback.
		"KUBERNETES_SERVICE_HOST=",
		"KUBERNETES_SERVICE_PORT=",
		"BROKER_URL=nats://127.0.0.1:1",
		"DEBUG=false",
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	result := processResult{}
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("running %s %q: %v", binary, args, err)
		}
		result.exitCode = exitErr.ExitCode()
	}
	if ctx.Err() != nil {
		t.Fatalf("%s %q did not exit within the timeout", binary, args)
	}
	result.stdout, result.stderr = stdout.String(), stderr.String()

	for _, dir := range []string{workDir, homeDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("reading %s: %v", dir, err)
		}
		if len(entries) != 0 {
			t.Errorf("%q wrote %d entries to %s, want none", args, len(entries), dir)
		}
	}
	return result
}

func runMeshSyncMain(t *testing.T, args ...string) processResult {
	t.Helper()
	return runProcess(t, os.Args[0], []string{runAsMeshSyncEnv + "=1"}, args...)
}

func TestExecutableVersion(t *testing.T) {
	for _, flagArg := range []string{versionFlag, "-version"} {
		t.Run(flagArg, func(t *testing.T) {
			got := runMeshSyncMain(t, flagArg)
			// The test binary carries the "Not Set" defaults. Startup steps that
			// log or fail (health server, Kubernetes client) would change this
			// output; silent ones, like logger setup, are covered by the unit
			// tests' start stub.
			want := processResult{stdout: "meshsync version=unknown commit=unknown\n"}
			if got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestExecutableFlagErrorsAndHelp(t *testing.T) {
	tests := []struct {
		args       []string
		wantCode   int
		wantStderr string
	}{
		// Meshery Operator's liveness probe runs `meshsync -h` and needs exit 0.
		{args: []string{"-h"}, wantCode: 0, wantStderr: "  -version\n"},
		{args: []string{versionFlag, unknownFlag}, wantCode: 2, wantStderr: unknownFlagError},
		{args: []string{unknownFlag, versionFlag}, wantCode: 2, wantStderr: unknownFlagError},
		{args: []string{versionFlag, positionalArg}, wantCode: 2, wantStderr: positionalError},
		{args: []string{positionalArg, versionFlag}, wantCode: 2, wantStderr: "unexpected argument(s): extra --version\n"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			got := runMeshSyncMain(t, tt.args...)
			if got.exitCode != tt.wantCode || got.stdout != "" {
				t.Fatalf("exit %d, stdout %q; want exit %d and no stdout", got.exitCode, got.stdout, tt.wantCode)
			}
			if !strings.Contains(got.stderr, tt.wantStderr) {
				t.Fatalf("stderr %q does not contain %q", got.stderr, tt.wantStderr)
			}
		})
	}
}

// TestExecutableWithoutVersionStartsMeshSync shows the process harness can
// tell the paths apart: without the flag, MeshSync starts and fails on the
// missing kubeconfig.
func TestExecutableWithoutVersionStartsMeshSync(t *testing.T) {
	got := runMeshSyncMain(t, "--version=false")
	if got.exitCode == 0 || strings.Contains(got.stdout, "meshsync version=") {
		t.Fatalf("exit %d, stdout %q; want a startup failure and no version line", got.exitCode, got.stdout)
	}
	if !strings.Contains(got.stdout+got.stderr, "kubernetes config") {
		t.Fatalf("did not reach Kubernetes setup:\nstdout %q\nstderr %q", got.stdout, got.stderr)
	}
}

// TestBuiltBinaryVersionLdflags builds meshsync with the Dockerfile's -X
// ldflags, so it fails if version or commitsha stop accepting -X values.
func TestBuiltBinaryVersionLdflags(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the meshsync binary; skipped with -short")
	}
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not found")
	}

	tests := []struct {
		name, version, commit, want string
	}{
		{"both embedded", testVersion, testCommit, "meshsync version=v1.0.4 commit=1a2b3c4d\n"},
		{"empty commit build arg", testVersion, "", "meshsync version=v1.0.4 commit=unknown\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binary := filepath.Join(t.TempDir(), "meshsync")
			build := exec.Command(goTool, "build",
				"-ldflags", "-X main.version="+tt.version+" -X main.commitsha="+tt.commit,
				"-o", binary, ".")
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("go build: %v\n%s", err, out)
			}
			got := runProcess(t, binary, nil, versionFlag)
			if want := (processResult{stdout: tt.want}); got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}
