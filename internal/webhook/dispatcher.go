package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Lookup resolves the delivery targets for a repository name.
type Lookup func(ctx context.Context, repo string) ([]Endpoint, error)

// Options tunes a Dispatcher. Zero values pick small, boring defaults.
type Options struct {
	Capacity int
	Workers  int
	Backoff  []time.Duration
	Timeout  time.Duration
	Client   *http.Client
	Logger   *slog.Logger
}

func (o *Options) defaults() {
	if o.Capacity <= 0 {
		o.Capacity = 256
	}
	if o.Workers <= 0 {
		o.Workers = 4
	}
	if len(o.Backoff) == 0 {
		o.Backoff = []time.Duration{time.Second, 5 * time.Second, 15 * time.Second}
	}
	if o.Timeout <= 0 {
		o.Timeout = 10 * time.Second
	}
	if o.Client == nil {
		o.Client = &http.Client{Timeout: o.Timeout}
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
}

// Dispatcher delivers events from a bounded queue. Enqueue never blocks: a full
// queue drops the event and logs it, because a slow consumer must not stall a
// git push.
type Dispatcher struct {
	lookup Lookup
	opts   Options
	jobs   chan Event
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool
	once   sync.Once
}

// NewDispatcher builds a dispatcher; call Start to run it and Close to drain.
func NewDispatcher(lookup Lookup, opts Options) *Dispatcher {
	opts.defaults()
	return &Dispatcher{
		lookup: lookup,
		opts:   opts,
		jobs:   make(chan Event, opts.Capacity),
	}
}

// Start launches the worker pool. Delivery attempts are bounded by ctx.
func (d *Dispatcher) Start(ctx context.Context) {
	for i := 0; i < d.opts.Workers; i++ {
		d.wg.Add(1)
		go d.work(ctx)
	}
}

// Enqueue offers an event to the queue, reporting whether it was accepted.
func (d *Dispatcher) Enqueue(ev Event) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return false
	}
	select {
	case d.jobs <- ev:
		return true
	default:
		d.opts.Logger.Warn("webhook queue full, dropping event", "repo", ev.Repo, "ref", ev.RefName)
		return false
	}
}

// Close stops accepting events, drains the queue, and waits for workers.
func (d *Dispatcher) Close() {
	d.once.Do(func() {
		d.mu.Lock()
		d.closed = true
		close(d.jobs)
		d.mu.Unlock()
		d.wg.Wait()
	})
}

func (d *Dispatcher) work(ctx context.Context) {
	defer d.wg.Done()
	for ev := range d.jobs {
		d.deliver(ctx, ev)
	}
}

func (d *Dispatcher) deliver(ctx context.Context, ev Event) {
	if ev.ReceivedAt.IsZero() {
		ev.ReceivedAt = time.Now().UTC()
	}
	endpoints, err := d.lookup(ctx, ev.Repo)
	if err != nil {
		d.opts.Logger.Error("webhook lookup failed", "repo", ev.Repo, "error", err)
		return
	}
	if len(endpoints) == 0 {
		return
	}
	body, err := json.Marshal(Payload{
		Event:      "push",
		Repo:       ev.Repo,
		OldRev:     ev.OldRev,
		NewRev:     ev.NewRev,
		RefName:    ev.RefName,
		ReceivedAt: ev.ReceivedAt.UTC().Format(time.RFC3339),
	})
	if err != nil {
		d.opts.Logger.Error("webhook encode failed", "repo", ev.Repo, "error", err)
		return
	}
	for _, endpoint := range endpoints {
		d.deliverOne(ctx, ev, endpoint, body)
	}
}

func (d *Dispatcher) deliverOne(ctx context.Context, ev Event, endpoint Endpoint, body []byte) {
	attempts := len(d.opts.Backoff) + 1
	for attempt := 1; attempt <= attempts; attempt++ {
		if attempt > 1 {
			select {
			case <-time.After(d.opts.Backoff[attempt-2]):
			case <-ctx.Done():
				return
			}
		}
		err := d.post(ctx, endpoint, body)
		if err == nil {
			d.opts.Logger.Info("webhook delivered", "repo", ev.Repo, "ref", ev.RefName, "url", endpoint.URL, "attempt", attempt)
			return
		}
		d.opts.Logger.Warn("webhook delivery failed", "repo", ev.Repo, "url", endpoint.URL, "attempt", attempt, "error", err)
	}
	d.opts.Logger.Error("webhook delivery exhausted", "repo", ev.Repo, "url", endpoint.URL, "attempts", attempts)
}

func (d *Dispatcher) post(ctx context.Context, endpoint Endpoint, body []byte) error {
	reqCtx, cancel := context.WithTimeout(ctx, d.opts.Timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "agint-webhook/1")
	req.Header.Set(SignatureHeader, Sign(endpoint.Secret, body))

	resp, err := d.opts.Client.Do(req)
	if err != nil {
		return fmt.Errorf("post webhook: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)); err != nil {
		return fmt.Errorf("read webhook response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("endpoint answered %s", resp.Status)
	}
	return nil
}
