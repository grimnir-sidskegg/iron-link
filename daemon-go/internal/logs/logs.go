// Package logs is the daemon's single log stream. Every line the daemon
// records — its own status lines, sing-box's, xray's — passes through one
// Logger: a level gate (settings.log_level, changed live), then a sequence
// number, an in-memory ring (the GUI's history), the rotating files on disk
// (the downloadable log), an optional terminal/journal tee, and the live sink
// (the subscribers' log events). A line under the level gate is dropped
// before any of these and gets no sequence number, so a gap in the sequence
// a client sees always means lines it missed, never lines that were filtered.
package logs

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Level is a line's severity, ordered from the most to the least severe: a
// gate at Level L records every line at L or more severe.
type Level int32

const (
	LevelError Level = iota
	LevelWarn
	LevelInfo
	LevelDebug
)

// String is the wire / settings name of the level.
func (l Level) String() string {
	switch l {
	case LevelError:
		return "error"
	case LevelWarn:
		return "warn"
	case LevelInfo:
		return "info"
	case LevelDebug:
		return "debug"
	}
	return "info"
}

// label is the level as written in the files: upper case, at most 5 chars.
func (l Level) label() string { return strings.ToUpper(l.String()) }

// ParseLevel maps a settings / wire name to a Level. "warning" is accepted
// as an alias of "warn".
func ParseLevel(s string) (Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "error":
		return LevelError, nil
	case "warn", "warning":
		return LevelWarn, nil
	case "info":
		return LevelInfo, nil
	case "debug":
		return LevelDebug, nil
	}
	return LevelInfo, fmt.Errorf("unknown log level %q", s)
}

// The sources a line can come from.
const (
	SourceDaemon  = "daemon"
	SourceSingBox = "sing-box"
	SourceXray    = "xray"
)

// Entry is one recorded line. Seq is unique and increasing within one daemon
// run (seeded history from an earlier run is renumbered at start).
type Entry struct {
	Seq     uint64
	Time    time.Time
	Level   Level
	Source  string
	Message string
}

// Defaults of Options.
const (
	DefaultRingSize    = 5000
	DefaultMaxFileSize = 5 << 20
	DefaultMaxFiles    = 4
)

// Options configures New.
type Options struct {
	// Dir is the directory of the rotating files; "" keeps the logger
	// memory-only. The caller creates and secures it (see the daemon's log
	// dir resolution); New only opens files inside it.
	Dir string
	// Level is the initial gate.
	Level Level
	// Tee, when non-nil, receives every recorded line in the file format
	// (the terminal or the journal; never a redirected file).
	Tee io.Writer
	// RingSize is the in-memory history length (default DefaultRingSize).
	RingSize int
	// MaxFileSize is the rotation threshold in bytes (default
	// DefaultMaxFileSize); MaxFiles the number of files kept, the current
	// one included (default DefaultMaxFiles).
	MaxFileSize int64
	MaxFiles    int
	// Now is the clock (tests); nil = time.Now.
	Now func() time.Time
}

// Logger is the daemon's log stream. The zero value is not usable; build one
// with New. A nil *Logger is a valid no-op logger.
type Logger struct {
	level atomic.Int32
	now   func() time.Time

	mu      sync.Mutex
	seq     uint64
	ring    []Entry // circular, len == cap once full
	ringCap int
	head    int // index of the oldest entry once the ring is full
	rot     *rotator
	tee     io.Writer
	sink    func(Entry)
	fileErr bool // a file write failure was already reported
}

// New builds a Logger. With a Dir it opens (or creates) the newest file there
// and seeds the ring from the tail of the existing files, so history survives
// a restart; an error means the directory is unusable and nothing was opened —
// the caller may retry with another directory or pass Dir "" for memory only.
func New(opts Options) (*Logger, error) {
	l := &Logger{now: opts.Now, tee: opts.Tee, ringCap: opts.RingSize}
	if l.now == nil {
		l.now = time.Now
	}
	if l.ringCap <= 0 {
		l.ringCap = DefaultRingSize
	}
	l.ring = make([]Entry, 0, l.ringCap)
	l.level.Store(int32(opts.Level))
	if opts.Dir == "" {
		return l, nil
	}
	maxSize, maxFiles := opts.MaxFileSize, opts.MaxFiles
	if maxSize <= 0 {
		maxSize = DefaultMaxFileSize
	}
	if maxFiles <= 0 {
		maxFiles = DefaultMaxFiles
	}
	rot, err := openRotator(opts.Dir, maxSize, maxFiles, l.now)
	if err != nil {
		return nil, err
	}
	l.rot = rot
	for _, e := range seedEntries(opts.Dir, l.ringCap) {
		l.seq++
		e.Seq = l.seq
		l.push(e)
	}
	return l, nil
}

// Dir is the directory of the rotating files, "" for a memory-only logger.
func (l *Logger) Dir() string {
	if l == nil || l.rot == nil {
		return ""
	}
	return l.rot.dir
}

// SetLevel changes the gate; it applies to the next line.
func (l *Logger) SetLevel(lvl Level) {
	if l != nil {
		l.level.Store(int32(lvl))
	}
}

// Level is the current gate.
func (l *Logger) Level() Level {
	if l == nil {
		return LevelInfo
	}
	return Level(l.level.Load())
}

// Enabled reports whether a line at lvl would be recorded. Producers with
// costly formatting check it first.
func (l *Logger) Enabled(lvl Level) bool {
	return l != nil && lvl <= Level(l.level.Load())
}

// SetSink installs the live sink, called for every recorded entry in sequence
// order with the logger's lock held: it must be cheap, must not block and must
// never log (the daemon's sink is a non-blocking hub broadcast).
func (l *Logger) SetSink(sink func(Entry)) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.sink = sink
	l.mu.Unlock()
}

// Log records one line from source at lvl (dropped under the gate).
func (l *Logger) Log(lvl Level, source, message string) {
	if !l.Enabled(lvl) {
		return
	}
	l.record(l.now(), lvl, source, message)
}

// Errorf, Warnf, Infof and Debugf record a daemon line.
func (l *Logger) Errorf(format string, args ...any) { l.logf(LevelError, format, args...) }
func (l *Logger) Warnf(format string, args ...any)  { l.logf(LevelWarn, format, args...) }
func (l *Logger) Infof(format string, args ...any)  { l.logf(LevelInfo, format, args...) }
func (l *Logger) Debugf(format string, args ...any) { l.logf(LevelDebug, format, args...) }

// Forcef records a daemon line at lvl WHATEVER the gate: for the few lines
// a log must always carry to be readable at all — the start and stop lines,
// and a settings change (which may itself be the gate moving). Seq stays
// contiguous: a forced line is an ordinary recorded line.
func (l *Logger) Forcef(lvl Level, format string, args ...any) {
	if l == nil {
		return
	}
	l.record(l.now(), lvl, SourceDaemon, fmt.Sprintf(format, args...))
}

func (l *Logger) logf(lvl Level, format string, args ...any) {
	if !l.Enabled(lvl) {
		return
	}
	l.record(l.now(), lvl, SourceDaemon, fmt.Sprintf(format, args...))
}

func (l *Logger) record(ts time.Time, lvl Level, source, message string) {
	e := Entry{Time: ts.UTC(), Level: lvl, Source: source, Message: Clean(message)}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	e.Seq = l.seq
	l.push(e)
	if l.rot != nil || l.tee != nil {
		line := FormatLine(e)
		if l.rot != nil {
			if err := l.rot.write(line); err != nil && !l.fileErr {
				l.fileErr = true
				fmt.Fprintf(os.Stderr, "iron-link-daemon: log file write failed (further failures are not reported): %v\n", err)
			}
		}
		if l.tee != nil {
			_, _ = l.tee.Write(line)
		}
	}
	if l.sink != nil {
		l.sink(e)
	}
}

// push appends e to the ring. Callers hold mu (or own l exclusively).
func (l *Logger) push(e Entry) {
	if len(l.ring) < l.ringCap {
		l.ring = append(l.ring, e)
		return
	}
	l.ring[l.head] = e
	l.head = (l.head + 1) % l.ringCap
}

// History returns up to limit of the most recent entries, oldest first.
func (l *Logger) History(limit int) []Entry {
	if l == nil || limit <= 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	n := min(limit, len(l.ring))
	out := make([]Entry, 0, n)
	start := len(l.ring) - n // logical index of the first returned entry
	for i := start; i < len(l.ring); i++ {
		out = append(out, l.ring[(l.head+i)%len(l.ring)])
	}
	return out
}

// Close closes the current file. Lines recorded afterwards still reach the
// ring, the tee and the sink.
func (l *Logger) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rot == nil {
		return nil
	}
	err := l.rot.close()
	l.rot = nil
	return err
}

// timeLayout is the line timestamp: RFC 3339, UTC, millisecond precision —
// always 24 bytes, which the line parser relies on.
const timeLayout = "2006-01-02T15:04:05.000Z"

// FormatLine renders an entry as one file line:
//
//	<ts> <LEVEL padded to 5> <source padded to 8> <message>\n
func FormatLine(e Entry) []byte {
	var b strings.Builder
	b.Grow(len(e.Message) + 42)
	b.WriteString(e.Time.UTC().Format(timeLayout))
	b.WriteByte(' ')
	b.WriteString(fmt.Sprintf("%-5s", e.Level.label()))
	b.WriteByte(' ')
	b.WriteString(fmt.Sprintf("%-8s", e.Source))
	b.WriteByte(' ')
	b.WriteString(e.Message)
	b.WriteByte('\n')
	return []byte(b.String())
}

// ParseLine is FormatLine's inverse (without the trailing newline); ok is
// false for a line in any other shape.
func ParseLine(line string) (Entry, bool) {
	line = strings.TrimRight(line, "\r\n")
	if len(line) < 40 || line[24] != ' ' || line[30] != ' ' || line[39] != ' ' {
		return Entry{}, false
	}
	ts, err := time.Parse(timeLayout, line[:24])
	if err != nil {
		return Entry{}, false
	}
	lvl, err := ParseLevel(strings.TrimSpace(line[25:30]))
	if err != nil {
		return Entry{}, false
	}
	source := strings.TrimSpace(line[31:39])
	if source == "" {
		return Entry{}, false
	}
	return Entry{Time: ts.UTC(), Level: lvl, Source: source, Message: line[40:]}, true
}

// ansiRE matches the terminal escape sequences cores put in their lines:
// CSI sequences (colors) and the two-byte ESC forms.
var ansiRE = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b[@-Z\\-_]`)

// StripANSI removes terminal escape sequences.
func StripANSI(s string) string {
	if !strings.ContainsRune(s, 0x1b) {
		return s
	}
	return ansiRE.ReplaceAllString(s, "")
}

// lineSep joins the lines of a multi-line message into one.
const lineSep = " | "

// Clean makes message one valid-UTF-8 line without escape sequences: ANSI
// sequences are removed, line breaks become " | ", other control characters a
// space, trailing whitespace is dropped. Every recorded message is cleaned,
// so every file line is exactly one line and the files are valid UTF-8 (the
// byte offsets of log_read stay exact).
func Clean(message string) string {
	message = StripANSI(message)
	if !utf8.ValidString(message) {
		message = strings.ToValidUTF8(message, "�")
	}
	message = strings.TrimRight(message, " \t\r\n")
	clean := true
	for i := 0; i < len(message); i++ {
		if c := message[i]; c < 0x20 || c == 0x7f {
			clean = false
			break
		}
	}
	if clean {
		return message
	}
	message = strings.ReplaceAll(message, "\r\n", "\n")
	var b strings.Builder
	b.Grow(len(message) + 8)
	for _, r := range message {
		switch {
		case r == '\n' || r == '\r':
			b.WriteString(lineSep)
		case r < 0x20 || r == 0x7f:
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
