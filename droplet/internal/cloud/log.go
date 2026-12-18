package cloud

import (
	"io"
	"sync"
	"time"
	"unicode/utf8"
)

type LogLevel int32

const (
	LevelDebug LogLevel = iota
	LevelInfo
	LevelWarn
	LevelError
	LevelOff
)

var levelNames = [...]string{"debug", "info", "warn", "error"}

func ParseLogLevel(s string) (LogLevel, bool) {
	for i, n := range levelNames {
		if n == s {
			return LogLevel(i), true
		}
	}
	if s == "off" {
		return LevelOff, true
	}
	return LevelInfo, false
}

type Logger struct {
	mu    sync.Mutex
	w     io.Writer
	level LogLevel
	buf   []byte
}

func NewLogger(w io.Writer, level LogLevel) *Logger {
	return &Logger{w: w, level: level}
}

func (l *Logger) Enabled(level LogLevel) bool {
	return l != nil && level >= l.level
}

func (l *Logger) log(level LogLevel, parts ...string) {
	if !l.Enabled(level) {
		return
	}
	now := time.Now().UTC()
	l.mu.Lock()
	b := append(l.buf[:0], '[')
	b = now.AppendFormat(b, "2006-01-02T15:04:05.000Z")
	b = append(b, "] "...)
	b = append(b, levelNames[level]...)
	b = append(b, ": "...)
	for _, p := range parts {
		b = appendLogText(b, p)
	}
	b = append(b, '\n')
	l.w.Write(b)
	l.buf = b
	l.mu.Unlock()
}

func (l *Logger) Debug(parts ...string) { l.log(LevelDebug, parts...) }
func (l *Logger) Info(parts ...string)  { l.log(LevelInfo, parts...) }
func (l *Logger) Warn(parts ...string)  { l.log(LevelWarn, parts...) }
func (l *Logger) Error(parts ...string) { l.log(LevelError, parts...) }

// Escaped so client-supplied text can't fake log lines or send terminal escapes.
func appendLogText(b []byte, s string) []byte {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			b = append(b, '\\', 'x', hexDigits[s[i]>>4], hexDigits[s[i]&0xf])
		case r < 0x20 || r >= 0x7f && r < 0xa0 || r == 0x2028 || r == 0x2029:
			b = append(b, '\\', 'u', hexDigits[r>>12], hexDigits[r>>8&0xf], hexDigits[r>>4&0xf], hexDigits[r&0xf])
		default:
			b = append(b, s[i:i+size]...)
		}
		i += size
	}
	return b
}
