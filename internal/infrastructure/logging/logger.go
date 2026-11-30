// Package logging provides structured logging utilities.
//
// Console logs default to stderr so stdout remains clean for human-facing CLI
// reports and machine-readable JSON outputs. Optional file sinks always receive
// plain uncolored output (Maven or JSON) through a shared thread-safe writer.
package logging

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

// Options configures console and optional file log sinks independently.
type Options struct {
	ConsoleWriter io.Writer // Defaults to os.Stderr when nil
	ConsoleLevel  slog.Level
	ConsoleFormat string // "maven" (default) or "json"
	FilePath      string
	FileLevel     slog.Level
	FileFormat    string // "maven" (default) or "json"
}

// lockedFile serializes writes to a shared *os.File across handlers and goroutines.
type lockedFile struct {
	mu   sync.Mutex
	file *os.File
}

func (l *lockedFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return 0, os.ErrClosed
	}
	return l.file.Write(p)
}

func (l *lockedFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

var (
	logFilesMu sync.Mutex
	logFiles   = make(map[string]*lockedFile)
)

func openSharedLogFile(path string) (*lockedFile, error) {
	cleaned := filepath.Clean(path)

	logFilesMu.Lock()
	defer logFilesMu.Unlock()

	if existing, ok := logFiles[cleaned]; ok {
		return existing, nil
	}

	// #nosec G304 -- FilePath comes from user configuration (config.yaml / env).
	file, err := os.OpenFile(cleaned, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}

	sink := &lockedFile{file: file}
	logFiles[cleaned] = sink
	return sink, nil
}

// ParseLevel converts a level string ("debug", "info", "warn", "error") into a
// slog.Level, returning fallback when level is blank or unrecognized.
func ParseLevel(level string, fallback slog.Level) slog.Level {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return fallback
	}
}

// CLIOptions builds logging options for interactive/cron CLI commands:
// console defaults to WARN (DEBUG with -verbose) in Maven format, while an
// optional log file records INFO+ (or cfg.Level) in cfg.Format. Explicit
// LOG_LEVEL / LOG_FORMAT environment variables override the console defaults.
func CLIOptions(cfg config.LoggingConfig, verbose bool) Options {
	consoleLevel := slog.LevelWarn
	fileLevel := ParseLevel(cfg.Level, slog.LevelInfo)

	if verbose {
		consoleLevel = slog.LevelDebug
		fileLevel = slog.LevelDebug
	}
	if envLevel, ok := os.LookupEnv("LOG_LEVEL"); ok && strings.TrimSpace(envLevel) != "" {
		parsed := ParseLevel(envLevel, consoleLevel)
		consoleLevel = parsed
		fileLevel = parsed
	}

	consoleFormat := "maven"
	if envFormat, ok := os.LookupEnv("LOG_FORMAT"); ok && strings.TrimSpace(envFormat) != "" {
		consoleFormat = strings.TrimSpace(envFormat)
	}

	return Options{
		ConsoleWriter: os.Stderr,
		ConsoleLevel:  consoleLevel,
		ConsoleFormat: consoleFormat,
		FilePath:      cfg.FilePath,
		FileLevel:     fileLevel,
		FileFormat:    cfg.Format,
	}
}

// ServeOptions builds logging options for `itemize serve`, preserving INFO
// console logs by default and honoring cfg.Format on both console and file.
func ServeOptions(cfg config.LoggingConfig, verbose bool) Options {
	level := ParseLevel(cfg.Level, slog.LevelInfo)
	if verbose {
		level = slog.LevelDebug
	}

	return Options{
		ConsoleWriter: os.Stderr,
		ConsoleLevel:  level,
		ConsoleFormat: cfg.Format,
		FilePath:      cfg.FilePath,
		FileLevel:     level,
		FileFormat:    cfg.Format,
	}
}

// NewLogger creates a structured logger based on config using ServeOptions
// defaults (stderr + optional uncolored file sink, honoring cfg.Format).
func NewLogger(cfg config.LoggingConfig) *slog.Logger {
	return NewLoggerWithOptions(ServeOptions(cfg, false))
}

// NewLoggerWithOptions creates a structured logger with independent console and
// file handlers.
func NewLoggerWithOptions(opts Options) *slog.Logger {
	consoleWriter := opts.ConsoleWriter
	if consoleWriter == nil {
		consoleWriter = os.Stderr
	}

	consoleHandler := buildHandler(consoleWriter, opts.ConsoleLevel, opts.ConsoleFormat, true)

	if strings.TrimSpace(opts.FilePath) == "" {
		return slog.New(consoleHandler)
	}

	sink, err := openSharedLogFile(opts.FilePath)
	if err != nil {
		_, _ = os.Stderr.WriteString("Warning: could not open log file " + opts.FilePath + ": " + err.Error() + "\n")
		return slog.New(consoleHandler)
	}

	fileHandler := buildHandler(sink, opts.FileLevel, opts.FileFormat, false)
	return slog.New(newTeeHandler(consoleHandler, fileHandler))
}

func buildHandler(w io.Writer, level slog.Level, format string, allowColor bool) slog.Handler {
	handlerOpts := &slog.HandlerOptions{Level: level}
	if strings.EqualFold(strings.TrimSpace(format), "json") {
		return slog.NewJSONHandler(w, handlerOpts)
	}
	if allowColor {
		return NewMavenHandler(w, handlerOpts)
	}
	return NewPlainMavenHandler(w, handlerOpts)
}

// CloseLogFile closes all shared log files opened by this package.
func CloseLogFile() {
	logFilesMu.Lock()
	defer logFilesMu.Unlock()

	for path, sink := range logFiles {
		_ = sink.Close()
		delete(logFiles, path)
	}
}

// NewLoggerWithSystem creates a logger with a system prefix (e.g., "sync", "costco", "walmart").
func NewLoggerWithSystem(cfg config.LoggingConfig, system string) *slog.Logger {
	return WithSystem(NewLogger(cfg), system)
}

// WithSystem derives a component-scoped logger from base (falling back to
// slog.Default() when base is nil) without opening new file handles.
func WithSystem(base *slog.Logger, system string) *slog.Logger {
	if base == nil {
		base = slog.Default()
	}
	if system == "" {
		return base
	}
	return base.With("system", system)
}

// PromoteMessageToWarn wraps logger so Info records whose message contains
// substring are elevated to Warn. Useful for surfacing long-running third-party
// wait notices (e.g., target-go token renewal wait) on a WARN-level console.
func PromoteMessageToWarn(logger *slog.Logger, substring string) *slog.Logger {
	if logger == nil || substring == "" {
		return logger
	}
	return slog.New(&promoteHandler{
		next:      logger.Handler(),
		substring: substring,
	})
}

type promoteHandler struct {
	next      slog.Handler
	substring string
}

func (p *promoteHandler) Enabled(ctx context.Context, level slog.Level) bool {
	if level == slog.LevelInfo && p.next.Enabled(ctx, slog.LevelWarn) {
		return true
	}
	return p.next.Enabled(ctx, level)
}

func (p *promoteHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level == slog.LevelInfo && strings.Contains(r.Message, p.substring) {
		cloned := r.Clone()
		cloned.Level = slog.LevelWarn
		if !p.next.Enabled(ctx, cloned.Level) {
			return nil
		}
		return p.next.Handle(ctx, cloned)
	}
	if !p.next.Enabled(ctx, r.Level) {
		return nil
	}
	return p.next.Handle(ctx, r)
}

func (p *promoteHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &promoteHandler{next: p.next.WithAttrs(attrs), substring: p.substring}
}

func (p *promoteHandler) WithGroup(name string) slog.Handler {
	return &promoteHandler{next: p.next.WithGroup(name), substring: p.substring}
}

// teeHandler fans out log records to multiple handlers, gating each child by
// its own Enabled check so console and file sinks can use independent levels.
type teeHandler struct {
	handlers []slog.Handler
}

func newTeeHandler(handlers ...slog.Handler) *teeHandler {
	return &teeHandler{handlers: handlers}
}

func (t *teeHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range t.handlers {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (t *teeHandler) Handle(ctx context.Context, r slog.Record) error {
	var firstErr error
	for _, h := range t.handlers {
		if !h.Enabled(ctx, r.Level) {
			continue
		}
		if err := h.Handle(ctx, r.Clone()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (t *teeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	children := make([]slog.Handler, len(t.handlers))
	for i, h := range t.handlers {
		children[i] = h.WithAttrs(attrs)
	}
	return &teeHandler{handlers: children}
}

func (t *teeHandler) WithGroup(name string) slog.Handler {
	children := make([]slog.Handler, len(t.handlers))
	for i, h := range t.handlers {
		children[i] = h.WithGroup(name)
	}
	return &teeHandler{handlers: children}
}
