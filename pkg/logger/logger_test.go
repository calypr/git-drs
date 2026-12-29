package logger

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestNewLoggerAndClose(t *testing.T) {
	tmp := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	gitInit := exec.Command("git", "init")
	gitInit.Dir = tmp
	if output, err := gitInit.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, output)
	}
	t.Cleanup(func() {
		_ = os.Chdir(cwd)
	})

	logger, err := NewLogger("", false)
	if err != nil {
		t.Fatalf("NewLogger error: %v", err)
	}
	logger.Debug("hello world")
	logger.Debug("line")
	logger.Debug("another")

	logPath := filepath.Join(".git", "drs", "git-drs.log")
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("expected log file: %v", err)
	}

	Close()
}

func TestGetLoggerFallback(t *testing.T) {
	logger := GetLogger()
	if logger == nil {
		t.Fatalf("expected logger")
	}
}

func TestNewNoOpLogger(t *testing.T) {
	logger := NewNoOpLogger()
	logger.Debug("noop")
}

func TestNewLogger(t *testing.T) {
	tmpDir := t.TempDir()
	logFile := filepath.Join(tmpDir, "test.log")

	logger, err := NewLogger(logFile, false)
	if err != nil {
		t.Fatalf("NewLogger failed: %v", err)
	}
	if logger == nil {
		t.Fatal("Expected non-nil logger")
	}

	// Test writing to it
	logger.Info("test message")

	// Close logging to flush
	if err := Close(); err != nil {
		t.Errorf("Close failed: %v", err)
	}

	content, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("Failed to read log file: %v", err)
	}
	if !bytes.Contains(content, []byte("test message")) {
		t.Error("Log file missing message")
	}
}

func TestInfoFileDoesNotWriteToConsole(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "drs.loglevel")
	t.Setenv("GIT_CONFIG_VALUE_0", "info")
	logPath := filepath.Join(t.TempDir(), "git-drs.log")
	stderrPath := filepath.Join(t.TempDir(), "stderr")
	stdoutPath := filepath.Join(t.TempDir(), "stdout")
	stderr, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := os.Create(stdoutPath)
	if err != nil {
		stderr.Close()
		t.Fatal(err)
	}
	originalStderr, originalStdout := os.Stderr, os.Stdout
	os.Stderr, os.Stdout = stderr, stdout
	t.Cleanup(func() {
		os.Stderr, os.Stdout = originalStderr, originalStdout
		stderr.Close()
		stdout.Close()
	})
	logger, err := NewLogger(logPath, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Close() })
	InfoFile("Skipping unsupported access method", "url_scheme", "gs")
	repositoryLogger := RepositoryLogger(logger)
	repositoryLogger.Info("upload started")
	repositoryLogger.Debug("filtered repository debug entry")
	repositoryLogger.Warn("upload failed", "error", "token=example-secret")
	logger.Info("ordinary console message")
	if err := Close(); err != nil {
		t.Fatal(err)
	}
	InfoFile("after close")
	contents, err := os.ReadFile(logPath)
	if err != nil || !bytes.Contains(contents, []byte("Skipping unsupported access method")) || !bytes.Contains(contents, []byte("url_scheme=gs")) || bytes.Contains(contents, []byte("after close")) {
		t.Fatalf("file-only entry missing or written after close: %s, %v", contents, err)
	}
	if !bytes.Contains(contents, []byte("upload started")) || !bytes.Contains(contents, []byte("upload failed")) ||
		bytes.Contains(contents, []byte("filtered repository debug entry")) || bytes.Contains(contents, []byte("example-secret")) {
		t.Fatalf("unexpected repository diagnostics: %s", contents)
	}
	contents, err = os.ReadFile(stderrPath)
	if err != nil || bytes.Contains(contents, []byte("Skipping unsupported access method")) ||
		bytes.Contains(contents, []byte("upload started")) || bytes.Contains(contents, []byte("upload failed")) ||
		!bytes.Contains(contents, []byte("ordinary console message")) {
		t.Fatalf("stderr routing changed: %s, %v", contents, err)
	}
	contents, err = os.ReadFile(stdoutPath)
	if err != nil || len(contents) != 0 {
		t.Fatalf("unexpected stdout: %s, %v", contents, err)
	}
}

func TestLogger_MessageOutput(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	logger.Info("test message", "key", "value")

	output := buf.String()
	if len(output) == 0 {
		t.Error("Expected logger output")
	}
	if !bytes.Contains([]byte(output), []byte("test message")) {
		t.Error("Expected output to contain 'test message'")
	}
}

func TestLogger_WithAttributes(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	logger = logger.With("component", "test", "version", "1.0")
	logger.Info("test message")

	output := buf.String()
	if len(output) == 0 {
		t.Error("Expected output with attributes")
	}
}

func TestLogger_LevelFiltering(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{
		Level: slog.LevelWarn,
	}))

	logger.Debug("debug message")
	logger.Info("info message")
	logger.Warn("warn message")

	output := buf.String()

	// Debug and Info should be filtered out
	if bytes.Contains([]byte(output), []byte("debug")) {
		t.Error("Debug message should be filtered")
	}
	if bytes.Contains([]byte(output), []byte("info")) {
		t.Error("Info message should be filtered")
	}
	// Warn should be present
	if !bytes.Contains([]byte(output), []byte("warn")) {
		t.Error("Warn message should be present")
	}
}

func TestLogger_ErrorLevel(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{
		Level: slog.LevelError,
	}))

	logger.Info("info")
	logger.Warn("warn")
	logger.Error("error")

	output := buf.String()

	// Only error should be present
	if bytes.Contains([]byte(output), []byte("info")) {
		t.Error("Info should be filtered")
	}
	if bytes.Contains([]byte(output), []byte("warn")) {
		t.Error("Warn should be filtered")
	}
	if !bytes.Contains([]byte(output), []byte("error")) {
		t.Error("Error should be present")
	}
}

func TestLogger_MultipleMessages(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	logger.Info("message 1")
	logger.Info("message 2")
	logger.Info("message 3")

	output := buf.String()

	if !bytes.Contains([]byte(output), []byte("message 1")) {
		t.Error("Expected message 1")
	}
	if !bytes.Contains([]byte(output), []byte("message 2")) {
		t.Error("Expected message 2")
	}
	if !bytes.Contains([]byte(output), []byte("message 3")) {
		t.Error("Expected message 3")
	}
}
