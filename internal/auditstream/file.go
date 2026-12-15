package auditstream

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

// fileSink appends one JSON event per line to a file only the server can
// read, syncs after each batch, and rotates it at a size limit:
// audit.jsonl -> audit.jsonl.1 -> ... -> audit.jsonl.<max_files>.
type fileSink struct {
	path     string
	maxBytes int64
	maxFiles int
	mu       sync.Mutex
	f        *os.File
	size     int64
}

func newFile(c config.AuditStream) (*fileSink, error) {
	if err := os.MkdirAll(filepath.Dir(c.Path), 0o750); err != nil {
		return nil, err
	}
	s := &fileSink{path: c.Path, maxBytes: int64(c.MaxSizeMB) << 20, maxFiles: c.MaxFiles}
	if err := s.open(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *fileSink) open() error {
	// O_NOFOLLOW: a symlink planted at the path isn't written through.
	f, err := os.OpenFile(s.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|oNoFollow, 0o600)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return fmt.Errorf("%s is not a regular file", s.path)
	}
	s.f, s.size = f, st.Size()
	return nil
}

func (s *fileSink) rotate() error {
	s.f.Close()
	s.f = nil
	os.Remove(fmt.Sprintf("%s.%d", s.path, s.maxFiles))
	for i := s.maxFiles - 1; i >= 1; i-- {
		os.Rename(fmt.Sprintf("%s.%d", s.path, i), fmt.Sprintf("%s.%d", s.path, i+1))
	}
	if err := os.Rename(s.path, s.path+".1"); err != nil && !os.IsNotExist(err) {
		return err
	}
	return s.open()
}

func (s *fileSink) Send(_ context.Context, events []Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		if err := s.open(); err != nil {
			return err
		}
	}
	var buf []byte
	for _, e := range events {
		line, _ := json.Marshal(e)
		buf = append(append(buf, line...), '\n')
	}
	if s.size > 0 && s.size+int64(len(buf)) > s.maxBytes {
		if err := s.rotate(); err != nil {
			return err
		}
	}
	n, err := s.f.Write(buf)
	s.size += int64(n)
	if err == nil {
		err = s.f.Sync()
	}
	return err
}

func (s *fileSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f != nil {
		return s.f.Close()
	}
	return nil
}
