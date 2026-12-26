package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

func TestWriteCLIErrorFormatsAndPreservesExitCodes(t *testing.T) {
	t.Parallel()

	t.Run("InputRequiredError exits 2 without stderr output", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		code := writeCLIError(&stderr, &cli.InputRequiredError{}, false)
		if code != 2 {
			t.Fatalf("expected exit code 2, got %d", code)
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected empty stderr for InputRequiredError, got %q", stderr.String())
		}
	})

	t.Run("normal error formats for CLI without raw detail", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		code := writeCLIError(&stderr, orchestrator.ErrActiveRunInProgress, false)
		if code != 1 {
			t.Fatalf("expected exit code 1, got %d", code)
		}
		out := stderr.String()
		if !strings.Contains(out, "xocode thread stop") {
			t.Fatalf("expected CLI hint in stderr, got %q", out)
		}
		if strings.Contains(out, "orchestrator:") || strings.Contains(out, "/stop") || strings.Contains(out, "debug:") {
			t.Fatalf("unexpected raw or TUI text in stderr: %q", out)
		}
	})

	t.Run("debug mode appends raw technical detail", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		code := writeCLIError(&stderr, orchestrator.ErrActiveRunInProgress, true)
		if code != 1 {
			t.Fatalf("expected exit code 1, got %d", code)
		}
		out := stderr.String()
		if !strings.Contains(out, "error: A run is already in progress.") {
			t.Fatalf("expected formatted error line, got %q", out)
		}
		if !strings.Contains(out, "debug: orchestrator: active run already in progress") {
			t.Fatalf("expected debug line with raw error, got %q", out)
		}
	})
}

func TestDebugEnabled(t *testing.T) {
	t.Parallel()

	if debugEnabled([]string{"doctor"}, func(string) string { return "" }) {
		t.Fatal("expected debug disabled by default")
	}
	if !debugEnabled([]string{"--debug", "doctor"}, func(string) string { return "" }) {
		t.Fatal("expected --debug flag to enable debug")
	}
	if debugEnabled([]string{"--", "--debug"}, func(string) string { return "" }) {
		t.Fatal("expected --debug after -- to be ignored")
	}
	if !debugEnabled([]string{"doctor"}, func(k string) string {
		if k == "XOCODE_DEBUG" {
			return "1"
		}
		return ""
	}) {
		t.Fatal("expected XOCODE_DEBUG=1 to enable debug")
	}
}
