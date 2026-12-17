package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
)

// ANSI color codes
const (
	colorReset  = "\033[0m"
	colorRed    = "\033[31m"
	colorYellow = "\033[33m"
	colorBlue   = "\033[34m"
	colorCyan   = "\033[36m"
	colorGray   = "\033[90m"
	colorBold   = "\033[1m"
)

type prefixedAttr struct {
	prefix string
	attr   slog.Attr
}

// MavenHandler is a slog.Handler that formats logs in Maven-style:
// [LEVEL] [SYSTEM] [HH:MM:SS] message key=value key=value
type MavenHandler struct {
	w              io.Writer
	level          slog.Level
	mu             *sync.Mutex
	system         string // e.g., "sync", "costco", "walmart"
	showTimestamps bool
	useColors      bool
	groupPrefix    string
	attrs          []prefixedAttr
}

// NewMavenHandler creates a new Maven-style handler. Colors are enabled only
// when w is a terminal and NO_COLOR is unset.
func NewMavenHandler(w io.Writer, opts *slog.HandlerOptions) *MavenHandler {
	h := &MavenHandler{
		w:              w,
		level:          slog.LevelInfo,
		mu:             &sync.Mutex{},
		showTimestamps: true,
		useColors:      shouldUseColors(w),
	}

	if opts != nil {
		if opts.Level != nil {
			h.level = opts.Level.Level()
		}
	}

	return h
}

// NewPlainMavenHandler creates a Maven-style handler with ANSI colors disabled
// (suitable for log files and non-TTY sinks).
func NewPlainMavenHandler(w io.Writer, opts *slog.HandlerOptions) *MavenHandler {
	h := NewMavenHandler(w, opts)
	h.useColors = false
	return h
}

// shouldUseColors reports whether ANSI colors should be emitted for w.
func shouldUseColors(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	return isTerminal(w)
}

// isTerminal checks if the writer is a terminal (for color output)
func isTerminal(w io.Writer) bool {
	if f, ok := w.(*os.File); ok {
		info, err := f.Stat()
		if err != nil {
			return false
		}
		return info.Mode()&os.ModeCharDevice != 0
	}
	return false
}

// Enabled reports whether the handler handles records at the given level.
func (h *MavenHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level
}

// Handle formats and writes a log record
func (h *MavenHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	var buf strings.Builder

	// Get level color
	levelColor := h.levelColor(r.Level)

	// [LEVEL] with color
	if h.useColors {
		buf.WriteString(levelColor)
	}
	buf.WriteString("[")
	buf.WriteString(levelString(r.Level))
	buf.WriteString("]")
	if h.useColors {
		buf.WriteString(colorReset)
	}

	// [SYSTEM]
	if h.system != "" {
		buf.WriteString(" [")
		buf.WriteString(h.system)
		buf.WriteString("]")
	}

	// [HH:MM:SS] in gray
	if h.showTimestamps {
		if h.useColors {
			buf.WriteString(colorGray)
		}
		buf.WriteString(" [")
		buf.WriteString(r.Time.Format("15:04:05"))
		buf.WriteString("]")
		if h.useColors {
			buf.WriteString(colorReset)
		}
	}

	// Message
	buf.WriteString(" ")
	buf.WriteString(r.Message)

	// Attributes from WithAttrs
	for _, pa := range h.attrs {
		h.appendAttr(&buf, pa.prefix, pa.attr)
	}

	// Attributes from the log record
	r.Attrs(func(a slog.Attr) bool {
		h.appendAttr(&buf, h.groupPrefix, a)
		return true
	})

	buf.WriteString("\n")

	_, err := h.w.Write([]byte(buf.String()))
	return err
}

// appendAttr appends a key=value pair to the buffer, prefixing grouped keys
// and quoting values that would break single-line key=value parsing.
func (h *MavenHandler) appendAttr(buf *strings.Builder, prefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}

	if a.Value.Kind() == slog.KindGroup {
		attrs := a.Value.Group()
		groupPrefix := prefix
		if a.Key != "" {
			groupPrefix = joinGroupPrefix(prefix, a.Key)
		}
		for _, sub := range attrs {
			h.appendAttr(buf, groupPrefix, sub)
		}
		return
	}

	if prefix == "" && a.Key == "system" {
		return
	}

	buf.WriteString(" ")
	buf.WriteString(joinGroupPrefix(prefix, a.Key))
	buf.WriteString("=")
	rendered := fmt.Sprint(a.Value.Any())
	if rendered == "" || strings.ContainsAny(rendered, " \t\n\r\"") {
		buf.WriteString(strconv.Quote(rendered))
		return
	}
	buf.WriteString(rendered)
}

func joinGroupPrefix(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

// WithAttrs returns a new handler with the given attributes added
func (h *MavenHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}

	newAttrs := make([]prefixedAttr, len(h.attrs), len(h.attrs)+len(attrs))
	copy(newAttrs, h.attrs)

	// Extract root-level "system" attribute for the [SYSTEM] bracket,
	// expanding inline empty-key groups so With(slog.Group("", ...)) behaves
	// identically to passing those attributes directly at root.
	system, newAttrs := collectAttachedAttrs(attrs, h.groupPrefix, h.system, newAttrs)

	return &MavenHandler{
		w:              h.w,
		level:          h.level,
		mu:             h.mu,
		system:         system,
		showTimestamps: h.showTimestamps,
		useColors:      h.useColors,
		groupPrefix:    h.groupPrefix,
		attrs:          newAttrs,
	}
}

func collectAttachedAttrs(attrs []slog.Attr, prefix, system string, dst []prefixedAttr) (string, []prefixedAttr) {
	for _, attr := range attrs {
		if prefix == "" {
			if attr.Key == "" {
				if resolved := attr.Value.Resolve(); resolved.Kind() == slog.KindGroup {
					system, dst = collectAttachedAttrs(resolved.Group(), prefix, system, dst)
					continue
				}
			}
			if attr.Key == "system" {
				system = attr.Value.Resolve().String()
				continue
			}
		}
		dst = append(dst, prefixedAttr{
			prefix: prefix,
			attr:   attr,
		})
	}
	return system, dst
}

// WithGroup returns a new handler with the given group name added
func (h *MavenHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}

	return &MavenHandler{
		w:              h.w,
		level:          h.level,
		mu:             h.mu,
		system:         h.system,
		showTimestamps: h.showTimestamps,
		useColors:      h.useColors,
		groupPrefix:    joinGroupPrefix(h.groupPrefix, name),
		attrs:          h.attrs,
	}
}

// levelColor returns the ANSI color code for a log level (Maven-style)
func (h *MavenHandler) levelColor(level slog.Level) string {
	switch level {
	case slog.LevelDebug:
		return colorGray
	case slog.LevelInfo:
		return colorCyan
	case slog.LevelWarn:
		return colorYellow
	case slog.LevelError:
		return colorRed
	default:
		return colorReset
	}
}

// levelString returns a short, uppercase string for the log level
func levelString(level slog.Level) string {
	switch level {
	case slog.LevelDebug:
		return "DEBUG"
	case slog.LevelInfo:
		return "INFO"
	case slog.LevelWarn:
		return "WARN"
	case slog.LevelError:
		return "ERROR"
	default:
		return fmt.Sprintf("LEVEL(%d)", level)
	}
}
