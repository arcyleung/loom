package loom

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

// Spool keeps the raw transcript lines of each run on the head, exactly as
// received, at <dir>/<site>/<run>.jsonl (mode 0600). The deterministic parser
// reads from it and records how far it got in runs.spool_parsed_to; the
// stenographer will later read untranscribed ranges from it.
type Spool struct {
	dir string
}

var spoolNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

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

// Append adds complete lines at the expected size and returns the new size.
// If the file is longer than expected (a previous append was not committed to
// the database before a crash), the extra bytes are cut first, so a re-read of
// the same transcript range never duplicates lines.
func (s *Spool) Append(siteID, runID string, expected int64, data []byte) (int64, error) {
	p, err := s.path(siteID, runID)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if st.Size() < expected {
		return 0, fmt.Errorf("spool %s is %d bytes, expected at least %d", p, st.Size(), expected)
	}
	if st.Size() > expected {
		if err := f.Truncate(expected); err != nil {
			return 0, err
		}
	}
	if len(data) == 0 {
		return expected, nil
	}
	if _, err := f.WriteAt(data, expected); err != nil {
		return 0, err
	}
	if err := f.Sync(); err != nil {
		return 0, err
	}
	return expected + int64(len(data)), nil
}

// Read returns the spool bytes in [from, to).
func (s *Spool) Read(siteID, runID string, from, to int64) ([]byte, error) {
	if to <= from {
		return nil, nil
	}
	p, err := s.path(siteID, runID)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, to-from)
	n, err := f.ReadAt(buf, from)
	if err != nil && err != io.EOF {
		return nil, err
	}
	return buf[:n], nil
}

// Size returns the current spool size (0 if it does not exist).
func (s *Spool) Size(siteID, runID string) (int64, error) {
	p, err := s.path(siteID, runID)
	if err != nil {
		return 0, err
	}
	st, err := os.Stat(p)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}
