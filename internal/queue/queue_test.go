package queue

import (
	"path/filepath"
	"testing"
	"time"
)

func TestPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	item := Item{
		IdempotencyKey:  "SMabc|inbound|/api/webhooks/sms/twilio",
		Method:          "POST",
		Path:            "/api/webhooks/sms/twilio",
		Query:           "org_secret=s",
		HeadersJSON:     `{"Content-Type":"application/x-www-form-urlencoded"}`,
		Body:            []byte("From=%2B1555&Body=hello"),
		ContentType:     "application/x-www-form-urlencoded",
		ReceivedAt:      time.Now().UTC(),
		ConversationKey: "from:+1555",
		Forward:         true,
	}
	stored, inserted, err := s.Enqueue(item)
	if err != nil || !inserted {
		t.Fatalf("enqueue: inserted=%v err=%v", inserted, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, err := s2.Get(stored.ID)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Body) != string(item.Body) || got.Path != item.Path || got.Query != item.Query {
		t.Fatalf("restored item mismatch: %+v", got)
	}
	if got.Status != StatusPending {
		t.Fatalf("status = %s", got.Status)
	}

	_, inserted, err = s2.Enqueue(item)
	if err != nil {
		t.Fatal(err)
	}
	if inserted {
		t.Fatal("duplicate idempotency key must not insert a second row")
	}
}

func TestRecoverDeliveringOnOpen(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	stored, _, err := s.Enqueue(Item{
		IdempotencyKey:  "k1",
		Method:          "POST",
		Path:            "/api/webhooks/sms/twilio",
		ConversationKey: "from:+1",
		Forward:         true,
		Body:            []byte("a=1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.Claim(time.Now().UTC().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if claimed.ID != stored.ID || claimed.Status != StatusDelivering {
		t.Fatalf("claim = %+v", claimed)
	}
	s.Close()

	s2, err := Open(filepath.Join(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, err := s2.Get(stored.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusPending {
		t.Fatalf("expected pending after crash recovery, got %s", got.Status)
	}
}

func TestConversationOrdering(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	a1, _, _ := s.Enqueue(Item{IdempotencyKey: "a1", Method: "POST", Path: "/p", ConversationKey: "from:A", Forward: true, Body: []byte("1"), ReceivedAt: now, NextAttemptAt: now})
	_, _, _ = s.Enqueue(Item{IdempotencyKey: "a2", Method: "POST", Path: "/p", ConversationKey: "from:A", Forward: true, Body: []byte("2"), ReceivedAt: now, NextAttemptAt: now})
	b1, _, _ := s.Enqueue(Item{IdempotencyKey: "b1", Method: "POST", Path: "/p", ConversationKey: "from:B", Forward: true, Body: []byte("3"), ReceivedAt: now, NextAttemptAt: now})

	first, err := s.Claim(now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Claim(now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != a1.ID {
		t.Fatalf("first claim = %d, want %d", first.ID, a1.ID)
	}
	if second.ID != b1.ID {
		t.Fatalf("second claim = %d, want other conversation %d", second.ID, b1.ID)
	}
	if _, err := s.Claim(now.Add(time.Second)); err == nil {
		t.Fatal("third claim should wait until conversation A finishes")
	}
}
