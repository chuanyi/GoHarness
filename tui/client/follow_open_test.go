package client

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

type followTestStream struct {
	items chan StreamItem
	once  sync.Once
}

func (s *followTestStream) Items() <-chan StreamItem { return s.items }
func (s *followTestStream) Close()                   { s.once.Do(func() { close(s.items) }) }

type followTestTransport struct {
	Transport
	last *followTestStream
}

func (t *followTestTransport) Has(string) bool { return false }
func (t *followTestTransport) Open(endpoint string, _ any) (Stream, error) {
	if endpoint != "session/follow" {
		return nil, errors.New("unexpected endpoint: " + endpoint)
	}
	t.last = &followTestStream{items: make(chan StreamItem, 4)}
	return t.last, nil
}

func handleFollowUpdate(t *testing.T, s *Store) {
	t.Helper()
	select {
	case update := <-s.Updates():
		s.Handle(update)
	case <-time.After(3 * time.Second):
		t.Fatal("no follow update")
	}
}

func expectFollowFailure(t *testing.T, s *Store, want string) {
	t.Helper()
	var err *RemoteError
	if !errors.As(s.FollowError, &err) || err.Code != want || s.follow != nil {
		t.Fatalf("want closed follow with %s, got %v", want, s.FollowError)
	}
}

func TestFollowReportsWireErrorAndRetryOpensSession(t *testing.T) {
	wire := &followTestTransport{}
	s := NewStore(wire, "")
	defer s.Close()
	if err := s.Attach("A"); err != nil {
		t.Fatal(err)
	}
	wire.last.items <- StreamItem{Value: json.RawMessage(`{"type":"error","code":"session/not-found","message":"missing"}`)}
	handleFollowUpdate(t, s)
	expectFollowFailure(t, s, "session/not-found")

	if err := s.Attach("A"); err != nil {
		t.Fatal(err)
	}
	wire.last.items <- StreamItem{Value: json.RawMessage(`{"type":"snapshot","header":{"id":"A"}}`)}
	deadline := time.After(3 * time.Second)
	for s.Conv.Header.ID == "" {
		select {
		case update := <-s.Updates():
			s.Handle(update)
		case <-deadline:
			t.Fatal("retry did not open A")
		}
	}
	if s.FollowError != nil || s.Status != "" {
		t.Fatalf("stale failure: %v %s", s.FollowError, s.Status)
	}
}

func TestFollowReportsCleanCloseBeforeSnapshot(t *testing.T) {
	wire := &followTestTransport{}
	s := NewStore(wire, "")
	defer s.Close()
	if err := s.Attach("A"); err != nil {
		t.Fatal(err)
	}
	wire.last.Close()
	handleFollowUpdate(t, s)
	expectFollowFailure(t, s, "session/follow-ended")
}

func TestFollowTimeoutCancelsOnlyThePendingSession(t *testing.T) {
	wire := &followTestTransport{}
	s := NewStore(wire, "")
	defer s.Close()
	s.FollowOpenTimeout = 5 * time.Millisecond
	if err := s.Attach("A"); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	var stale Update
	select {
	case stale = <-s.Updates():
	case <-deadline:
		t.Fatal("missing first-snapshot deadline")
	}
	s.FollowOpenTimeout = 0
	if err := s.Attach("B"); err != nil {
		t.Fatal(err)
	}
	s.Handle(stale)
	if s.FollowError != nil || s.follow == nil {
		t.Fatalf("A's deadline affected B: %v", s.FollowError)
	}
	s.FollowOpenTimeout = 5 * time.Millisecond
	if err := s.Attach("C"); err != nil {
		t.Fatal(err)
	}
	for s.FollowError == nil {
		select {
		case update := <-s.Updates():
			s.Handle(update)
		case <-deadline:
			t.Fatal("C did not time out")
		}
	}
	expectFollowFailure(t, s, "session/open-timeout")
}
