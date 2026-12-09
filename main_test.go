package main

import (
	"bytes"
	"flag"
	"io"
	"testing"
)

func TestRunVersionFlag(t *testing.T) {
	tests := []struct {
		name string
		flag string
	}{
		{name: "double dash", flag: "--version"},
		{name: "single dash", flag: "-version"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldCommandLine := flag.CommandLine
			oldVersion, oldCommit := version, commitsha
			oldPrintVersion := printVersion
			defer func() {
				flag.CommandLine = oldCommandLine
				version, commitsha = oldVersion, oldCommit
				printVersion = oldPrintVersion
			}()

			flag.CommandLine = flag.NewFlagSet(serviceName, flag.ContinueOnError)
			printVersion = false
			version = "Not Set"
			commitsha = ""

			var out bytes.Buffer
			if code := run([]string{tt.flag}, &out); code != 0 {
				t.Fatalf("run() = %d, want 0", code)
			}
			if got, want := out.String(), "meshsync version=unknown commit=unknown\n"; got != want {
				t.Fatalf("output = %q, want %q", got, want)
			}
		})
	}
}

func TestRunVersionFlagPrintsBuildValues(t *testing.T) {
	oldCommandLine := flag.CommandLine
	oldVersion, oldCommit := version, commitsha
	oldPrintVersion := printVersion
	defer func() {
		flag.CommandLine = oldCommandLine
		version, commitsha = oldVersion, oldCommit
		printVersion = oldPrintVersion
	}()

	flag.CommandLine = flag.NewFlagSet(serviceName, flag.ContinueOnError)
	printVersion = false
	version = "v1.0.4"
	commitsha = "1a2b3c4d"

	var out bytes.Buffer
	if code := run([]string{"--version"}, &out); code != 0 {
		t.Fatalf("run() = %d, want 0", code)
	}
	if got, want := out.String(), "meshsync version=v1.0.4 commit=1a2b3c4d\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestRunRejectsUnknownFlag(t *testing.T) {
	oldCommandLine := flag.CommandLine
	oldPrintVersion := printVersion
	defer func() {
		flag.CommandLine = oldCommandLine
		printVersion = oldPrintVersion
	}()

	flag.CommandLine = flag.NewFlagSet(serviceName, flag.ContinueOnError)
	flag.CommandLine.SetOutput(io.Discard)
	printVersion = false

	var out bytes.Buffer
	if code := run([]string{"--not-a-flag"}, &out); code != 2 {
		t.Fatalf("run() = %d, want 2", code)
	}
}

func TestVersionFlagIsRegistered(t *testing.T) {
	oldCommandLine := flag.CommandLine
	defer func() { flag.CommandLine = oldCommandLine }()

	flag.CommandLine = flag.NewFlagSet(serviceName, flag.ContinueOnError)
	parseFlags(nil)

	if flag.CommandLine.Lookup("version") == nil {
		t.Fatal("version flag is not registered")
	}
}
