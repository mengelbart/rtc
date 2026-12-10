// Package pionlog adapts log/slog to the logger interface of Pion libraries.
package pionlog

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/pion/logging"
)

// LevelTrace is the slog level of Pion trace messages.
const LevelTrace = slog.LevelDebug - 4

// Pion's info messages are routine state changes and go to slog's debug level.

// Factory returns a Pion logger factory that writes to log with a "scope" attribute.
// A nil log uses slog.Default.
func Factory(log *slog.Logger) logging.LoggerFactory {
	if log == nil {
		log = slog.Default()
	}
	return factory{log}
}

type factory struct{ log *slog.Logger }

func (f factory) NewLogger(scope string) logging.LeveledLogger {
	return logger{f.log.With("scope", scope)}
}

type logger struct{ log *slog.Logger }

func (l logger) logf(level slog.Level, format string, args ...any) {
	ctx := context.Background()
	if l.log.Enabled(ctx, level) {
		l.log.Log(ctx, level, fmt.Sprintf(format, args...))
	}
}

func (l logger) Trace(msg string)                  { l.log.Log(context.Background(), LevelTrace, msg) }
func (l logger) Tracef(format string, args ...any) { l.logf(LevelTrace, format, args...) }
func (l logger) Debug(msg string)                  { l.log.Debug(msg) }
func (l logger) Debugf(format string, args ...any) { l.logf(slog.LevelDebug, format, args...) }
func (l logger) Info(msg string)                   { l.log.Debug(msg) }
func (l logger) Infof(format string, args ...any)  { l.logf(slog.LevelDebug, format, args...) }
func (l logger) Warn(msg string)                   { l.log.Warn(msg) }
func (l logger) Warnf(format string, args ...any)  { l.logf(slog.LevelWarn, format, args...) }
func (l logger) Error(msg string)                  { l.log.Error(msg) }
func (l logger) Errorf(format string, args ...any) { l.logf(slog.LevelError, format, args...) }
