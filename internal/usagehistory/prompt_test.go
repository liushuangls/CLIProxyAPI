package usagehistory

import (
	"bytes"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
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

func TestCacheDiagnosisForkAndSimilarity(t *testing.T) {
	store, _, path := historyFixture(t, 30)
	start := store.now().Add(-time.Hour)
	type turn struct {
		session, parent, source, body string
		wantSource, wantReason        string
		previous, message             int
	}
	turns := []turn{
		{"root-private", "", "", "abcde", "", "first", -1, 0},
		{"candidate", "", "", "abcfg", "similar", "message", 0, 4},
		// The selector's actual binding takes precedence over a synthesized branch point.
		{"branch", "candidate", "root-private", "abcfh", "parent", "message", 0, 4},
		// A later turn in this branch wins over both the root and a longer prefix.
		{"branch", "root-private", "root-private", "abcdx", "session", "message", 2, 4},
		{"explicit", "candidate", "", "abcde", "parent", "message", 1, 4},
		// An older turn is a closer match than the latest turn of the same branch.
		{"other", "", "", "abcfhi", "similar", "same", 2, 0},
		{"no-parent", "missing", "", "abcde", "similar", "same", 4, 0},
		{"weak", "", "", "axy", "", "first", -1, 0},
		{"", "", "", "abcde", "similar", "same", 6, 0},
		{"", "", "", "xyz", "", "no_session", -1, 0},
	}
	for i, tc := range turns {
		at := start.Add(time.Duration(i) * time.Minute)
		r := sampleEvent(at.String(), "index", at)
		r.APIKey = "caller-private"
		r.AuthID = "auth-private"
		r.SessionID, r.ParentSessionID = tc.session, tc.parent
		r.Latency = time.Second
		r.Detail = usage.Detail{TokenBreakdown: usage.NewSubsetTokenBreakdown(100, 0, 10, 50, 0, 150)}
		r.Detail.CacheCreation5mTokens = new(int64(10))
		p := &Prompt{}
		for _, c := range tc.body {
			p.messages = append(p.messages, fingerprint(string(c)))
		}
		ctx := WithForkSource(t.Context(), tc.session, tc.source)
		store.HandleUsage(WithPrompt(ctx, p), r)
		result, err := store.Query(t.Context(), queryFixture(store, "index"))
		if err != nil {
			t.Fatal(err)
		}
		got := result.Events[0].CacheDiagnosis
		if got == nil || got.Source != tc.wantSource || got.Reason != tc.wantReason || got.Message != tc.message {
			t.Fatalf("turn %d: got %+v", i, got)
		}
		if tc.previous < 0 {
			continue
		}
		want := start.Add(time.Duration(tc.previous) * time.Minute)
		if got.PreviousAt == nil || !got.PreviousAt.Equal(want) || got.PreviousFinishedAt == nil || !got.PreviousFinishedAt.Equal(want.Add(time.Second)) || got.PreviousTTLSeconds != 300 {
			t.Fatalf("turn %d: wrong reference or TTL: %+v", i, got)
		}
		if tc.message > 0 && got.CommonMessages != tc.message-1 {
			t.Fatalf("turn %d: got %d matched messages", i, got.CommonMessages)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"root-private", "caller-private", "auth-private"} {
		if bytes.Contains(raw, []byte(id)) {
			t.Fatal("private identity persisted")
		}
	}
}

func TestCacheDiagnosisFallbackIsolation(t *testing.T) {
	store, clock, _ := historyFixture(t, 1)
	start := store.now().Add(-time.Hour)
	base := sampleEvent("base", "index", start)
	base.APIKey, base.SessionID, base.AuthID = "caller", "root", "auth"
	base.Latency = 2 * time.Second
	p := CapturePrompt([]byte(`{"contents":[{"parts":[{"text":"one"}]},{"parts":[{"text":"two"}]}]}`))
	event := Event{Timestamp: start, Quality: usage.TokenAccountingQualityComplete, Tokens: Tokens{Input: 100}}
	store.diagnose(t.Context(), base, event, p)
	for _, variant := range []string{"caller", "access", "credential", "index", "provider", "model", "response", "overlap", "future", "anonymous", "expired"} {
		t.Run(variant, func(t *testing.T) {
			store.prompts = store.prompts[:1]
			current, e := base, event
			current.SessionID, current.ParentSessionID = "child", "root"
			e.Timestamp = start.Add(time.Minute)
			switch variant {
			case "caller":
				current.APIKey = "other"
			case "access":
				current.AccessProvider = "other"
			case "credential":
				current.AuthID = "other"
			case "index":
				current.AuthIndex = "other"
			case "provider":
				current.Provider = "other"
			case "model":
				current.Model = "other"
			case "response":
				current.ResponseModel = "other"
			case "overlap":
				e.Timestamp = start.Add(time.Second)
			case "future":
				e.Timestamp = start.Add(-time.Second)
			case "anonymous":
				current.APIKey = ""
				anon := base
				anon.APIKey = ""
				store.diagnose(t.Context(), anon, event, p)
			case "expired":
				clock.Store(start.Add(25 * time.Hour).UnixNano())
				e.Timestamp = store.now()
			}
			d := store.diagnose(WithForkSource(t.Context(), "child", "root"), current, e, p)
			if d == nil || d.Reason != "first" || d.PreviousAt != nil {
				t.Fatalf("unexpected match: %+v", d)
			}
		})
	}
}

func TestCacheDiagnosisBoundedHistory(t *testing.T) {
	store, _, _ := historyFixture(t, 30)
	r := sampleEvent("id", "index", store.now().Add(-time.Hour))
	r.APIKey = "caller"
	e := Event{Timestamp: r.RequestedAt, Quality: usage.TokenAccountingQualityComplete, Tokens: Tokens{Input: 100}}
	for i := range maxRecentPrompts + 1 {
		r.SessionID = e.Timestamp.String()
		store.diagnose(t.Context(), r, e, &Prompt{messages: []uint64{uint64(i), 2}})
		e.Timestamp = e.Timestamp.Add(time.Second)
	}
	r.SessionID = "latest"
	if d := store.diagnose(t.Context(), r, e, &Prompt{messages: []uint64{0, 2}}); len(store.prompts) != maxRecentPrompts || d.Reason != "first" {
		t.Fatalf("unexpected retained history: %+v", d)
	}
}

func TestCacheDiagnosisGeminiSettingsAndReporting(t *testing.T) {
	store, _, path := historyFixture(t, 30)
	const original = `{"thinkingConfig":{"thinkingLevel":"LOW","includeThoughts":true},"maxOutputTokens":1024,"responseSchema":{"type":"object","description":"hidden-schema"}}`
	const reordered = `{"response_schema":{"description":"hidden-schema","type":"object"},"max_output_tokens":1024,"thinking_config":{"include_thoughts":true,"thinking_level":"low"}}`
	step := 0
	var missing int64
	send := func(config string, report usage.CacheReadReport, read int64) *CacheDiagnosis {
		t.Helper()
		step++
		at := store.now().Add(-time.Hour).Add(time.Duration(step) * time.Minute)
		rec := sampleEvent(at.String(), "index", at)
		rec.Model, rec.Provider, rec.SessionID = "gemini-4-carbon", "vertex", "session"
		rec.Detail = usage.Detail{CacheReadReport: report, TokenBreakdown: usage.NewSeparateReasoningTokenBreakdown(100, read, 0, 2, 0, 102)}
		p := CapturePrompt([]byte(`{"request":{"generation_config":` + config + `,"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`))
		store.HandleUsage(WithPrompt(t.Context(), p), rec)
		result, err := store.Query(t.Context(), queryFixture(store, "index"))
		if err != nil {
			t.Fatal(err)
		}
		if report == usage.CacheReadMissing {
			missing++
		}
		if result.Totals.MissingCacheReads != missing || result.Models[0].MissingCacheReads != missing {
			t.Fatal("missing cache reads not aggregated")
		}
		event := result.Events[0]
		if event.CacheReadReport != report || event.Tokens.CacheRead != read {
			t.Fatalf("report missing: %+v", event)
		}
		return event.CacheDiagnosis
	}
	send(original, usage.CacheReadMissing, 0)
	d := send(reordered, usage.CacheReadReported, 0)
	if d == nil || d.GenerationChanged || d.ThinkingChanged || !d.PreviousReadMissing || d.Reason != "same" {
		t.Fatalf("order or key aliases caused a false change: %+v", d)
	}
	high := strings.Replace(original, "LOW", "HIGH", 1)
	d = send(high, usage.CacheReadReported, 0)
	if d == nil || d.GenerationChanged || !d.ThinkingChanged || d.PreviousThinkingLevel != "LOW" || d.ThinkingLevel != "HIGH" || d.PreviousReadMissing {
		t.Fatalf("missing level change: %+v", d)
	}
	d = send(strings.Replace(high, "1024", "512", 1), usage.CacheReadCarried, 90)
	if d == nil || !d.GenerationChanged || d.ThinkingChanged {
		t.Fatalf("missing generation change: %+v", d)
	}
	d = send(strings.Replace(original, "LOW", "private-value", 1), usage.CacheReadMissing, 0)
	if d == nil || !d.GenerationChanged || !d.ThinkingChanged || d.ThinkingLevel != "" || d.PreviousRead != 90 {
		t.Fatalf("overlapping changes lost: %+v", d)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("hidden-schema")) || bytes.Contains(raw, []byte("private-value")) {
		t.Fatal("config values persisted")
	}
}

func TestCaptureCodexPromptDocMatchesFinalPayload(t *testing.T) {
	for _, raw := range []string{
		`{"instructions":"abc","tools":[{"name":"search"}],"prompt_cache_key":"k","input":[{"role":"user","content":"one"},{"role":"assistant","content":"two"}]}`,
		`{"input":"hi"}`, `{}`, `{"input":[]}`,
		`{"input":[{"role":"user","content":"new"}],"previous_response_id":"r"}`,
		`{"input":[` + strings.Repeat(`{},`, maxPromptMessages) + `{}]}`,
	} {
		doc := ojson.NewDoc([]byte(raw))
		want := CapturePrompt([]byte(raw))
		if got := CaptureCodexPromptDoc(doc, nil); !reflect.DeepEqual(got, want) {
			t.Fatalf("final input differs for %.64s", raw)
		}
		if input := doc.Get("input"); input.IsArray() {
			if got := CaptureCodexPromptDoc(doc, input.Array()); !reflect.DeepEqual(got, want) {
				t.Fatalf("parsed input differs for %.64s", raw)
			}
		}
	}
	doc := ojson.NewDoc([]byte(`{"input":[{"role":"user","content":"one"},{"role":"assistant","content":"two"}]}`))
	before := CaptureCodexPromptDoc(doc, doc.Get("input").Array())
	if err := doc.Set("input.1.content", "edited"); err != nil {
		t.Fatal(err)
	}
	after := CaptureCodexPromptDoc(doc, nil)
	if reason, n := after.compare(before); reason != "message" || n != 2 {
		t.Fatalf("changed message: %s %d", reason, n)
	}
	if !reflect.DeepEqual(after, CapturePrompt(doc.Bytes())) {
		t.Fatal("snapshot differs from serialized request")
	}
}
