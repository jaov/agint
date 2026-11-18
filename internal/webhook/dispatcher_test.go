package webhook

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeliversSignedPayloadWithRetry(t *testing.T) {
	var attempts atomic.Int32
	delivered := make(chan []byte, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("content type = %q", r.Header.Get("Content-Type"))
		}
		if got, want := r.Header.Get(SignatureHeader), Sign("topsecret", body); got != want {
			t.Errorf("signature = %q, want %q", got, want)
		}
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		delivered <- body
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	lookup := func(context.Context, string) ([]Endpoint, error) {
		return []Endpoint{{URL: server.URL, Secret: "topsecret"}}, nil
	}
	dispatcher := NewDispatcher(lookup, Options{
		Workers: 1,
		Backoff: []time.Duration{10 * time.Millisecond, 10 * time.Millisecond},
		Timeout: time.Second,
		Logger:  discardLogger(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dispatcher.Start(ctx)

	receivedAt := time.Unix(1700000000, 0).UTC()
	if !dispatcher.Enqueue(Event{
		Repo:       "alice/demo",
		OldRev:     "0000000000000000000000000000000000000000",
		NewRev:     "1111111111111111111111111111111111111111",
		RefName:    "refs/heads/main",
		ReceivedAt: receivedAt,
	}) {
		t.Fatal("enqueue was rejected")
	}

	var body []byte
	select {
	case body = <-delivered:
	case <-time.After(5 * time.Second):
		t.Fatal("event was not delivered")
	}

	var payload Payload
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload.Event != "push" || payload.Repo != "alice/demo" {
		t.Fatalf("payload = %+v", payload)
	}
	if payload.RefName != "refs/heads/main" {
		t.Fatalf("payload ref = %q", payload.RefName)
	}
	if payload.NewRev != "1111111111111111111111111111111111111111" {
		t.Fatalf("payload newrev = %q", payload.NewRev)
	}
	if payload.ReceivedAt != receivedAt.Format(time.RFC3339) {
		t.Fatalf("payload received_at = %q", payload.ReceivedAt)
	}
	if attempts.Load() != 3 {
		t.Fatalf("attempts = %d, want 3", attempts.Load())
	}

	dispatcher.Close()
	if dispatcher.Enqueue(Event{Repo: "alice/demo"}) {
		t.Fatal("enqueue succeeded after Close")
	}
}

func TestQueueIsBounded(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	lookup := func(context.Context, string) ([]Endpoint, error) {
		return []Endpoint{{URL: server.URL, Secret: "s"}}, nil
	}
	dispatcher := NewDispatcher(lookup, Options{
		Capacity: 1,
		Workers:  1,
		Timeout:  5 * time.Second,
		Logger:   discardLogger(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dispatcher.Start(ctx)

	if !dispatcher.Enqueue(Event{Repo: "alice/demo"}) {
		t.Fatal("first enqueue rejected")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never started")
	}
	if !dispatcher.Enqueue(Event{Repo: "alice/demo"}) {
		t.Fatal("second enqueue rejected, queue should have room")
	}
	if dispatcher.Enqueue(Event{Repo: "alice/demo"}) {
		t.Fatal("third enqueue accepted, queue should be full")
	}

	close(release)
	dispatcher.Close()
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
