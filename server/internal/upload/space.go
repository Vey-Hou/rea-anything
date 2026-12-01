package upload

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sync"
	"syscall"
)

func FreeBytesOnDisk(dir string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", dir, err)
	}
	return int64(stat.Bavail) * stat.Bsize, nil
}

type spaceLedger struct {
	mu   sync.Mutex
	held int64
}

func (s *Service) reserve(ctx context.Context, incoming, ownPromise int64) (release func(), err error) {
	if s.MinFreeBytes <= 0 || s.FreeBytes == nil {
		return func() {}, nil
	}
	s.space.mu.Lock()
	defer s.space.mu.Unlock()
	free, err := s.FreeBytes(s.Dir)
	if err != nil {
		return nil, fmt.Errorf("measure free space: %w", err)
	}
	promised, err := s.promisedToSessions(ctx)
	if err != nil {
		return nil, err
	}
	committed := s.space.held + promised - ownPromise
	if free-committed-incoming < s.MinFreeBytes {
		return nil, fmt.Errorf("%w: %d bytes free, %d already committed, %d must stay free after %d more", ErrStorageFull, free, committed, s.MinFreeBytes, incoming)
	}
	s.space.held += incoming
	return sync.OnceFunc(func() {
		s.space.mu.Lock()
		defer s.space.mu.Unlock()
		s.space.held -= incoming
	}), nil
}

func (s *Service) promisedToSessions(ctx context.Context) (int64, error) {
	live, err := s.Store.LiveUploadSessions(ctx, s.Now())
	if err != nil {
		return 0, err
	}
	var total int64
	for _, session := range live {
		if !sessionID.MatchString(session.ID) {
			continue
		}
		received, err := receivedBytes(s.sessionPath(session.ID))
		if err != nil {
			return 0, err
		}
		total += max(0, session.Size-received)
	}
	return total, nil
}

func receivedBytes(path string) (int64, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("measure upload session: %w", err)
	}
	return info.Size(), nil
}

type growingRoom struct {
	service  *Service
	ctx      context.Context
	step     int64
	limit    int64
	sink     io.Writer
	held     int64
	written  int64
	releases []func()
}

func (r *growingRoom) grow() error {
	more := min(r.step, r.limit-r.held)
	release, err := r.service.reserve(r.ctx, more, 0)
	if err != nil {
		return err
	}
	r.releases = append(r.releases, release)
	r.held += more
	return nil
}

func (r *growingRoom) Write(p []byte) (int, error) {
	for r.written+int64(len(p)) > r.held && r.held < r.limit {
		if err := r.grow(); err != nil {
			return 0, err
		}
	}
	n, err := r.sink.Write(p)
	r.written += int64(n)
	return n, err
}

func (r *growingRoom) release() {
	for _, release := range r.releases {
		release()
	}
}
