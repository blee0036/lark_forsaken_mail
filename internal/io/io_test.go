package io

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"lark-forsaken-mail/internal/config"
	"lark-forsaken-mail/internal/db"
)

// newTestDB loads a minimal valid config pointing at a fresh temp data dir and
// opens a DB against it, mirroring the internal/db test setup. It registers the
// DB for cleanup and returns both the DB and the config so IO can be built.
func newTestDB(t *testing.T) (*db.DB, *config.Config) {
	t.Helper()
	dir := filepath.ToSlash(t.TempDir())
	body := `{
	  "platform": "feishu",
	  "default_lang": "zh",
	  "data_dir": "` + dir + `",
	  "mail_domain": "example.com",
	  "app_id": "a",
	  "app_secret": "b"
	}`
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	database, err := db.New(cfg)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database, cfg
}

// newTestIO builds an IO wired to a fresh DB with contexts established.
func newTestIO(t *testing.T) *IO {
	t.Helper()
	database, cfg := newTestDB(t)
	o := New(cfg, database)
	o.SetContexts(context.Background())
	return o
}

// fakeSender is a no-op Sender used to verify SetSender wiring.
type fakeSender struct{}

func (fakeSender) SendText(context.Context, string, string) error         { return nil }
func (fakeSender) SendCard(context.Context, string, string) error         { return nil }
func (fakeSender) SendFile(context.Context, string, string, []byte) error { return nil }

// TestStopBroadcastsNoBroadcastsReturnsNil covers the common shutdown case where
// no broadcast ever ran: the WaitGroup is zero and there are no aggregated
// errors, so StopBroadcasts returns nil (requirement 13.6/13.10).
func TestStopBroadcastsNoBroadcastsReturnsNil(t *testing.T) {
	o := newTestIO(t)
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts with no broadcasts = %v, want nil", err)
	}
}

// TestStopBroadcastsSafeWithoutSetContexts proves the nil-guard: StopBroadcasts
// must not panic when SetContexts was never called (bcCancel is nil).
func TestStopBroadcastsSafeWithoutSetContexts(t *testing.T) {
	database, cfg := newTestDB(t)
	o := New(cfg, database) // SetContexts intentionally NOT called.
	if err := o.StopBroadcasts(); err != nil {
		t.Fatalf("StopBroadcasts without SetContexts = %v, want nil", err)
	}
}

// TestCancelMailCancelsMailCtx verifies CancelMail cancels mailCtx (and only
// mailCtx, not its bcCtx sibling).
func TestCancelMailCancelsMailCtx(t *testing.T) {
	o := newTestIO(t)

	select {
	case <-o.mailCtx.Done():
		t.Fatal("mailCtx already cancelled before CancelMail")
	default:
	}

	o.CancelMail()

	select {
	case <-o.mailCtx.Done():
	default:
		t.Fatal("mailCtx not cancelled after CancelMail")
	}
	if !errors.Is(o.mailCtx.Err(), context.Canceled) {
		t.Fatalf("mailCtx.Err() = %v, want context.Canceled", o.mailCtx.Err())
	}

	// Cancelling mail must not cancel the broadcast context.
	select {
	case <-o.bcCtx.Done():
		t.Fatal("bcCtx cancelled by CancelMail; contexts must be independent siblings")
	default:
	}
}

// TestCancelMailSafeWithoutSetContexts proves CancelMail's nil-guard.
func TestCancelMailSafeWithoutSetContexts(t *testing.T) {
	database, cfg := newTestDB(t)
	o := New(cfg, database)
	o.CancelMail() // must not panic
}

// TestRecordBcErrAggregatedByStopBroadcasts verifies recorded errors are joined
// and returned by StopBroadcasts via errors.Join, and that a nil error is
// ignored (requirement 13.10).
func TestRecordBcErrAggregatedByStopBroadcasts(t *testing.T) {
	o := newTestIO(t)

	err1 := errors.New("boom-1")
	err2 := errors.New("boom-2")
	o.recordBcErr(err1)
	o.recordBcErr(nil) // ignored
	o.recordBcErr(err2)

	joined := o.StopBroadcasts()
	if joined == nil {
		t.Fatal("StopBroadcasts = nil, want aggregated error")
	}
	if !errors.Is(joined, err1) || !errors.Is(joined, err2) {
		t.Fatalf("joined error %q does not wrap both err1 and err2", joined)
	}
}

// TestRecordBcErrConcurrentRaceFree exercises recordBcErr from many goroutines
// so the -race detector (CI) can confirm bcErrMu makes the aggregation
// race-free, and checks every error was captured (requirement 13.10).
func TestRecordBcErrConcurrentRaceFree(t *testing.T) {
	o := newTestIO(t)

	const workers = 64
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(n int) {
			defer wg.Done()
			o.recordBcErr(fmt.Errorf("worker %d failed", n))
		}(i)
	}
	wg.Wait()

	joined := o.StopBroadcasts()
	if joined == nil {
		t.Fatal("StopBroadcasts = nil, want aggregated errors")
	}
	// All workers joined before StopBroadcasts, so reading bcErrs here is safe.
	if got := len(o.bcErrs); got != workers {
		t.Fatalf("recorded %d errors, want %d", got, workers)
	}
}

// TestInitLoadsDomainMap verifies Init loads every domain->owner binding into
// the in-memory map (requirement 11.8).
func TestInitLoadsDomainMap(t *testing.T) {
	database, cfg := newTestDB(t)
	ctx := context.Background()

	seed := map[string]string{
		"a.example.com": "ou_1",
		"b.example.com": "ou_2",
		"c.example.com": "ou_1",
	}
	for dom, uid := range seed {
		if err := database.InsertDomain(ctx, dom, uid); err != nil {
			t.Fatalf("InsertDomain %s: %v", dom, err)
		}
	}

	o := New(cfg, database)
	o.SetContexts(ctx)
	if err := o.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	o.domainMu.RLock()
	defer o.domainMu.RUnlock()
	if len(o.domainUser) != len(seed) {
		t.Fatalf("domainUser has %d entries, want %d", len(o.domainUser), len(seed))
	}
	for dom, want := range seed {
		if got := o.domainUser[dom]; got != want {
			t.Errorf("domainUser[%s] = %q, want %q", dom, got, want)
		}
	}
}

// TestInitEmptyNoError verifies Init on an empty DB yields an empty map and no
// error.
func TestInitEmptyNoError(t *testing.T) {
	database, cfg := newTestDB(t)
	o := New(cfg, database)
	if err := o.Init(context.Background()); err != nil {
		t.Fatalf("Init on empty db: %v", err)
	}
	o.domainMu.RLock()
	defer o.domainMu.RUnlock()
	if len(o.domainUser) != 0 {
		t.Fatalf("domainUser has %d entries, want 0", len(o.domainUser))
	}
}

// TestSetSenderStoresSender verifies SetSender wires the injected sender
// (requirement 15.1).
func TestSetSenderStoresSender(t *testing.T) {
	o := newTestIO(t)
	var s Sender = fakeSender{}
	o.SetSender(s)
	if o.sender != s {
		t.Fatal("SetSender did not store the injected sender")
	}
}
