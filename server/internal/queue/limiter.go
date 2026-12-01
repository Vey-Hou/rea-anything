package queue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"rea-anything/server/internal/store"
)

const (
	ownerWindow = 24 * time.Hour
	ipWindow    = time.Hour
	retryActive = time.Minute
)

var ErrQueueFull = errors.New("the analysis queue is full")

type LimitedError struct {
	Reason     string
	RetryAfter time.Duration
}

func (e *LimitedError) Error() string { return e.Reason }

type Limits struct {
	MaxQueued       int
	OwnerActive     int
	OwnerDaily      int
	IPHourly        int
	IPPlatformDaily int
}

type Limiter struct {
	Store  *store.Store
	Limits Limits
	Now    func() time.Time

	mu      sync.Mutex
	pending map[string]int
}

type Pass struct {
	release func()
}

func (p *Pass) Release() {
	if p != nil {
		p.release()
	}
}

type Request struct {
	Owner       string
	ClientIP    string
	PlatformKey bool
	IPCounted   bool
}

func DefaultLimits() Limits {
	return Limits{MaxQueued: 50, OwnerActive: 50, OwnerDaily: 0, IPHourly: 0, IPPlatformDaily: 0}
}

func ipSubject(ip string) string {
	sum := sha256.Sum256([]byte(ip))
	return "ip:" + hex.EncodeToString(sum[:])
}

func ipPlatformSubject(ip string) string {
	sum := sha256.Sum256([]byte(ip))
	return "ip-platform:" + hex.EncodeToString(sum[:])
}

func ownerSubject(owner string) string {
	return "owner:" + owner
}

func activeSubject(owner string) string {
	return "active:" + owner
}

func (l *Limiter) Check(ctx context.Context, req Request) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.check(ctx, req)
}

func (l *Limiter) Admit(ctx context.Context, req Request) (*Pass, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.check(ctx, req); err != nil {
		return nil, err
	}
	if req.IPCounted {
		if err := l.Store.RecordEvent(ctx, ipSubject(req.ClientIP), l.Now()); err != nil {
			return nil, err
		}
	}
	return l.hold(heldBy(req)), nil
}

func (l *Limiter) AdmitActive(ctx context.Context, owner string) (*Pass, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if owner == "" {
		return l.hold(nil), nil
	}
	if err := l.checkActive(ctx, owner); err != nil {
		return nil, err
	}
	return l.hold([]string{activeSubject(owner)}), nil
}

func heldBy(req Request) []string {
	var subjects []string
	if !req.IPCounted {
		subjects = append(subjects, ipSubject(req.ClientIP))
	}
	if req.PlatformKey {
		subjects = append(subjects, ipPlatformSubject(req.ClientIP))
		if req.Owner != "" {
			subjects = append(subjects, ownerSubject(req.Owner), activeSubject(req.Owner))
		}
	}
	return subjects
}

func (l *Limiter) hold(subjects []string) *Pass {
	if l.pending == nil {
		l.pending = map[string]int{}
	}
	for _, subject := range subjects {
		l.pending[subject]++
	}
	return &Pass{release: sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, subject := range subjects {
			if l.pending[subject]--; l.pending[subject] <= 0 {
				delete(l.pending, subject)
			}
		}
	})}
}

func (l *Limiter) eventsSince(ctx context.Context, subject string, since time.Time) (int, error) {
	recorded, err := l.Store.EventsSince(ctx, subject, since)
	return recorded + l.pending[subject], err
}

func (l *Limiter) checkActive(ctx context.Context, owner string) error {
	active, err := l.Store.ActiveJobs(ctx, owner)
	if err != nil {
		return err
	}
	if active+l.pending[activeSubject(owner)] >= l.Limits.OwnerActive {
		return &LimitedError{Reason: "an analysis is already queued or running", RetryAfter: retryActive}
	}
	return nil
}

func (l *Limiter) check(ctx context.Context, req Request) error {
	now := l.Now()
	queued, err := l.Store.QueuedJobs(ctx)
	if err != nil {
		return err
	}
	if queued >= l.Limits.MaxQueued {
		return ErrQueueFull
	}
	fromIP, err := l.eventsSince(ctx, ipSubject(req.ClientIP), now.Add(-ipWindow))
	if err != nil {
		return err
	}
	if l.Limits.IPHourly > 0 && fromIP >= l.Limits.IPHourly {
		return &LimitedError{Reason: "too many uploads from this network", RetryAfter: ipWindow}
	}
	if !req.PlatformKey {
		return nil
	}
	platformFromIP, err := l.eventsSince(ctx, ipPlatformSubject(req.ClientIP), now.Add(-ownerWindow))
	if err != nil {
		return err
	}
	if l.Limits.IPPlatformDaily > 0 && platformFromIP >= l.Limits.IPPlatformDaily {
		return &LimitedError{Reason: "daily analysis limit from this address reached", RetryAfter: ownerWindow}
	}
	if req.Owner == "" {
		return nil
	}
	if err := l.checkActive(ctx, req.Owner); err != nil {
		return err
	}
	daily, err := l.eventsSince(ctx, ownerSubject(req.Owner), now.Add(-ownerWindow))
	if err != nil {
		return err
	}
	if l.Limits.OwnerDaily > 0 && daily >= l.Limits.OwnerDaily {
		return &LimitedError{Reason: "daily analysis limit reached", RetryAfter: ownerWindow}
	}
	return nil
}

func (l *Limiter) Record(ctx context.Context, req Request) error {
	now := l.Now()
	if !req.IPCounted {
		if err := l.Store.RecordEvent(ctx, ipSubject(req.ClientIP), now); err != nil {
			return err
		}
	}
	if req.PlatformKey {
		if err := l.Store.RecordEvent(ctx, ipPlatformSubject(req.ClientIP), now); err != nil {
			return err
		}
		if err := l.Store.RecordEvent(ctx, ownerSubject(req.Owner), now); err != nil {
			return err
		}
	}
	return l.Store.PruneEvents(ctx, now.Add(-ownerWindow))
}
