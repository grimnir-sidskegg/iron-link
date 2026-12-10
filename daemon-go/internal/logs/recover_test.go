package logs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestRotationFailureRecovers: a rotation that cannot create its file (a
// read-only dir) leaves no open file; a later write — past the rate limit —
// opens one again, so file logging recovers without a restart.
func TestRotationFailureRecovers(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions enforced (non-root)")
	}
	dir := t.TempDir()
	clk := newClock()
	l := mustNew(t, Options{Dir: dir, Level: LevelDebug, MaxFileSize: 200, Now: clk.now})
	l.Infof("first %s", strings.Repeat("a", 100))

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o750) })
	clk.t = clk.t.Add(time.Second)
	l.Infof("second %s", strings.Repeat("b", 100)) // forces a rotation that fails
	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatal(err)
	}

	clk.t = clk.t.Add(time.Second) // inside the rate limit: not retried yet
	l.Infof("too early")
	clk.t = clk.t.Add(reopenInterval)
	l.Infof("third")

	var all string
	files, _ := l.Files()
	for _, f := range files {
		b, _ := os.ReadFile(filepath.Join(dir, f.Name))
		all += string(b)
	}
	if !strings.Contains(all, "INFO  daemon   third\n") {
		t.Fatalf("\"third\" did not reach a file after the dir became writable again:\n%s", all)
	}
	if strings.Contains(all, "too early") {
		t.Fatalf("a write inside the rate limit reopened a file:\n%s", all)
	}
	// History kept everything regardless.
	if h := l.History(10); h[len(h)-1].Message != "third" || len(h) != 4 {
		t.Fatalf("history = %+v", h)
	}
}

// cutLine is a formatted line cut after cut bytes (past the 40-byte header,
// so the piece alone would parse as a record).
func cutLine(t *testing.T, msg string, cut int) []byte {
	t.Helper()
	line := FormatLine(Entry{Time: newClock().t, Level: LevelInfo, Source: SourceDaemon, Message: msg})
	if cut <= 40 || cut >= len(line)-1 {
		t.Fatalf("cut %d is not inside the message of a %d-byte line", cut, len(line))
	}
	return line[:cut]
}

func fileLines(t *testing.T, l *Logger) []string {
	t.Helper()
	files, _ := l.Files()
	data, _ := os.ReadFile(filepath.Join(l.Dir(), files[len(files)-1].Name))
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func historyMessages(l *Logger) string {
	var got []string
	for _, e := range l.History(100) {
		got = append(got, e.Message)
	}
	return strings.Join(got, ",")
}

// TestPartialWriteNotGlued: after a write stopped mid-line (ENOSPC), the next
// line starts on a line of its own, so the file still parses line by line.
// The repaired piece is a terminated line again and seeds as a (truncated)
// record of its own.
func TestPartialWriteNotGlued(t *testing.T) {
	dir := t.TempDir()
	l := mustNew(t, Options{Dir: dir, Level: LevelDebug, Now: newClock().now})
	l.Infof("whole")
	// Simulate the short write the disk allowed, then the flag rotator.write
	// sets on n < len(line).
	l.mu.Lock()
	piece := cutLine(t, "a message that the disk cut off half way", 60)
	n, err := l.rot.f.Write(piece)
	if err != nil {
		t.Fatal(err)
	}
	l.rot.size += int64(n)
	l.rot.broken = true
	l.mu.Unlock()
	l.Infof("after")

	lines := fileLines(t, l)
	if len(lines) != 3 || lines[1] != string(piece) {
		t.Fatalf("file lines = %q, want whole / partial / after", lines)
	}
	if e, ok := ParseLine(lines[2]); !ok || e.Message != "after" {
		t.Fatalf("the line after a partial write does not parse: %q", lines[2])
	}
	l.Close()
	l2 := mustNew(t, Options{Dir: dir, Level: LevelDebug, Now: newClock().now})
	if got, want := historyMessages(l2), "whole,"+string(piece[40:])+",after"; got != want {
		t.Fatalf("seeded history = %q, want %q", got, want)
	}
}

// TestCutLineSurvivesRestart: a file a previous run left ending mid-line is
// continued with the next line on a fresh line, and the unterminated piece
// is not seeded (it is not a whole record).
func TestCutLineSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	l := mustNew(t, Options{Dir: dir, Level: LevelDebug, Now: newClock().now})
	l.Infof("whole")
	files, _ := l.Files()
	l.Close()
	piece := cutLine(t, "the last line before the crash, cut off", 64)
	f, err := os.OpenFile(filepath.Join(dir, files[0].Name), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(piece); err != nil {
		t.Fatal(err)
	}
	f.Close()

	l2 := mustNew(t, Options{Dir: dir, Level: LevelDebug, Now: newClock().now})
	if got := historyMessages(l2); got != "whole" {
		t.Fatalf("seeded history = %q, want only the whole line", got)
	}
	l2.Infof("first of the new run")
	lines := fileLines(t, l2)
	if len(lines) != 3 || lines[1] != string(piece) {
		t.Fatalf("file lines = %q, want whole / piece / new", lines)
	}
	if e, ok := ParseLine(lines[2]); !ok || e.Message != "first of the new run" {
		t.Fatalf("the new run's first line is glued or unparseable: %q", lines[2])
	}
}

// TestRepairNewlineCountsTowardSize: the repair newline is part of the size
// budget — a line that exactly fills the file without it rotates instead of
// overshooting by one byte.
func TestRepairNewlineCountsTowardSize(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	l := mustNew(t, Options{Dir: dir, Level: LevelDebug, MaxFileSize: 300, Now: clk.now})
	l.Infof("whole")
	l.mu.Lock()
	piece := cutLine(t, "cut off message", 50)
	n, _ := l.rot.f.Write(piece)
	l.rot.size += int64(n)
	l.rot.broken = true
	room := 300 - l.rot.size // exactly the next line's size without the repair byte
	l.mu.Unlock()
	l.Infof("%s", strings.Repeat("x", int(room)-41))
	files, _ := l.Files()
	for _, f := range files {
		if f.Size > 300 {
			t.Fatalf("%s is %d bytes, past the 300-byte cap", f.Name, f.Size)
		}
	}
	if len(files) != 2 {
		t.Fatalf("files = %+v, want a rotation", files)
	}
}

// TestReadChunkAfterClose: a closed logger has no files to serve; reading
// never falls back to a relative path.
func TestReadChunkAfterClose(t *testing.T) {
	dir := t.TempDir()
	l := mustNew(t, Options{Dir: dir, Level: LevelDebug, Now: newClock().now})
	l.Infof("x")
	files, _ := l.Files()
	l.Close()
	if _, err := l.ReadChunk(files[0].Name, 0); !errors.Is(err, ErrUnknownFile) {
		t.Fatalf("ReadChunk after Close = %v, want ErrUnknownFile", err)
	}
}

// TestForcefBypassesGate: a forced line is recorded at any gate, with the
// next seq.
func TestForcefBypassesGate(t *testing.T) {
	l := mustNew(t, Options{Level: LevelError})
	l.Infof("dropped")
	l.Forcef(LevelInfo, "kept %d", 1)
	h := l.History(10)
	if len(h) != 1 || h[0].Message != "kept 1" || h[0].Level != LevelInfo || h[0].Seq != 1 {
		t.Fatalf("history = %+v", h)
	}
}

// TestFilesSizeOfCurrentFile: log_files reports the bytes written so far for
// the file being appended to, from the rotator's own count, not from the
// file system (on Windows a directory entry's size lags an open file). The
// file is shrunk behind the logger's back to tell the two sources apart.
func TestFilesSizeOfCurrentFile(t *testing.T) {
	dir := t.TempDir()
	l := mustNew(t, Options{Dir: dir, Level: LevelDebug, MaxFileSize: 400, Now: newClock().now})
	defer l.Close()
	for i := range 12 {
		l.Infof("line %02d of the size test", i)
	}
	files, err := l.Files()
	if err != nil || len(files) < 2 {
		t.Fatalf("Files = %+v, %v; want a rotated set", files, err)
	}
	cur := files[len(files)-1]
	written, err := os.ReadFile(filepath.Join(dir, cur.Name))
	if err != nil {
		t.Fatal(err)
	}
	if cur.Size == 0 || cur.Size != int64(len(written)) {
		t.Fatalf("current file size %d, %d bytes written", cur.Size, len(written))
	}
	if err := os.Truncate(filepath.Join(dir, cur.Name), 0); err != nil {
		t.Fatal(err)
	}
	again, _ := l.Files()
	if got := again[len(again)-1].Size; got != int64(len(written)) {
		t.Fatalf("current file size after shrink = %d, want the tracked %d", got, len(written))
	}
	// Older files come from a fresh stat of the path.
	for _, f := range again[:len(again)-1] {
		st, err := os.Stat(filepath.Join(dir, f.Name))
		if err != nil || st.Size() != f.Size {
			t.Fatalf("%s: listed %d, stat %v %v", f.Name, f.Size, st, err)
		}
	}
}

// TestNonCanonicalNamesIgnored: a copied or foreign file whose name differs
// from a real one only by a zero suffix or leading zeros ("-0", "-01") is not
// a log file; it neither gets the current file's tracked size nor is listed.
func TestNonCanonicalNamesIgnored(t *testing.T) {
	for _, name := range []string{
		"daemon-20261210T101500Z.log", "daemon-20261210T101500Z-7.log",
	} {
		if _, ok := parseFileName(name); !ok {
			t.Errorf("parseFileName(%q) rejected a canonical name", name)
		}
	}
	for _, name := range []string{
		"daemon-20261210T101500Z-0.log", "daemon-20261210T101500Z-01.log", "daemon-20261210T101500Z-001.log",
	} {
		if _, ok := parseFileName(name); ok {
			t.Errorf("parseFileName(%q) accepted a non-canonical name", name)
		}
	}

	dir := t.TempDir()
	l := mustNew(t, Options{Dir: dir, Level: LevelDebug, MaxFileSize: 200, Now: newClock().now})
	defer l.Close()
	for i := range 6 {
		l.Infof("line %d %s", i, strings.Repeat("x", 40))
	}
	files, _ := l.Files()
	cur := files[len(files)-1]
	base := strings.TrimSuffix(cur.Name, fileSuffix)
	if cur.key.n > 0 {
		base = fileName(fileKey{t: cur.key.t})
		base = strings.TrimSuffix(base, fileSuffix) + "-0" + strconv.Itoa(cur.key.n)
	} else {
		base += "-0"
	}
	if err := os.WriteFile(filepath.Join(dir, base+fileSuffix), []byte("zz\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	again, _ := l.Files()
	for _, f := range again {
		if f.Name == base+fileSuffix {
			t.Fatalf("copy %s listed as a log file (size %d)", f.Name, f.Size)
		}
		st, err := os.Stat(filepath.Join(dir, f.Name))
		if err != nil || st.Size() != f.Size {
			t.Fatalf("%s: listed %d, stat %v %v", f.Name, f.Size, st, err)
		}
	}
}
