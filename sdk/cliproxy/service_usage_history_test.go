package cliproxy

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagehistory"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type historyShutdownBarrier struct {
	entered, release chan struct{}
}

func (b historyShutdownBarrier) HandleUsage(_ context.Context, r usage.Record) {
	if r.RequestID == "first" {
		close(b.entered)
		<-b.release
	}
}

func TestUsageHistoryShutdownPersistsQueuedRecords(t *testing.T) {
	for _, name := range []string{"drain", "cancel"} {
		t.Run(name, func(t *testing.T) {
			mgr := usage.NewManager(2)
			barrier := historyShutdownBarrier{make(chan struct{}), make(chan struct{})}
			release := sync.OnceFunc(func() { close(barrier.release) })
			cleanupUsageManager(t, mgr, release)
			mgr.SetQueueSink(barrier)
			svc := &Service{usageManager: mgr}
			cfg := &config.Config{}
			cfg.AuthDir = t.TempDir()
			if err := svc.startUsageHistory(cfg); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			now := time.Now()
			for _, id := range []string{"first", "queued"} {
				mgr.Publish(t.Context(), usage.Record{RequestID: id, AuthIndex: "fixture", Provider: "codex", Model: "model", RequestedAt: now, Detail: usage.Detail{TokenBreakdown: usage.NewSubsetTokenBreakdown(100, 30, 0, 10, 0, 110)}})
			}
			select {
			case <-barrier.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("usage delivery did not start")
			}
			svc.usageDrainWaitHook = release
			if name == "cancel" {
				svc.usageDrainWaitHook = cancel
			}
			err := svc.Shutdown(ctx)
			if name == "cancel" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("shutdown: %v", err)
				}
				release()
				select {
				case <-mgr.Done():
				case <-time.After(5 * time.Second):
					t.Fatal("usage queue did not drain")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			db, err := usagehistory.Open(filepath.Join(cfg.AuthDir, "usage-history.db"), 30)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			result, err := db.Query(t.Context(), usagehistory.Query{AuthIndexes: []string{"fixture"}, From: now.Add(-time.Hour), To: now.Add(time.Hour), Page: 1, PageSize: 25})
			if err != nil {
				t.Fatal(err)
			}
			if result.TotalEvents != 2 {
				t.Fatalf("persisted %d of 2 events", result.TotalEvents)
			}
		})
	}
}
