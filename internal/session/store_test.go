package session

import (
	"fmt"
	"testing"
	"time"

	"nanoagent/internal/policy"
)

func TestBoundsExpiryAndIsolation(t *testing.T) {
	now := time.Unix(0, 0)
	s := NewStore(time.Minute, func() time.Time { return now })
	a := policy.Identity{Channel: "telegram", User: "1", Chat: "1"}
	b := policy.Identity{Channel: "cli", User: "1", Chat: "1"}
	for i := 0; i < maxTurns+5; i++ {
		s.Append(a, Exchange{User: fmt.Sprint(i)})
	}
	h := s.History(a)
	if len(h) != maxTurns || h[0].User != "5" {
		t.Fatalf("%v", h)
	}
	if len(s.History(b)) != 0 {
		t.Fatal("same user on another channel shares history")
	}
	h[0].User = "changed"
	if s.History(a)[0].User != "5" {
		t.Fatal("history is shared by reference")
	}
	now = now.Add(2 * time.Minute)
	if s.History(a) != nil {
		t.Fatal("not expired")
	}
	s.Append(a, Exchange{})
	s.Reset(a)
	if s.History(a) != nil {
		t.Fatal("not reset")
	}
	for i := 0; i < maxSessions+10; i++ {
		now = now.Add(time.Millisecond)
		s.Append(policy.Identity{User: fmt.Sprint(i)}, Exchange{})
	}
	if len(s.m) != maxSessions {
		t.Fatal(len(s.m))
	}
}
