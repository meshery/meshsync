package main

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/meshery/meshsync/internal/config"
	libmeshsync "github.com/meshery/meshsync/pkg/lib/meshsync"
)

const (
	versionFlag      = "--version"
	unknownFlag      = "--not-a-flag"
	unknownFlagError = "flag provided but not defined: -not-a-flag"
	positionalArg    = "extra"
	exitAfterSyncArg = "-" + exitAfterSyncFlag
	fileOutputArg    = "-output=file"
	positionalError  = "unexpected argument(s): extra\n"
	testVersion      = "v1.0.4"
	testCommit       = "1a2b3c4d"
	defaultNamespace = "default"
)

// setBuildValues stands in for the -ldflags values for one test.
func setBuildValues(t *testing.T, buildVersion, buildCommit string) {
	t.Helper()
	oldVersion, oldCommit := version, commitsha
	version, commitsha = buildVersion, buildCommit
	t.Cleanup(func() { version, commitsha = oldVersion, oldCommit })
}

// failStart is a start func for paths that must never start MeshSync.
func failStart(t *testing.T) func(cliOptions) int {
	return func(opts cliOptions) int {
		t.Errorf("MeshSync startup was entered with %+v", opts)
		return 1
	}
}

func TestRunVersionDoesNotStartMeshSync(t *testing.T) {
	setBuildValues(t, testVersion, testCommit)

	for _, args := range [][]string{
		{versionFlag},
		{"-version"},
		{"-version=true"},
		{"-output", config.OutputModeFile, versionFlag},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(serviceName, args, &stdout, &stderr, failStart(t))
			if code != 0 {
				t.Errorf("exit code = %d, want 0", code)
			}
			if got, want := stdout.String(), "meshsync version=v1.0.4 commit=1a2b3c4d\n"; got != want {
				t.Errorf("stdout = %q, want %q", got, want)
			}
			if stderr.Len() != 0 {
				t.Errorf("stderr = %q, want empty", stderr.String())
			}
		})
	}
}

func TestRunWithoutVersionStartsMeshSync(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want cliOptions
	}{
		{
			name: "defaults",
			args: nil,
			want: cliOptions{outputMode: config.OutputModeBroker, stopAfterDuration: -1, syncTimeout: 2 * time.Minute},
		},
		{
			name: "explicit false with options",
			args: []string{
				"--version=false",
				"-output", config.OutputModeFile,
				"-outputFile", "snapshot.yaml",
				"-outputNamespaces", " default,agile-otter ",
				"-outputResources", "pod,service",
				"-stopAfter", "8s",
			},
			want: cliOptions{
				outputMode:        config.OutputModeFile,
				outputFileName:    "snapshot.yaml",
				outputNamespaces:  []string{defaultNamespace, "agile-otter"},
				outputResources:   []string{"pod", "service"},
				stopAfterDuration: 8 * time.Second,
				syncTimeout:       2 * time.Minute,
			},
		},
		{
			name: "one-shot with the default timeout",
			args: []string{fileOutputArg, exitAfterSyncArg},
			want: cliOptions{
				outputMode:        config.OutputModeFile,
				stopAfterDuration: -1,
				exitAfterSync:     true,
				syncTimeout:       2 * time.Minute,
			},
		},
		{
			name: "one-shot with a timeout",
			args: []string{fileOutputArg, exitAfterSyncArg, "-syncTimeout", "30s"},
			want: cliOptions{
				outputMode:        config.OutputModeFile,
				stopAfterDuration: -1,
				exitAfterSync:     true,
				syncTimeout:       30 * time.Second,
			},
		},
		{
			name: "spaces and empty items in the lists",
			args: []string{
				"-outputNamespaces", "default, kube-system,,",
				"-outputResources", ",pod, service",
			},
			want: cliOptions{
				outputMode:        config.OutputModeBroker,
				outputNamespaces:  []string{defaultNamespace, "kube-system"},
				outputResources:   []string{"pod", "service"},
				stopAfterDuration: -1,
				syncTimeout:       2 * time.Minute,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			var started []cliOptions
			code := run(serviceName, tt.args, &stdout, &stderr, func(opts cliOptions) int {
				started = append(started, opts)
				return 7
			})
			if code != 7 {
				t.Errorf("exit code = %d, want start's code 7", code)
			}
			if len(started) != 1 || !reflect.DeepEqual(started[0], tt.want) {
				t.Errorf("start called with %+v, want exactly once with %+v", started, tt.want)
			}
			if stdout.Len() != 0 || stderr.Len() != 0 {
				t.Errorf("stdout %q, stderr %q; want both empty", stdout.String(), stderr.String())
			}
		})
	}
}

func TestSplitList(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  []string
	}{
		{name: "empty value means no filter", value: "", want: nil},
		{name: "only commas and spaces means no filter", value: " , ,", want: nil},
		{name: "items are trimmed and empty ones dropped", value: "default, kube-system,,", want: []string{defaultNamespace, "kube-system"}},
		// The sets built from this list absorb duplicates.
		{name: "duplicates are kept", value: "default,default", want: []string{defaultNamespace, defaultNamespace}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := splitList(tt.value); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("splitList(%q) = %#v, want %#v", tt.value, got, tt.want)
			}
		})
	}
}

func TestRunFlagErrorsAndHelp(t *testing.T) {
	tests := []struct {
		args       []string
		wantCode   int
		wantStderr string
	}{
		{args: []string{"-h"}, wantCode: 0, wantStderr: "Usage of meshsync:"},
		{args: []string{"--help", versionFlag}, wantCode: 0, wantStderr: "Usage of meshsync:"},
		{args: []string{unknownFlag}, wantCode: 2, wantStderr: unknownFlagError},
		{args: []string{versionFlag, unknownFlag}, wantCode: 2, wantStderr: unknownFlagError},
		{args: []string{unknownFlag, versionFlag}, wantCode: 2, wantStderr: unknownFlagError},
		{args: []string{"-stopAfter=soon", versionFlag}, wantCode: 2, wantStderr: `invalid value "soon" for flag -stopAfter`},
		{args: []string{"-version=maybe"}, wantCode: 2, wantStderr: `invalid boolean value "maybe" for -version`},
		{args: []string{exitAfterSyncArg}, wantCode: 2, wantStderr: "-exitAfterSync requires -output file"},
		{args: []string{"-syncTimeout=1m"}, wantCode: 2, wantStderr: "-syncTimeout requires -exitAfterSync"},
		{args: []string{fileOutputArg, "-exitAfterSync=false", "-syncTimeout=1m"}, wantCode: 2, wantStderr: "-syncTimeout requires -exitAfterSync"},
		{args: []string{fileOutputArg, exitAfterSyncArg, "-stopAfter=8s"}, wantCode: 2, wantStderr: "-exitAfterSync cannot be used with -stopAfter"},
		{args: []string{fileOutputArg, exitAfterSyncArg, "-syncTimeout=0"}, wantCode: 2, wantStderr: "-syncTimeout must be greater than zero"},
		{args: []string{fileOutputArg, exitAfterSyncArg, "-syncTimeout=-1s"}, wantCode: 2, wantStderr: "-syncTimeout must be greater than zero"},
	}

	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(serviceName, tt.args, &stdout, &stderr, failStart(t))
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty", stdout.String())
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestRunRejectsPositionalArguments(t *testing.T) {
	tests := []struct {
		args        []string
		wantMessage string
	}{
		{args: []string{versionFlag, positionalArg}, wantMessage: positionalError},
		// Parsing stops at "extra", so --version is left over too.
		{args: []string{positionalArg, versionFlag}, wantMessage: "unexpected argument(s): extra --version\n"},
		{args: []string{positionalArg}, wantMessage: positionalError},
		{args: []string{"--", positionalArg}, wantMessage: positionalError},
	}

	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(serviceName, tt.args, &stdout, &stderr, failStart(t)); code != 2 {
				t.Errorf("exit code = %d, want 2", code)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty", stdout.String())
			}
			if got := stderr.String(); !strings.HasPrefix(got, tt.wantMessage+"Usage of meshsync:\n") {
				t.Errorf("stderr = %q, want %q followed by usage", got, tt.wantMessage)
			}
		})
	}
}

func TestHelpListsVersionFlag(t *testing.T) {
	var stderr bytes.Buffer
	run(serviceName, []string{"-h"}, io.Discard, &stderr, failStart(t))
	if !strings.Contains(stderr.String(), "  -version\n    \tprint the build version and commit, then exit\n") {
		t.Errorf("help does not list -version:\n%s", stderr.String())
	}
}

func TestVersionLine(t *testing.T) {
	tests := []struct {
		name, version, commit, want string
	}{
		{"both embedded", testVersion, testCommit, "meshsync version=v1.0.4 commit=1a2b3c4d"},
		{"neither embedded", notSet, notSet, "meshsync version=unknown commit=unknown"},
		{"commit missing", testVersion, "", "meshsync version=v1.0.4 commit=unknown"},
		{"version missing", notSet, testCommit, "meshsync version=unknown commit=1a2b3c4d"},
		{"whitespace only", " ", "\t", "meshsync version=unknown commit=unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := versionLine(tt.version, tt.commit); got != tt.want {
				t.Errorf("versionLine(%q, %q) = %q, want %q", tt.version, tt.commit, got, tt.want)
			}
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestRunVersionReportsWriteFailure(t *testing.T) {
	var stderr bytes.Buffer
	if code := run(serviceName, []string{versionFlag}, failingWriter{}, &stderr, failStart(t)); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), io.ErrClosedPipe.Error()) {
		t.Errorf("stderr = %q, want the write error", stderr.String())
	}
}

func TestExitCodeFor(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{name: "success", err: nil, want: 0},
		{name: "startup error", err: io.ErrUnexpectedEOF, want: 1},
		{name: "incomplete snapshot", err: &libmeshsync.IncompleteSyncError{Missing: []string{"pods.v1."}}, want: 3},
		{name: "wrapped incomplete snapshot", err: errors.Join(io.EOF, &libmeshsync.IncompleteSyncError{}), want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := exitCodeFor(tt.err); got != tt.want {
				t.Errorf("exit code = %d, want %d", got, tt.want)
			}
		})
	}
}
