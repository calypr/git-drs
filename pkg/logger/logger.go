package logger

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"

	"github.com/calypr/syfon/client/logs"
)

var globalLogger *slog.Logger
var globalFileLogger *slog.Logger
var globalRepositoryLogger *slog.Logger
var globalLogFile io.Closer
var discardLogger = NewNoOpLogger()
var globalLoggerMu sync.RWMutex
var GIT_TRANSFER_TRACE int
var modulePathSuffixOnce sync.Once
var modulePathSuffixValue string
var repoRootOnce sync.Once
var repoRootValue string

const (
	levelDebugStr   = "DEBUG"
	levelInfoStr    = "INFO"
	levelWarnStr    = "WARN"
	levelWarningStr = "WARNING"
	levelErrorStr   = "ERROR"
)

func init() {
	GIT_TRANSFER_TRACE = 0
	if envValue := os.Getenv("GIT_TRANSFER_TRACE"); envValue != "" {
		if parsed, err := strconv.Atoi(envValue); err == nil {
			GIT_TRANSFER_TRACE = parsed
		}
	}
}

// TraceEnabled reports whether transfer trace logging is enabled.
func TraceEnabled() bool {
	return GIT_TRANSFER_TRACE == 1
}

// NewLogger creates the global slog logger, writing to filename and optionally stderr.
// An empty filename uses the repository's default log path.
func NewLogger(filename string, logToStderr bool) (*slog.Logger, error) {
	if filename == "" {
		var err error
		filename, err = repositoryLogPath("")
		if err != nil {
			return nil, fmt.Errorf("resolve repository log path: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
			return nil, err
		}
	}
	return openLogger(filename, logToStderr, resolveLogLevel(""))
}

// StartCommandLog opens the selected repository log or uses stderr alone.
func StartCommandLog(repository string) error {
	filename, err := repositoryLogPath(repository)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(filename), 0o755)
		if err == nil {
			_, err = openLogger(filename, true, resolveLogLevel(repository))
			if err == nil {
				return nil
			}
		}
	} else {
		var status *exec.ExitError
		if errors.As(err, &status) && status.ExitCode() == 128 {
			// Commands can run without a Git checkout.
			err = nil
		}
	}
	configureLoggers(nil, true, slog.LevelInfo)
	return err
}

func repositoryLogPath(repository string) (string, error) {
	cmd := exec.Command("git", "rev-parse", "--path-format=absolute", "--git-path", "drs/git-drs.log")
	cmd.Dir = repository
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	path := strings.TrimSuffix(string(out), "\n")
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("Git returned invalid repository log path %q", path)
	}
	return filepath.Clean(path), nil
}

func openLogger(filename string, logToStderr bool, level slog.Level) (*slog.Logger, error) {
	_, httpDebug := os.LookupEnv("GIT_DRS_DEBUG")
	mode := os.FileMode(0644)
	if httpDebug {
		mode = 0600
	}
	file, err := os.OpenFile(filename, os.O_CREATE|os.O_WRONLY|os.O_APPEND, mode)
	if err != nil {
		return nil, err
	}
	if httpDebug {
		if err := file.Chmod(0600); err != nil {
			file.Close()
			return nil, fmt.Errorf("restrict HTTP debug log permissions: %w", err)
		}
	}
	return configureLoggers(file, logToStderr, level), nil
}

func configureLoggers(file *os.File, logToStderr bool, level slog.Level) *slog.Logger {
	var writers []io.Writer
	if file != nil {
		writers = append(writers, file)
	}
	if logToStderr {
		writers = append(writers, os.Stderr)
	}
	handler := slog.NewTextHandler(io.MultiWriter(writers...), &slog.HandlerOptions{
		AddSource:   true,
		Level:       level,
		ReplaceAttr: replaceLogAttr,
	})
	core := slog.New(logs.NewProgressHandler(handler)).With("pid", os.Getpid())

	globalLoggerMu.Lock()
	defer globalLoggerMu.Unlock()
	if globalLogFile != nil {
		_ = globalLogFile.Close()
	}
	globalLogger = core
	globalLogFile = nil
	globalRepositoryLogger = nil
	globalFileLogger = nil
	if file != nil {
		globalLogFile = file
		globalRepositoryLogger = slog.New(slog.NewTextHandler(file, &slog.HandlerOptions{Level: level, ReplaceAttr: replaceLogAttr})).With("pid", os.Getpid())
		// File-only diagnostics must never be mirrored to the console.
		globalFileLogger = slog.New(slog.NewTextHandler(file, &slog.HandlerOptions{ReplaceAttr: replaceLogAttr})).With("pid", os.Getpid())
	}
	return core
}

// RepositoryLogger writes only to the repository log and honors drs.loglevel.
func RepositoryLogger(fallback *slog.Logger) *slog.Logger {
	globalLoggerMu.RLock()
	defer globalLoggerMu.RUnlock()
	if globalRepositoryLogger != nil {
		return globalRepositoryLogger
	}
	return fallback
}

// GetLogger returns the active logger or a no-op logger before initialization.
func GetLogger() *slog.Logger {
	globalLoggerMu.RLock()
	defer globalLoggerMu.RUnlock()
	if globalLogger != nil {
		return globalLogger
	}
	return discardLogger
}

// InfoFile writes an informational diagnostic only to the configured log file.
func InfoFile(message string, args ...any) {
	globalLoggerMu.RLock()
	logger := globalFileLogger
	globalLoggerMu.RUnlock()
	if logger != nil {
		logger.Info(message, args...)
	}
}

// Close closes the active log file, if one was opened.
func Close() error {
	globalLoggerMu.Lock()
	defer globalLoggerMu.Unlock()
	file := globalLogFile
	globalLogFile = nil
	globalLogger = nil
	globalFileLogger = nil
	globalRepositoryLogger = nil
	if file != nil {
		return file.Close()
	}
	return nil
}

// NewNoOpLogger returns a logger that discards all output.
func NewNoOpLogger() *slog.Logger {
	handler := slog.NewTextHandler(io.Discard, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	})
	return slog.New(logs.NewProgressHandler(handler))
}

// resolveLogLevel returns the configured log level, or info by default.
func resolveLogLevel(repository string) slog.Level {
	if TraceEnabled() {
		return slog.LevelDebug
	}

	cmd := exec.Command("git", "config", "--get", "drs.loglevel")
	cmd.Dir = repository
	if value, err := cmd.Output(); err == nil {
		if level, ok := parseLogLevel(string(value)); ok {
			return level
		}
	}
	return slog.LevelInfo
}

// parseLogLevel maps a textual level name to slog.Level.
func parseLogLevel(value string) (slog.Level, bool) {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case levelDebugStr:
		return slog.LevelDebug, true
	case levelInfoStr:
		return slog.LevelInfo, true
	case levelWarnStr, levelWarningStr:
		return slog.LevelWarn, true
	case levelErrorStr:
		return slog.LevelError, true
	default:
		return slog.LevelDebug, false
	}
}

// replaceSourceAttr shortens source paths in log records.
func replaceSourceAttr(_ []string, attr slog.Attr) slog.Attr {
	if attr.Key != slog.SourceKey {
		return attr
	}
	source, ok := attr.Value.Any().(*slog.Source)
	if !ok || source == nil {
		return attr
	}
	source.File = formatSourcePath(source.File)
	attr.Value = slog.AnyValue(source)
	return attr
}

// formatSourcePath shortens file paths using the module suffix or repository root.
func formatSourcePath(path string) string {
	pathSlash := filepath.ToSlash(path)
	moduleSuffix := modulePathSuffix()
	if moduleSuffix != "" {
		moduleSuffixSlash := strings.TrimPrefix(filepath.ToSlash(moduleSuffix), "/")
		if idx := strings.Index(pathSlash, "/"+moduleSuffixSlash+"/"); idx >= 0 {
			return pathSlash[idx+1:]
		}
		if strings.HasPrefix(pathSlash, moduleSuffixSlash+"/") {
			return pathSlash
		}
	}
	repoRoot := repoRootPath()
	if repoRoot != "" {
		repoRootSlash := filepath.ToSlash(repoRoot)
		if strings.HasPrefix(pathSlash, repoRootSlash+"/") {
			rel := strings.TrimPrefix(pathSlash, repoRootSlash+"/")
			if moduleSuffix != "" {
				return filepath.ToSlash(filepath.Join(moduleSuffix, rel))
			}
			return rel
		}
	}
	return pathSlash
}

// modulePathSuffix returns the module suffix derived from build info.
func modulePathSuffix() string {
	modulePathSuffixOnce.Do(func() {
		if info, ok := debug.ReadBuildInfo(); ok && info.Main.Path != "" {
			parts := strings.Split(info.Main.Path, "/")
			if len(parts) > 1 {
				modulePathSuffixValue = strings.Join(parts[1:], "/")
			}
		}
	})
	return modulePathSuffixValue
}

// repoRootPath finds and caches the repository root by searching for go.mod.
func repoRootPath() string {
	repoRootOnce.Do(func() {
		cwd, err := os.Getwd()
		if err != nil {
			return
		}
		dir := cwd
		for {
			if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
				repoRootValue = dir
				return
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				return
			}
			dir = parent
		}
	})
	return repoRootValue
}
