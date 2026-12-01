// Package session keeps bounded in-memory history, isolated per caller.
package session

import (
	"slices"
	"sync"
	"time"

	"nanoagent/internal/policy"
)

const (
	maxTurns    = 12
	maxSessions = 64
)

// Exchange is one finished turn. Tool traffic is not kept, so history can never
// contain a call without its result.
type Exchange struct {
	User, Assistant string
}

type entry struct {
	turns []Exchange
	last  time.Time
}

type Store struct {
	mu  sync.Mutex
	ttl time.Duration
	now func() time.Time
	m   map[policy.Identity]*entry
}

func NewStore(ttl time.Duration, now func() time.Time) *Store {
	return &Store{ttl: ttl, now: now, m: map[policy.Identity]*entry{}}
}

func (s *Store) expire() {
	for k, e := range s.m {
		if s.now().Sub(e.last) > s.ttl {
			delete(s.m, k)
		}
	}
}

// History returns a copy of the caller's exchanges, oldest first.
func (s *Store) History(id policy.Identity) []Exchange {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	if e := s.m[id]; e != nil {
		return slices.Clone(e.turns)
	}
	return nil
}

func (s *Store) Append(id policy.Identity, x Exchange) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	e := s.m[id]
	if e == nil {
		if len(s.m) >= maxSessions {
			var oldest policy.Identity
			var t time.Time
			for k, v := range s.m {
				if t.IsZero() || v.last.Before(t) {
					oldest, t = k, v.last
				}
			}
			delete(s.m, oldest)
		}
		e = &entry{}
		s.m[id] = e
	}
	e.turns = append(e.turns, x)
	if n := len(e.turns) - maxTurns; n > 0 {
		e.turns = slices.Delete(e.turns, 0, n)
	}
	e.last = s.now()
}

func (s *Store) Reset(id policy.Identity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, id)
}
