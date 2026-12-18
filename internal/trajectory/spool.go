package trajectory

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
)

// Spool keeps the raw transcript lines of each run on the head, exactly as
// received, at <dir>/<site>/<run>.jsonl (mode 0600). The deterministic parser
// reads from it and records how far it got in runs.spool_parsed_to.
//
// Offsets are logical byte offsets into everything ever appended to the run,
// so they stay valid after the front of the spool is discarded (once the
// stenographer has transcribed a range, or when the LOOM_RAW_MAX_MB cap
// drops old bytes). A compacted file starts with a fixed-size header line
// "#loom-spool base=<20 digits>\n" that records how many logical bytes were
// discarded before the first byte kept; transcript lines always start with
// '{', so the header cannot be confused with data. Files without the header
// have base 0.
type Spool struct {
	dir string
	mu  sync.Mutex // serializes appends, reads and compaction
}

var spoolNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

const (
	spoolHeaderPrefix = "#loom-spool base="
	spoolHeaderLen    = len(spoolHeaderPrefix) + 20 + 1
)

func NewSpool(dir string) (*Spool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create spool dir: %w", err)
	}
	return &Spool{dir: dir}, nil
}

func (s *Spool) path(siteID, runID string) (string, error) {
	if !spoolNamePattern.MatchString(siteID) || !spoolNamePattern.MatchString(runID) {
		return "", fmt.Errorf("invalid spool name %q/%q", siteID, runID)
	}
	return filepath.Join(s.dir, siteID, runID+".jsonl"), nil
}

// spoolBase reads the header of an open spool file: the logical offset of the
// first kept byte and the header length.
func spoolBase(f *os.File) (base int64, hdr int64, err error) {
	buf := make([]byte, spoolHeaderLen)
	n, err := f.ReadAt(buf, 0)
	if err != nil && err != io.EOF {
		return 0, 0, err
	}
	if n < spoolHeaderLen || !bytes.HasPrefix(buf, []byte(spoolHeaderPrefix)) || buf[spoolHeaderLen-1] != '\n' {
		return 0, 0, nil
	}
	v, err := strconv.ParseInt(string(buf[len(spoolHeaderPrefix):spoolHeaderLen-1]), 10, 64)
	if err != nil || v < 0 {
		return 0, 0, fmt.Errorf("corrupt spool header in %s", f.Name())
	}
	return v, int64(spoolHeaderLen), nil
}

// Append adds complete lines at the expected (logical) size and returns the
// new size. If the file is longer than expected (a previous append was not
// committed to the database before a crash), the extra bytes are cut first,
// so a re-read of the same transcript range never duplicates lines.
func (s *Spool) Append(siteID, runID string, expected int64, data []byte) (int64, error) {
	p, err := s.path(siteID, runID)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	base, hdr, err := spoolBase(f)
	if err != nil {
		return 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	phys := expected - base + hdr
	if expected < base || st.Size() < phys {
		return 0, fmt.Errorf("spool %s holds %d bytes from %d, expected at least %d", p, st.Size()-hdr, base, expected)
	}
	if st.Size() > phys {
		if err := f.Truncate(phys); err != nil {
			return 0, err
		}
	}
	if len(data) == 0 {
		return expected, nil
	}
	if _, err := f.WriteAt(data, phys); err != nil {
		return 0, err
	}
	if err := f.Sync(); err != nil {
		return 0, err
	}
	return expected + int64(len(data)), nil
}

// Read returns the spool bytes in the logical range [from, to). Bytes that
// were already discarded cannot be read.
func (s *Spool) Read(siteID, runID string, from, to int64) ([]byte, error) {
	if to <= from {
		return nil, nil
	}
	p, err := s.path(siteID, runID)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	base, hdr, err := spoolBase(f)
	if err != nil {
		return nil, err
	}
	if from < base {
		return nil, fmt.Errorf("spool %s: bytes before %d were discarded", p, base)
	}
	buf := make([]byte, to-from)
	n, err := f.ReadAt(buf, from-base+hdr)
	if err != nil && err != io.EOF {
		return nil, err
	}
	return buf[:n], nil
}

// Size returns the current logical spool size (0 if it does not exist).
func (s *Spool) Size(siteID, runID string) (int64, error) {
	size, _, err := s.Extent(siteID, runID)
	return size, err
}

// Extent returns the logical size and the logical offset of the first byte
// still kept (everything before it was discarded).
func (s *Spool) Extent(siteID, runID string) (size, base int64, err error) {
	p, err := s.path(siteID, runID)
	if err != nil {
		return 0, 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.Open(p)
	if os.IsNotExist(err) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	base, hdr, err := spoolBase(f)
	if err != nil {
		return 0, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	return base + st.Size() - hdr, base, nil
}

// Discard drops the logical bytes before upto by copying the remaining tail
// into a new file (whose header records the new base) and renaming it into
// place, so a crash leaves either the old or the new spool. It returns the
// discarded range [from, to); from == to means nothing was discarded. upto is
// clamped to the spool size and should be a line boundary.
func (s *Spool) Discard(siteID, runID string, upto int64) (from, to int64, err error) {
	p, err := s.path(siteID, runID)
	if err != nil {
		return 0, 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.Open(p)
	if os.IsNotExist(err) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	base, hdr, err := spoolBase(f)
	if err != nil {
		return 0, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	size := base + st.Size() - hdr
	upto = min(upto, size)
	if upto <= base {
		return base, base, nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), "."+runID+".compact-*")
	if err != nil {
		return 0, 0, err
	}
	tmpName := tmp.Name()
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return 0, 0, err
	}
	if _, err := fmt.Fprintf(tmp, "%s%020d\n", spoolHeaderPrefix, upto); err != nil {
		return 0, 0, err
	}
	if _, err := io.Copy(tmp, io.NewSectionReader(f, upto-base+hdr, size-upto)); err != nil {
		return 0, 0, err
	}
	if err := tmp.Sync(); err != nil {
		return 0, 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, 0, err
	}
	if err := os.Rename(tmpName, p); err != nil {
		return 0, 0, err
	}
	done = true
	return base, upto, nil
}

// lineBoundaryAfter returns the logical offset just after the first newline
// at or after off-1 (so off itself if it already starts a line), or limit if
// there is none before limit. off must be greater than the spool base.
func (s *Spool) lineBoundaryAfter(siteID, runID string, off, limit int64) (int64, error) {
	if off <= 0 {
		return 0, nil
	}
	const chunk = 64 << 10
	for pos := off - 1; pos < limit; pos += chunk {
		b, err := s.Read(siteID, runID, pos, min(pos+chunk, limit))
		if err != nil {
			return 0, err
		}
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			return pos + int64(i) + 1, nil
		}
		if len(b) == 0 {
			break
		}
	}
	return limit, nil
}
