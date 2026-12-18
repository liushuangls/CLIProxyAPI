package usagehistory

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestPromptComparisons(t *testing.T) {
	const old = `{"system":[{"text":"x-anthropic-billing-header: old"},{"text":"stable"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`
	const extended = `{"system":[{"text":"x-anthropic-billing-header: new"},{"text":"stable"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]},{"role":"assistant","content":"yes"},{"role":"user","content":"next"}]}`
	for _, tc := range []struct {
		name, before, after, want string
		message                   int
	}{
		{"append with new breakpoint", old, extended, "same", 0},
		{"system", old, strings.Replace(extended, "stable", "different", 1), "system", 0},
		{"tools", old, `{"tools":[{"name":"find"}],` + extended[1:], "tools", 0},
		{"changed history", extended, strings.Replace(extended, "yes", "no", 1), "message", 2},
		{"truncated history", extended, old, "shorter", 0},
		{"responses key", `{"input":"hi","prompt_cache_key":"a"}`, `{"input":"hi","prompt_cache_key":"b"}`, "cache_key", 0},
		{"gemini", `{"request":{"contents":[{"parts":[{"text":"a"}]}]}}`, `{"request":{"contents":[{"parts":[{"text":"b"}]}]}}`, "message", 1},
		{"instructions", `{"input":"hi","instructions":"a"}`, `{"input":"hi","instructions":"b"}`, "system", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := CapturePrompt([]byte(tc.before))
			after := CapturePrompt([]byte(tc.after))
			if before == nil || after == nil {
				t.Fatal("missing snapshot")
			}
			if reason, n := after.compare(before); reason != tc.want || n != tc.message {
				t.Fatalf("got %s %d", reason, n)
			}
		})
	}
	for _, raw := range []string{"", `{}`, `{"messages":[]}`, `{"input":"next","previous_response_id":"r"}`, `{"messages":[` + strings.Repeat(`{},`, maxPromptMessages) + `{}]}`} {
		if CapturePrompt([]byte(raw)) != nil {
			t.Fatal("unexpected comparable prompt")
		}
	}
}

func TestCacheDiagnosisScopedAndPrivate(t *testing.T) {
	store, _, path := historyFixture(t, 30)
	now := store.now().Add(-time.Hour)
	base := sampleEvent("first", "index", now)
	base.AuthID = "auth-a"
	base.APIKey = "private-client-key"
	base.Detail.CacheCreation5mTokens = new(int64(10))
	ctx := util.WithSessionID(t.Context(), "private-session")
	send := func(r usage.Record, text string) {
		t.Helper()
		p := CapturePrompt([]byte(`{"messages":[{"role":"user","content":"` + text + `"}]}`))
		store.HandleUsage(WithPrompt(ctx, p), r)
	}
	send(base, "private-prefix")
	r := base
	r.Detail = usage.Detail{TokenBreakdown: usage.NewSubsetTokenBreakdown(100, 0, 60, 50, 0, 150)}
	r.RequestedAt = now.Add(time.Minute)
	for _, variant := range []string{"auth", "caller", "session", "model", "failed", "additional", "duplicate"} {
		other := r
		other.RequestID = variant
		switch variant {
		case "auth":
			other.AuthID = "auth-b"
		case "caller":
			other.APIKey = "second"
		case "session":
			other.SessionID = "session-b"
		case "model":
			other.Model = "other"
		case "failed":
			other.Failed = true
		case "additional":
			other.AdditionalUsage = true
		case "duplicate":
			other.RequestID = base.RequestID
		}
		send(other, "other")
	}
	r.RequestID = "miss"
	r.RequestedAt = now.Add(6 * time.Minute)
	send(r, "private-prefix")
	q := queryFixture(store, "index")
	q.PageSize = 1
	got, err := store.Query(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	d := got.Events[0].CacheDiagnosis
	if d == nil || d.Reason != "same" || d.PreviousAt == nil || !d.PreviousAt.Equal(now) || d.PreviousRead != 40 || d.PreviousTTLSeconds != 300 {
		t.Fatalf("unexpected comparison: %+v", d)
	}
	if got.TotalEvents != 8 || got.Totals.Requests != 7 {
		t.Fatalf("updated counters: %+v", got.Totals)
	}
	q.PageSize = 25
	page, err := store.Query(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range page.Events {
		if event.ExecutionID == "miss" {
			continue
		}
		if event.Failed || event.AdditionalUsage || event.ExecutionID == "first" {
			if event.CacheDiagnosis != nil {
				t.Fatal("irrelevant event diagnosed")
			}
		} else if event.CacheDiagnosis == nil || event.CacheDiagnosis.Reason != "first" {
			t.Fatal("cross-scope comparison")
		}
	}
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	db, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private-prefix", "private-session", "private-client-key"} {
		if bytes.Contains(raw, []byte(secret)) || bytes.Contains(db, []byte(secret)) {
			t.Fatal("sensitive request data escaped")
		}
	}
}

func TestCacheDiagnosisDropAndOverlap(t *testing.T) {
	store, _, _ := historyFixture(t, 30)
	now := store.now().Add(-time.Minute)
	record := sampleEvent("prior", "index", now)
	record.SessionID = "session"
	record.Latency = 2 * time.Second
	send := func(r usage.Record, text string) {
		store.HandleUsage(WithPrompt(t.Context(), CapturePrompt([]byte(`{"input":"`+text+`"}`))), r)
	}
	send(record, "a")
	next := record
	next.RequestID = "drop"
	next.RequestedAt = now.Add(3 * time.Second)
	next.Detail = usage.Detail{TokenBreakdown: usage.NewSubsetTokenBreakdown(100, 10, 0, 50, 0, 150)}
	send(next, "b")
	next.RequestID = "late"
	next.RequestedAt = now.Add(time.Second)
	next.Detail = usage.Detail{TokenBreakdown: usage.NewSubsetTokenBreakdown(100, 0, 0, 50, 0, 150)}
	send(next, "x")
	next.RequestID = "latest"
	next.RequestedAt = now.Add(6 * time.Second)
	send(next, "b")
	got, err := store.Query(t.Context(), queryFixture(store, "index"))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"same", "message", "overlap"} {
		d := got.Events[i].CacheDiagnosis
		if d == nil || d.Reason != want {
			t.Fatalf("item %d: %+v", i, d)
		}
	}
}
