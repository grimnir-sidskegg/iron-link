package logs

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// fakeClock is a settable clock for file names and line timestamps.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func newClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 10, 10, 15, 0, 123_000_000, time.UTC)}
}

func mustNew(t *testing.T, opts Options) *Logger {
	t.Helper()
	l, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// TestLevelGate: lines under the gate are not recorded anywhere and get no
// seq (so a seq gap only ever means a missed line); SetLevel applies live.
func TestLevelGate(t *testing.T) {
	var tee bytes.Buffer
	var sunk []Entry
	dir := t.TempDir()
	l := mustNew(t, Options{Dir: dir, Level: LevelInfo, Tee: &tee})
	l.SetSink(func(e Entry) { sunk = append(sunk, e) })

	l.Debugf("debug 1")
	l.Infof("info 1")
	l.Log(LevelWarn, SourceXray, "warn 1")
	l.Log(LevelDebug, SourceSingBox, "debug 2")
	l.SetLevel(LevelError)
	l.Infof("info 2")
	l.Warnf("warn 2")
	l.Errorf("error 1")
	l.SetLevel(LevelDebug)
	l.Debugf("debug 3")

	want := []string{"1 info daemon info 1", "2 warn xray warn 1", "3 error daemon error 1", "4 debug daemon debug 3"}
	var got []string
	for _, e := range l.History(100) {
		got = append(got, fmt.Sprintf("%d %s %s %s", e.Seq, e.Level, e.Source, e.Message))
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(sunk) != 4 || sunk[3].Seq != 4 {
		t.Fatalf("sink got %+v, want the 4 recorded entries", sunk)
	}
	if n := strings.Count(tee.String(), "\n"); n != 4 {
		t.Fatalf("tee got %d lines, want 4:\n%s", n, tee.String())
	}
	files, _ := l.Files()
	if len(files) != 1 {
		t.Fatalf("files = %+v", files)
	}
	data, _ := os.ReadFile(filepath.Join(dir, files[0].Name))
	if string(data) != tee.String() {
		t.Fatalf("file and tee differ:\n%s\n---\n%s", data, tee.String())
	}
	if strings.Contains(string(data), "info 2") || strings.Contains(string(data), "debug 1") {
		t.Fatalf("a filtered line reached the file:\n%s", data)
	}
}

// TestFormatParseRoundTrip: the file line format and its parser agree, and
// a message is always one clean line.
func TestFormatParseRoundTrip(t *testing.T) {
	e := Entry{Time: time.Date(2026, 12, 10, 10, 15, 0, 123_456_789, time.UTC), Level: LevelInfo, Source: SourceDaemon,
		Message: `activate: profile "Home" node "node-a"`}
	line := string(FormatLine(e))
	if want := "2026-12-10T10:15:00.123Z INFO  daemon   activate: profile \"Home\" node \"node-a\"\n"; line != want {
		t.Fatalf("line = %q, want %q", line, want)
	}
	back, ok := ParseLine(line)
	if !ok || back.Level != e.Level || back.Source != e.Source || back.Message != e.Message || !back.Time.Equal(e.Time.Truncate(time.Millisecond)) {
		t.Fatalf("parsed %+v, ok=%v", back, ok)
	}
	sb := string(FormatLine(Entry{Time: e.Time, Level: LevelError, Source: SourceSingBox, Message: "x"}))
	if !strings.HasPrefix(sb, "2026-12-10T10:15:00.123Z ERROR sing-box x") {
		t.Fatalf("line = %q", sb)
	}
	for _, bad := range []string{"", "garbage", "2026-12-10T10:15:00.123Z NOPE  daemon   x"} {
		if _, ok := ParseLine(bad); ok {
			t.Errorf("ParseLine(%q) accepted", bad)
		}
	}

	cases := map[string]string{
		"a\nb\r\nc":          "a | b | c",
		"trailing\n":         "trailing",
		"\x1b[31mred\x1b[0m": "red",
		"tab\there\x00nul":   "tab here nul",
		"bad \xff utf8":      "bad � utf8",
		"unicode ok — café €5, 日本語 🙂": "unicode ok — café €5, 日本語 🙂",
	}
	for in, want := range cases {
		if got := Clean(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestRotation: a file rolls over before the next line would push it past
// MaxFileSize, names stay stable and strictly ordered (a suffix within one
// second), and only MaxFiles files are kept — the oldest deleted.
func TestRotation(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	l := mustNew(t, Options{Dir: dir, Level: LevelDebug, MaxFileSize: 400, MaxFiles: 4, Now: clk.now})
	msg := strings.Repeat("x", 60) // each line is 40 + 60 + 1 = 101 bytes: 3 lines per file

	var created []string
	note := func() {
		files, _ := l.Files()
		last := files[len(files)-1].Name
		if len(created) == 0 || created[len(created)-1] != last {
			created = append(created, last)
		}
	}
	for i := range 3 * 7 {
		if i%3 == 0 && i > 0 && i%6 == 0 {
			clk.t = clk.t.Add(time.Second) // some rotations share a second, some do not
		}
		l.Infof("%s", msg)
		note()
	}
	if len(created) != 7 {
		t.Fatalf("created %d files (%v), want 7", len(created), created)
	}
	files, err := l.Files()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Name)
		if f.Size > 400 {
			t.Errorf("%s is %d bytes, past the 400-byte cap", f.Name, f.Size)
		}
	}
	if want := created[3:]; strings.Join(names, " ") != strings.Join(want, " ") {
		t.Fatalf("kept %v, want the newest 4 of %v", names, created)
	}
	// Names are unique and their order is creation order.
	seen := map[string]bool{}
	for i, n := range created {
		if seen[n] {
			t.Fatalf("name %s reused", n)
		}
		seen[n] = true
		if !fileNameRE.MatchString(n) {
			t.Fatalf("name %q does not match the file pattern", n)
		}
		if i > 0 {
			a, _ := parseFileName(created[i-1])
			b, _ := parseFileName(n)
			if !a.less(b) {
				t.Fatalf("%s does not sort after %s", n, created[i-1])
			}
		}
	}
	if !strings.Contains(strings.Join(created, " "), "Z-1.log") {
		t.Fatalf("no same-second disambiguator among %v", created)
	}
	// A foreign file in the directory is neither listed nor pruned.
	if err := os.WriteFile(filepath.Join(dir, "crash.log"), []byte("panic"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		l.Infof("%s", msg)
	}
	if _, err := os.Stat(filepath.Join(dir, "crash.log")); err != nil {
		t.Fatalf("crash.log was touched: %v", err)
	}
	files, _ = l.Files()
	if len(files) != 4 {
		t.Fatalf("%d files after more rotations, want 4", len(files))
	}
}

// TestReopenContinuesAndSeeds: a restarted logger appends to the newest file
// when it has room, and seeds its history from the existing files (oldest
// first, renumbered), the live lines continuing the sequence.
func TestReopenContinuesAndSeeds(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	l := mustNew(t, Options{Dir: dir, Level: LevelDebug, MaxFileSize: 1000, Now: clk.now})
	for i := range 25 {
		l.Log(LevelWarn, SourceXray, fmt.Sprintf("line %02d", i))
	}
	before, _ := l.Files()
	l.Close()

	clk.t = clk.t.Add(time.Hour)
	l2 := mustNew(t, Options{Dir: dir, Level: LevelDebug, MaxFileSize: 1000, RingSize: 10, Now: clk.now})
	hist := l2.History(100)
	if len(hist) != 10 {
		t.Fatalf("seeded %d entries, want the ring's 10", len(hist))
	}
	for i, e := range hist {
		if e.Seq != uint64(i+1) || e.Message != fmt.Sprintf("line %02d", 15+i) || e.Level != LevelWarn || e.Source != SourceXray {
			t.Fatalf("seeded[%d] = %+v", i, e)
		}
	}
	l2.Infof("live")
	hist = l2.History(1)
	if hist[0].Seq != 11 || hist[0].Message != "live" {
		t.Fatalf("live entry = %+v, want seq 11", hist[0])
	}
	after, _ := l2.Files()
	if after[len(after)-1].Name != before[len(before)-1].Name {
		t.Fatalf("restart started %s instead of continuing %s", after[len(after)-1].Name, before[len(before)-1].Name)
	}
}

// TestHistoryLimit: History returns the most recent lines, oldest first,
// across the ring's wrap.
func TestHistoryLimit(t *testing.T) {
	l := mustNew(t, Options{Level: LevelDebug, RingSize: 5})
	for i := range 12 {
		l.Infof("m%d", i)
	}
	var got []string
	for _, e := range l.History(3) {
		got = append(got, e.Message)
	}
	if strings.Join(got, ",") != "m9,m10,m11" {
		t.Fatalf("History(3) = %v", got)
	}
	if n := len(l.History(100)); n != 5 {
		t.Fatalf("History(100) = %d entries, want the ring's 5", n)
	}
	if l.History(0) != nil {
		t.Fatal("History(0) must be empty")
	}
	var nilLogger *Logger
	nilLogger.Infof("no panic")
	if nilLogger.History(5) != nil || nilLogger.Dir() != "" {
		t.Fatal("a nil logger must be a no-op")
	}
}

// TestReadChunk: chunks are cut at a line break, never split a UTF-8
// character (a single over-long line is cut at a character boundary), report
// byte offsets, and only listed names are readable.
func TestReadChunk(t *testing.T) {
	dir := t.TempDir()
	l := mustNew(t, Options{Dir: dir, Level: LevelDebug, Now: newClock().now})
	for i := range 10 {
		l.Infof("line %d café-€-日本-%d.example.com 🙂", i, i)
	}
	files, _ := l.Files()
	name := files[0].Name
	full, _ := os.ReadFile(filepath.Join(dir, name))

	// Whole file in small chunks: reassembles exactly, every chunk ends at a
	// line break except possibly the last.
	var got []byte
	var off int64
	for {
		c, err := l.readChunk(name, off, 150)
		if err != nil {
			t.Fatal(err)
		}
		if c.Offset != off || c.NextOffset != off+int64(len(c.Data)) || c.Name != name {
			t.Fatalf("chunk bookkeeping off: %+v", c)
		}
		if !c.EOF && !strings.HasSuffix(c.Data, "\n") {
			t.Fatalf("a non-final chunk does not end at a line break: %q", c.Data)
		}
		got = append(got, c.Data...)
		off = c.NextOffset
		if c.EOF {
			break
		}
	}
	if !bytes.Equal(got, full) {
		t.Fatalf("reassembled file differs")
	}
	// Reading at EOF: empty, eof.
	if c, err := l.readChunk(name, int64(len(full)), 150); err != nil || !c.EOF || c.Data != "" {
		t.Fatalf("read at EOF = %+v, %v", c, err)
	}
	// Past the end, negative: errors.
	if _, err := l.readChunk(name, int64(len(full))+1, 150); err == nil {
		t.Fatal("read past EOF accepted")
	}
	if _, err := l.readChunk(name, -1, 150); err == nil {
		t.Fatal("negative offset accepted")
	}
	// Names: only listed files.
	for _, bad := range []string{"", "../" + name, "/etc/passwd", filepath.Join(dir, name), "crash.log", "daemon-20200101T000000Z.log", `..\` + name} {
		if _, err := l.ReadChunk(bad, 0); !errors.Is(err, ErrUnknownFile) {
			t.Errorf("ReadChunk(%q) = %v, want ErrUnknownFile", bad, err)
		}
	}
}

// TestCutChunkLongLine: a single line longer than the chunk is cut at a
// UTF-8 character boundary.
func TestCutChunkLongLine(t *testing.T) {
	line := strings.Repeat("é", 100)    // 2 bytes each
	for n := utf8.UTFMax; n < 40; n++ { // real chunks are 1 MiB; below UTFMax progress wins over the cut
		buf := []byte(line)[:n]
		out := cutChunk(buf)
		if !utf8.Valid(out) || len(out) == 0 {
			t.Fatalf("cutChunk of %d bytes = %q (len %d)", n, out, len(out))
		}
		if n%2 == 1 && len(out) != n-1 {
			t.Fatalf("cutChunk of %d bytes kept %d", n, len(out))
		}
	}
	three := []byte("日本語日本語")[:7] // 2 full chars + 1 byte of the third
	if out := cutChunk(three); string(out) != "日本" {
		t.Fatalf("cutChunk = %q, want 日本", out)
	}
	if out := cutChunk([]byte("a\nbc")); string(out) != "a\n" {
		t.Fatalf("cutChunk = %q, want the line", out)
	}
}

// TestReadChunkDefaultCap: a file larger than MaxChunk is read in chunks of at
// most MaxChunk bytes.
func TestReadChunkDefaultCap(t *testing.T) {
	dir := t.TempDir()
	l := mustNew(t, Options{Dir: dir, Level: LevelDebug, Now: newClock().now})
	msg := strings.Repeat("z", 1000)
	for range 1500 { // ~1.5 MB
		l.Infof("%s", msg)
	}
	files, _ := l.Files()
	c, err := l.ReadChunk(files[0].Name, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Data) > MaxChunk || c.EOF || !strings.HasSuffix(c.Data, "\n") {
		t.Fatalf("first chunk: %d bytes, eof=%v", len(c.Data), c.EOF)
	}
	c2, err := l.ReadChunk(files[0].Name, c.NextOffset)
	if err != nil || !c2.EOF || c.NextOffset+int64(len(c2.Data)) != files[0].Size {
		t.Fatalf("second chunk: %+v, %v", c2.NextOffset, err)
	}
}
