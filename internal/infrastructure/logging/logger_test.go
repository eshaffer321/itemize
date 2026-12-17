package logging

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewLoggerCreatesPrivateLogFile(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "itemize.log")

	logger := NewLogger(config.LoggingConfig{
		Level:    "debug",
		FilePath: logPath,
	})
	t.Cleanup(CloseLogFile)

	logger.Debug("private file check")

	info, err := os.Stat(logPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
}

func TestIsTerminal(t *testing.T) {
	assert.False(t, isTerminal(bytes.NewBuffer(nil)))

	file, err := os.CreateTemp(t.TempDir(), "not-a-terminal")
	require.NoError(t, err)
	defer file.Close()

	assert.False(t, isTerminal(file))
}

func TestMavenHandlerFormattingBranches(t *testing.T) {
	var buf bytes.Buffer
	handler := NewMavenHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	handler.useColors = true

	withAttrs := handler.WithAttrs([]slog.Attr{
		slog.String("system", "sync"),
		slog.String("request_id", "abc123"),
	})
	record := slog.NewRecord(time.Date(2026, 6, 20, 12, 34, 56, 0, time.UTC), slog.LevelWarn, "hello", 0)
	record.AddAttrs(slog.String("system", "ignored"), slog.Int("count", 2))

	require.NoError(t, withAttrs.Handle(context.Background(), record))
	output := buf.String()
	assert.Contains(t, output, "[WARN]")
	assert.Contains(t, output, "[sync]")
	assert.Contains(t, output, "request_id=abc123")
	assert.Contains(t, output, "count=2")
	assert.NotContains(t, output, "system=ignored")
}

func TestNewLoggerFallsBackWhenLogFileCannotOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory write modes are not portable on Windows")
	}

	dir := t.TempDir()
	blockedPath := filepath.Join(dir, "blocked", "itemize.log")
	logger := NewLogger(config.LoggingConfig{FilePath: blockedPath})
	require.NotNil(t, logger)

	CloseLogFile()
	_, err := os.Stat(blockedPath)
	assert.True(t, os.IsNotExist(err))
}

func TestMavenHandlerWriteError(t *testing.T) {
	handler := NewMavenHandler(errorWriter{}, nil)
	record := slog.NewRecord(time.Now(), slog.LevelInfo, "boom", 0)

	require.Error(t, handler.Handle(context.Background(), record))
}

type errorWriter struct{}

func (errorWriter) Write(_ []byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestNewLoggerHonorsJSONFormat(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "json.log")
	logger := NewLogger(config.LoggingConfig{
		Level:    "info",
		Format:   "json",
		FilePath: logPath,
	})
	t.Cleanup(CloseLogFile)

	logger.Info("json check", "order_id", "123")

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	line := string(bytes.TrimSpace(data))
	assert.True(t, len(line) > 0 && line[0] == '{', "expected JSON log line, got %q", line)
	assert.Contains(t, line, `"msg":"json check"`)
	assert.Contains(t, line, `"order_id":"123"`)
}

func TestMavenHandlerEscapesMultilineValues(t *testing.T) {
	var buf bytes.Buffer
	handler := NewMavenHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	handler.useColors = false

	record := slog.NewRecord(time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC), slog.LevelDebug, "GraphQL request", 0)
	record.AddAttrs(slog.String("query", "query GetTxns {\n\tid\n\tamount\n}"))

	require.NoError(t, handler.Handle(context.Background(), record))
	lines := bytes.Split(bytes.TrimSuffix(buf.Bytes(), []byte("\n")), []byte("\n"))
	assert.Len(t, lines, 1, "multiline attr must not break single-line Maven log format: %q", buf.String())
	assert.Contains(t, buf.String(), `\n`)
}

func TestMavenHandlerHonorsNO_COLOR(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	assert.False(t, shouldUseColors(os.Stderr))
}

func TestTeeHandlerIndependentConsoleAndFileLevelsAndNoANSIInFile(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "sync.log")
	var consoleBuf bytes.Buffer

	logger := NewLoggerWithOptions(Options{
		ConsoleWriter: &consoleBuf,
		ConsoleLevel:  slog.LevelWarn,
		ConsoleFormat: "maven",
		FilePath:      logPath,
		FileLevel:     slog.LevelInfo,
		FileFormat:    "maven",
	})
	t.Cleanup(CloseLogFile)

	scoped := WithSystem(logger, "costco")
	scoped.Debug("debug noise")
	scoped.Info("token refreshed")
	scoped.Warn("orphaned discount", "amount", -2)

	// Console at WARN receives only Warn, not Info/Debug.
	assert.NotContains(t, consoleBuf.String(), "debug noise")
	assert.NotContains(t, consoleBuf.String(), "token refreshed")
	assert.Contains(t, consoleBuf.String(), "[WARN] [costco]")
	assert.Contains(t, consoleBuf.String(), "orphaned discount")

	// File at INFO receives Info and Warn, with zero ANSI escape sequences.
	fileBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	fileContent := string(fileBytes)
	assert.NotContains(t, fileContent, "debug noise")
	assert.Contains(t, fileContent, "[INFO] [costco]")
	assert.Contains(t, fileContent, "token refreshed")
	assert.Contains(t, fileContent, "[WARN] [costco]")
	assert.NotContains(t, fileContent, "\033[")
}

func TestSharedLogFileReusedAndClosedCleanly(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "shared.log")
	var buf1, buf2 bytes.Buffer

	l1 := NewLoggerWithOptions(Options{
		ConsoleWriter: &buf1,
		ConsoleLevel:  slog.LevelInfo,
		FilePath:      logPath,
		FileLevel:     slog.LevelInfo,
	})
	l2 := NewLoggerWithOptions(Options{
		ConsoleWriter: &buf2,
		ConsoleLevel:  slog.LevelInfo,
		FilePath:      logPath,
		FileLevel:     slog.LevelInfo,
	})

	logFilesMu.Lock()
	openCount := len(logFiles)
	logFilesMu.Unlock()
	assert.Equal(t, 1, openCount, "same log file path should share one file sink")

	WithSystem(l1, "costco").Info("line one")
	WithSystem(l2, "sync").Info("line two")

	CloseLogFile()

	logFilesMu.Lock()
	openCount = len(logFiles)
	logFilesMu.Unlock()
	assert.Equal(t, 0, openCount)

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), "[costco]")
	assert.Contains(t, string(data), "line one")
	assert.Contains(t, string(data), "[sync]")
	assert.Contains(t, string(data), "line two")
}

func TestCLIAndServeOptions(t *testing.T) {
	t.Setenv("LOG_LEVEL", "")
	t.Setenv("LOG_FORMAT", "")

	cfg := config.LoggingConfig{Level: "info", Format: "json", FilePath: "itemize.log"}

	cliDefault := CLIOptions(cfg, false)
	assert.Equal(t, slog.LevelWarn, cliDefault.ConsoleLevel)
	assert.Equal(t, slog.LevelInfo, cliDefault.FileLevel)
	assert.Equal(t, "maven", cliDefault.ConsoleFormat)
	assert.Equal(t, "json", cliDefault.FileFormat)

	cliVerbose := CLIOptions(cfg, true)
	assert.Equal(t, slog.LevelDebug, cliVerbose.ConsoleLevel)
	assert.Equal(t, slog.LevelDebug, cliVerbose.FileLevel)

	t.Setenv("LOG_LEVEL", "error")
	t.Setenv("LOG_FORMAT", "json")
	cliEnv := CLIOptions(cfg, false)
	assert.Equal(t, slog.LevelError, cliEnv.ConsoleLevel)
	assert.Equal(t, slog.LevelError, cliEnv.FileLevel)
	assert.Equal(t, "json", cliEnv.ConsoleFormat)

	serveDefault := ServeOptions(cfg, false)
	assert.Equal(t, slog.LevelInfo, serveDefault.ConsoleLevel)
	assert.Equal(t, "json", serveDefault.ConsoleFormat)

	serveVerbose := ServeOptions(cfg, true)
	assert.Equal(t, slog.LevelDebug, serveVerbose.ConsoleLevel)
}

func TestPromoteMessageToWarn(t *testing.T) {
	var buf bytes.Buffer
	base := NewLoggerWithOptions(Options{
		ConsoleWriter: &buf,
		ConsoleLevel:  slog.LevelWarn,
		ConsoleFormat: "maven",
	})
	promoted := PromoteMessageToWarn(WithSystem(base, "target"), "waiting for the Target login to expire")

	promoted.Info("fetched order history")
	promoted.Info("waiting for the Target login to expire before renewing it", "expires", "2026-11-30T12:00:00Z")
	promoted.With("account", "primary").WithGroup("auth").Info("waiting for the Target login to expire again")
	promoted.Warn("rate limited")

	output := buf.String()
	assert.NotContains(t, output, "fetched order history")
	assert.Contains(t, output, "[WARN] [target]")
	assert.Contains(t, output, "waiting for the Target login to expire before renewing it")
	assert.Contains(t, output, "waiting for the Target login to expire again")
	assert.Contains(t, output, "rate limited")
}

func TestParseLevelAndWithGroupAndWithSystem(t *testing.T) {
	assert.Equal(t, slog.LevelDebug, ParseLevel("DEBUG", slog.LevelInfo))
	assert.Equal(t, slog.LevelInfo, ParseLevel("info", slog.LevelWarn))
	assert.Equal(t, slog.LevelWarn, ParseLevel("warning", slog.LevelInfo))
	assert.Equal(t, slog.LevelError, ParseLevel("error", slog.LevelInfo))
	assert.Equal(t, slog.LevelWarn, ParseLevel("unknown", slog.LevelWarn))

	var buf bytes.Buffer
	logPath := filepath.Join(t.TempDir(), "tee-group.log")
	defer CloseLogFile()
	base := NewLoggerWithOptions(Options{
		ConsoleWriter: &buf,
		ConsoleLevel:  slog.LevelInfo,
		FilePath:      logPath,
		FileLevel:     slog.LevelInfo,
	})
	grouped := base.WithGroup("http")
	grouped.Info("ok")
	assert.Contains(t, buf.String(), "ok")

	assert.NotNil(t, NewLoggerWithSystem(config.LoggingConfig{Level: "warn"}, "legacy"))
	assert.NotNil(t, WithSystem(nil, "test"))
	assert.Equal(t, base, WithSystem(base, ""))
	assert.Nil(t, PromoteMessageToWarn(nil, "x"))
}

func TestMavenHandlerQuotesSpacesAndSpecialChars(t *testing.T) {
	var buf bytes.Buffer
	handler := NewPlainMavenHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})

	ts := time.Date(2026, 6, 20, 20, 42, 15, 0, time.UTC)
	record := slog.NewRecord(ts, slog.LevelError, "Failed to save record", 0)
	record.AddAttrs(
		slog.String("error", "database locked"),
		slog.String("note", `said "hi"`),
		slog.String("empty", ""),
		slog.String("plain", "ok"),
	)

	require.NoError(t, handler.WithAttrs([]slog.Attr{slog.String("system", "storage")}).Handle(context.Background(), record))

	expected := "[ERROR] [storage] [20:42:15] Failed to save record error=\"database locked\" note=\"said \\\"hi\\\"\" empty=\"\" plain=ok\n"
	assert.Equal(t, expected, buf.String())
}

type groupLogValuer struct{}

func (groupLogValuer) LogValue() slog.Value {
	return slog.GroupValue(slog.String("kind", "resolved group"))
}

func TestMavenHandlerWithGroupAndInlineGroups(t *testing.T) {
	var buf bytes.Buffer
	handler := NewPlainMavenHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})

	ts := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)

	// Ungrouped attr before WithGroup must stay unprefixed; grouped attr must be prefixed.
	grouped := handler.
		WithAttrs(nil).
		WithAttrs([]slog.Attr{slog.String("id", "outer")}).
		WithGroup("").
		WithGroup("order").
		WithAttrs([]slog.Attr{
			slog.String("status", "pending"),
			slog.String("system", "pos"),
			slog.Group("ctx", slog.String("env", "prod")),
		}).
		WithGroup("item")

	record := slog.NewRecord(ts, slog.LevelInfo, "record", 0)
	record.AddAttrs(
		slog.String("id", "inner"),
		slog.Group("meta", slog.String("note", "two words")),
		slog.Group("empty"),
		slog.Group("", slog.String("inline", "yes")),
		slog.Any("valuer", groupLogValuer{}),
		slog.Attr{},
	)

	require.NoError(t, grouped.Handle(context.Background(), record))

	expected := "[INFO] [12:00:00] record id=outer order.status=pending order.system=pos order.ctx.env=prod order.item.id=inner order.item.meta.note=\"two words\" order.item.inline=yes order.item.valuer.kind=\"resolved group\"\n"
	assert.Equal(t, expected, buf.String())
}

func TestMavenHandlerWithAttrsInlineGroupPreservesSystem(t *testing.T) {
	ts := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)

	render := func(withAttrs []slog.Attr) string {
		var buf bytes.Buffer
		h := NewPlainMavenHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}).WithAttrs(withAttrs)
		record := slog.NewRecord(ts, slog.LevelInfo, "sync", 0)
		require.NoError(t, h.Handle(context.Background(), record))
		return buf.String()
	}

	direct := render([]slog.Attr{
		slog.String("system", "sync"),
		slog.String("id", "123"),
	})
	inlined := render([]slog.Attr{
		slog.Group("", slog.String("system", "sync"), slog.String("id", "123")),
		slog.Group("empty"),
	})
	assert.Equal(t, "[INFO] [sync] [12:00:00] sync id=123\n", direct)
	assert.Equal(t, direct, inlined)

	var groupedBuf bytes.Buffer
	grouped := NewPlainMavenHandler(&groupedBuf, &slog.HandlerOptions{Level: slog.LevelDebug}).
		WithGroup("order").
		WithAttrs([]slog.Attr{slog.Group("", slog.String("system", "pos"))})
	require.NoError(t, grouped.Handle(context.Background(), slog.NewRecord(ts, slog.LevelInfo, "sync", 0)))
	assert.Equal(t, "[INFO] [12:00:00] sync order.system=pos\n", groupedBuf.String())

	var namedGroupBuf bytes.Buffer
	namedGroup := NewPlainMavenHandler(&namedGroupBuf, &slog.HandlerOptions{Level: slog.LevelDebug}).
		WithAttrs([]slog.Attr{
			slog.String("system", "storage"),
			slog.Group("system", slog.String("id", "123")),
			slog.Group("", slog.Group("system", slog.String("nested", "yes"))),
			slog.Any("system", groupLogValuer{}),
			slog.Group("system"),
		})
	require.NoError(t, namedGroup.Handle(context.Background(), slog.NewRecord(ts, slog.LevelInfo, "sync", 0)))
	assert.Equal(t, "[INFO] [storage] [12:00:00] sync system.id=123 system.nested=yes system.kind=\"resolved group\"\n", namedGroupBuf.String())
}
