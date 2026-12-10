package logs

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"
)

// File naming: daemon-<UTC start, second precision>[-<n>].log. A name is
// fixed for the file's whole life (rotation never renames), so a client
// downloading a file chunk by chunk is not shifted by a rotation in between;
// the -<n> suffix disambiguates rotations within one second. Only canonical
// names are log files: a suffix is 1 or more without leading zeros, so no two
// names share a key.
const (
	filePrefix     = "daemon-"
	fileSuffix     = ".log"
	fileTimeLayout = "20060102T150405Z"
)

var fileNameRE = regexp.MustCompile(`^daemon-(\d{8}T\d{6}Z)(?:-([1-9]\d{0,5}))?\.log$`)

// fileKey orders log files by creation: the start second, then the suffix.
type fileKey struct {
	t time.Time
	n int
}

func (a fileKey) less(b fileKey) bool {
	if !a.t.Equal(b.t) {
		return a.t.Before(b.t)
	}
	return a.n < b.n
}

func parseFileName(name string) (fileKey, bool) {
	m := fileNameRE.FindStringSubmatch(name)
	if m == nil {
		return fileKey{}, false
	}
	t, err := time.Parse(fileTimeLayout, m[1])
	if err != nil {
		return fileKey{}, false
	}
	n := 0
	if m[2] != "" {
		n, _ = strconv.Atoi(m[2])
	}
	return fileKey{t: t, n: n}, true
}

func fileName(k fileKey) string {
	name := filePrefix + k.t.UTC().Format(fileTimeLayout)
	if k.n > 0 {
		name += "-" + strconv.Itoa(k.n)
	}
	return name + fileSuffix
}

// FileInfo is one log file as listed for download.
type FileInfo struct {
	Name string
	Size int64
	key  fileKey
}

// listFiles returns the log files in dir, oldest first. Other files (the
// crash/stderr captures, foreign files) are ignored.
func listFiles(dir string) ([]FileInfo, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []FileInfo
	for _, de := range ents {
		if !de.Type().IsRegular() {
			continue
		}
		k, ok := parseFileName(de.Name())
		if !ok {
			continue
		}
		// os.Stat, not de.Info: on Windows the directory entry's size lags
		// for a file open for append (NTFS updates it lazily).
		info, err := os.Stat(filepath.Join(dir, de.Name()))
		if err != nil {
			continue // removed meanwhile
		}
		out = append(out, FileInfo{Name: de.Name(), Size: info.Size(), key: k})
	}
	slices.SortFunc(out, func(a, b FileInfo) int {
		switch {
		case a.key.less(b.key):
			return -1
		case b.key.less(a.key):
			return 1
		}
		return 0
	})
	return out, nil
}

// fileMode is the log files' permission: the logs carry the user's browsing
// history (domains), so only root and the daemon's group read them; clients
// download through the daemon, never from the files.
const fileMode = 0o640

// rotator appends to the newest file and starts a new one when the next line
// would push it past maxSize, keeping at most maxFiles files.
type rotator struct {
	dir      string
	maxSize  int64
	maxFiles int
	now      func() time.Time

	f *os.File
	// name is the exact file name f was opened under; key is parsed from it.
	name string
	key  fileKey
	size int64
	// lastTry is when a file was last (re)opened after a failure; a nil f is
	// retried at most every reopenInterval, so a full or read-only disk does
	// not cost a create attempt per line.
	lastTry time.Time
	// broken: a write stopped mid-line (e.g. ENOSPC); the next line starts
	// with a line break so it is not glued onto the partial one.
	broken bool
}

// reopenInterval rate-limits re-opening a file after a failure.
const reopenInterval = 3 * time.Second

// openRotator continues the newest file in dir when it has room, else starts
// a new one.
func openRotator(dir string, maxSize int64, maxFiles int, now func() time.Time) (*rotator, error) {
	r := &rotator{dir: dir, maxSize: maxSize, maxFiles: maxFiles, now: now}
	files, err := listFiles(dir)
	if err != nil {
		return nil, err
	}
	if n := len(files); n > 0 && files[n-1].Size < maxSize {
		last := files[n-1]
		path := filepath.Join(dir, last.Name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, fileMode)
		if err == nil {
			r.f, r.name, r.key, r.size = f, last.Name, last.key, last.Size
			// A previous run may have stopped mid-line (a short write, a
			// crash): the next line must not be glued onto it.
			r.broken = last.Size > 0 && !endsWithNewline(path, last.Size)
			r.prune()
			return r, nil
		}
	}
	if err := r.startFile(files); err != nil {
		return nil, err
	}
	r.prune()
	return r, nil
}

// startFile creates the next file: named for now, or — when the clock reads
// at or before the newest existing file (same second, or a clock step back) —
// for the newest file's second with the next suffix, so names stay strictly
// increasing in creation order.
func (r *rotator) startFile(files []FileInfo) error {
	k := fileKey{t: r.now().UTC().Truncate(time.Second)}
	newest := r.key
	if n := len(files); n > 0 && newest.less(files[n-1].key) {
		newest = files[n-1].key
	}
	if !newest.t.IsZero() && !newest.less(k) {
		k = fileKey{t: newest.t, n: newest.n + 1}
	}
	for range 100 {
		f, err := os.OpenFile(filepath.Join(r.dir, fileName(k)), os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, fileMode)
		if errors.Is(err, os.ErrExist) {
			k.n++
			continue
		}
		if err != nil {
			return err
		}
		_ = f.Chmod(fileMode) // the umask may have narrowed it; never widen past fileMode
		r.f, r.name, r.key, r.size = f, fileName(k), k, 0
		return nil
	}
	return fmt.Errorf("logs: no free file name in %s", r.dir)
}

func (r *rotator) write(line []byte) error {
	if r.f == nil {
		// A failed rotation (or start) left no file: retry, rate-limited.
		now := r.now()
		if !r.lastTry.IsZero() && now.Sub(r.lastTry) < reopenInterval {
			return errors.New("logs: no open file")
		}
		r.lastTry = now
		files, _ := listFiles(r.dir)
		if err := r.startFile(files); err != nil {
			return err
		}
		r.prune()
	}
	// The repair newline of a cut-off line counts toward the size too.
	need := int64(len(line))
	if r.broken && r.size > 0 {
		need++
	}
	if r.size > 0 && r.size+need > r.maxSize {
		if err := r.rotate(); err != nil {
			return err
		}
	}
	if r.broken {
		// Terminate the partial line first (a fresh file needs nothing).
		if r.size > 0 {
			n, err := r.f.Write([]byte{'\n'})
			r.size += int64(n)
			if err != nil {
				return err
			}
		}
		r.broken = false
	}
	n, err := r.f.Write(line)
	r.size += int64(n)
	if err != nil && n > 0 && n < len(line) {
		r.broken = true
	}
	return err
}

func (r *rotator) rotate() error {
	_ = r.f.Close()
	r.f = nil
	r.broken = false
	r.lastTry = r.now()
	files, _ := listFiles(r.dir)
	if err := r.startFile(files); err != nil {
		return err
	}
	r.prune()
	return nil
}

// prune deletes the oldest files beyond maxFiles (never the current one). A
// file that cannot be removed now (open by a reader on Windows) is retried at
// the next rotation.
func (r *rotator) prune() {
	files, err := listFiles(r.dir)
	if err != nil {
		return
	}
	for i := 0; len(files)-i > r.maxFiles; i++ {
		if files[i].Name == r.name {
			continue
		}
		_ = os.Remove(filepath.Join(r.dir, files[i].Name))
	}
}

func (r *rotator) close() error {
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

// seedEntries parses the newest existing files back into entries (oldest
// first, at most limit) — the history a restarted daemon starts with.
func seedEntries(dir string, limit int) []Entry {
	files, err := listFiles(dir)
	if err != nil {
		return nil
	}
	var chunks [][]Entry // newest file first
	total := 0
	for i := len(files) - 1; i >= 0 && total < limit; i-- {
		es := parseFile(filepath.Join(dir, files[i].Name))
		if len(es) > limit-total {
			es = es[len(es)-(limit-total):]
		}
		chunks = append(chunks, es)
		total += len(es)
	}
	out := make([]Entry, 0, total)
	for i := len(chunks) - 1; i >= 0; i-- {
		out = append(out, chunks[i]...)
	}
	return out
}

func parseFile(path string) []Entry {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Entry
	rd := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			// A final piece without its line break is a line cut off mid-write
			// (a short write, a crash): not a record.
			break
		}
		if e, ok := ParseLine(line); ok {
			out = append(out, e)
		}
	}
	return out
}

// endsWithNewline reports whether the file's last byte (at size-1) is a line
// break; an unreadable file counts as cut off.
func endsWithNewline(path string, size int64) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var b [1]byte
	if _, err := f.ReadAt(b[:], size-1); err != nil {
		return false
	}
	return b[0] == '\n'
}

// Files lists the downloadable log files, oldest first.
func (l *Logger) Files() ([]FileInfo, error) {
	if l == nil {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rot == nil {
		return nil, nil
	}
	files, err := listFiles(l.rot.dir)
	if err != nil {
		return nil, err
	}
	// The file being appended to reports the rotator's own count: even a
	// fresh stat may lag the writes on some file systems, and every byte
	// counted here has been written (the lock is held).
	if r := l.rot; r.f != nil {
		for i := range files {
			if files[i].Name == r.name {
				files[i].Size = r.size
			}
		}
	}
	return files, nil
}

// MaxChunk bounds the data of one ReadChunk: far below the IPC frame limit
// even when every byte needs JSON escaping.
const MaxChunk = 1 << 20

// Chunk is one ReadChunk result. NextOffset is the byte offset to continue
// from; EOF reports that it reached the file's size at the time of the read.
type Chunk struct {
	Name       string
	Offset     int64
	NextOffset int64
	EOF        bool
	Data       string
}

// ErrUnknownFile is returned for a name that is not a current log file (never
// one, rotated away meanwhile, or not a plain log file name at all).
var ErrUnknownFile = errors.New("no such log file")

// ReadChunk reads up to MaxChunk bytes of the named file from offset, cut at
// the last line break (a single longer line is cut at a UTF-8 character
// boundary instead). The name must be one Files lists: anything else — a
// path, a rotated-away file — is ErrUnknownFile.
func (l *Logger) ReadChunk(name string, offset int64) (Chunk, error) {
	return l.readChunk(name, offset, MaxChunk)
}

func (l *Logger) readChunk(name string, offset int64, maxBytes int) (Chunk, error) {
	if offset < 0 {
		return Chunk{}, fmt.Errorf("negative offset %d", offset)
	}
	// The directory and the listing come from one look under the lock: a
	// Close in between must not turn the open into a relative path.
	if l == nil {
		return Chunk{}, fmt.Errorf("%w: %q", ErrUnknownFile, name)
	}
	l.mu.Lock()
	dir := ""
	var files []FileInfo
	var err error
	if l.rot != nil {
		dir = l.rot.dir
		files, err = listFiles(dir)
	}
	l.mu.Unlock()
	if err != nil {
		return Chunk{}, err
	}
	if dir == "" || !slices.ContainsFunc(files, func(f FileInfo) bool { return f.Name == name }) {
		return Chunk{}, fmt.Errorf("%w: %q", ErrUnknownFile, name)
	}
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Chunk{}, fmt.Errorf("%w: %q", ErrUnknownFile, name)
		}
		return Chunk{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Chunk{}, err
	}
	size := info.Size()
	if offset > size {
		return Chunk{}, fmt.Errorf("offset %d is past the end of %q (%d bytes)", offset, name, size)
	}
	want := min(int64(maxBytes), size-offset)
	buf := make([]byte, want)
	n, err := f.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return Chunk{}, err
	}
	buf = buf[:n]
	if offset+int64(n) < size {
		buf = cutChunk(buf)
	}
	next := offset + int64(len(buf))
	return Chunk{Name: name, Offset: offset, NextOffset: next, EOF: next >= size, Data: string(buf)}, nil
}

// cutChunk trims a chunk that stops short of the file's end to its last line
// break; a chunk with no line break at all (one huge line) is trimmed to a
// whole UTF-8 character instead, so a chunk never splits a character.
func cutChunk(buf []byte) []byte {
	if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
		return buf[:i+1]
	}
	// Back off over a trailing incomplete character (at most UTFMax-1 bytes).
	for back := 1; back <= utf8.UTFMax && back <= len(buf); back++ {
		i := len(buf) - back
		if !utf8.RuneStart(buf[i]) {
			continue
		}
		if !utf8.FullRune(buf[i:]) && i > 0 {
			return buf[:i]
		}
		break
	}
	return buf
}
