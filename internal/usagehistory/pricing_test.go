package usagehistory

import (
	"math"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func assertPrice(t *testing.T, got USDRange, low, high float64) {
	t.Helper()
	if math.Abs(got.Min-low) > 1e-10 || math.Abs(got.Max-high) > 1e-10 {
		t.Fatalf("got %#v, want %v to %v", got, low, high)
	}
}

func pricedEvent(id string, in, read, write, out int64) Event {
	return Event{Model: id, Timestamp: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC), Quality: usage.TokenAccountingQualityComplete,
		Tokens: Tokens{Input: in, CacheRead: read, CacheWrite: write, Output: out, Total: in + out}}
}

func TestPriceGeminiCanonicalBreakdown(t *testing.T) {
	e := pricedEvent("gemini-4-carbon", 2868525, 2331747, 0, 116847)
	e.Tokens.Reasoning = 22842
	c := estimateCost(e)
	assertPrice(t, c.Input, 2.147112, 2.147112)
	assertPrice(t, c.CacheRead, .4663494, .4663494)
	assertPrice(t, c.Output, 2.33694, 2.33694)
	assertPrice(t, c.Total, 4.9504014, 4.9504014)
	e.Timestamp = e.Timestamp.AddDate(0, -1, 0)
	assertPrice(t, estimateCost(e).Total, 2.4752007, 2.4752007)
	e = pricedEvent("models/gemini-3.8-flash-high", 1000, 0, 0, 1000)
	e.CacheReadReport = usage.CacheReadMissing
	assertPrice(t, estimateCost(e).Total, .0045, .0045)
	e.Timestamp = e.Timestamp.AddDate(0, 0, 4)
	assertPrice(t, estimateCost(e).Total, .009, .009)
}

func TestPriceTierBoundariesAndAliases(t *testing.T) {
	for _, tc := range []struct {
		id          string
		threshold   int64
		short, long float64
	}{
		{"openai/gpt-6.3-astra-2026-12-08", 272000, 8, 16},
		{"gpt-6.2-sol", 272000, 2, 4},
		{"gemini-3.1-pro-preview", 200000, 2, 4},
		{"claude-haiku-5.5", 100000, .10, .50},
	} {
		for _, n := range []int64{tc.threshold, tc.threshold + 1} {
			r := tc.short
			if n > tc.threshold {
				r = tc.long
			}
			e := pricedEvent("private-route", n, n-1, 0, 0)
			e.ResponseModel = tc.id
			c := estimateCost(e)
			assertPrice(t, c.Input, r/1e6, r/1e6)
			if c.Priced != 1 || c.RateModel == "" {
				t.Fatal(tc.id)
			}
		}
	}
	e := pricedEvent("gpt-6.3-astra", 272001, 272000, 0, 1)
	assertPrice(t, estimateCost(e).Total, .217676, .217676)
	e.ResponseModel = "gemini-4-carbon"
	assertPrice(t, estimateCost(e).Total, .054424, .054424)
	e.AdditionalUsage = true
	assertPrice(t, estimateCost(e).Total, .217676, .217676)
	e = pricedEvent("private-alias", 1000, 0, 0, 1000)
	e.Alias = "gpt-5"
	if c := estimateCost(e); c.Unknown != 1 || c.Priced != 0 {
		t.Fatal("guessed price from alias")
	}
	e.Quality = usage.TokenAccountingQualityInconsistent
	if c := estimateCost(e); c.Incomplete != 1 || c.Priced != 0 {
		t.Fatal(c)
	}
}

func TestPriceCacheWritesAndModalities(t *testing.T) {
	e := pricedEvent("claude-sonnet-4-5-20250929", 1000000, 400000, 300000, 100000)
	assertPrice(t, estimateCost(e).Total, 3.645, 4.32)
	e.PricingDetail = capturePricingDetail(usage.Detail{CacheCreation5mTokens: usage.Int64Ptr(200000), CacheCreation1hTokens: usage.Int64Ptr(100000)})
	assertPrice(t, estimateCost(e).Total, 3.87, 3.87)
	e = pricedEvent("gpt-6.2-sol", 100, 0, 100, 0)
	e.PricingDetail = capturePricingDetail(usage.Detail{CacheCreation30mTokens: usage.Int64Ptr(60), CacheCreation12hTokens: usage.Int64Ptr(40)})
	assertPrice(t, estimateCost(e).Total, .00035, .00035)
	e = pricedEvent("gpt-image-2.6-sunburst", 1000, 200, 0, 100)
	assertPrice(t, estimateCost(e).Total, .00725, .0098)
	e.PricingDetail = capturePricingDetail(usage.Detail{ImageInputTokens: usage.Int64Ptr(500)})
	assertPrice(t, estimateCost(e).Total, .0083, .00875)
	e.PricingDetail = capturePricingDetail(usage.Detail{ImageInputTokens: usage.Int64Ptr(500), CachedImageTokens: usage.Int64Ptr(100)})
	assertPrice(t, estimateCost(e).Total, .008525, .008525)
	e = pricedEvent("gemini-3-pro-image-preview", 1000, 0, 0, 1000)
	e.PricingDetail = capturePricingDetail(usage.Detail{ImageOutputTokens: usage.Int64Ptr(800)})
	assertPrice(t, estimateCost(e).Total, .1004, .1004)
}

func TestPriceQueryIncludesAllPagesAndOnlySelectedCredentials(t *testing.T) {
	s, _, _ := historyFixture(t, 30)
	at := s.now()
	for i, id := range []string{"a", "b", "c", "d", "e"} {
		r := sampleEvent(id, "index", at.Add(time.Duration(i)*time.Millisecond))
		r.AuthID = "member"
		r.Model = "gpt-6.3-astra"
		r.Detail = usage.Detail{TokenBreakdown: usage.NewSubsetTokenBreakdown(150000, 0, 0, 0, 0, 150000)}
		switch id {
		case "b":
			r.Failed = true
		case "c":
			r.Model = "unknown"
		case "d":
			r.Model = "gpt-image-2.6"
			r.AdditionalUsage = true
			r.Detail.ImageInputTokens = usage.Int64Ptr(0)
		case "e":
			r.AuthID = "excluded"
		}
		if err := s.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	q := queryFixture(s, "index")
	q.Selection = map[string]*ProviderSelection{"index": {IDs: map[string]bool{RuntimeIDHash("member"): true}}}
	q.PageSize = 1
	for page := 1; page <= 4; page++ {
		q.Page = page
		got, err := s.Query(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Events) != 1 || got.TotalEvents != 4 || got.PricingRevision != pricingRevision || got.Events[0].EstimatedCost == nil {
			t.Fatal("missing estimates")
		}
		c := got.Totals.EstimatedCost
		if c.Priced != 3 || c.Unknown != 1 || c.Incomplete != 0 || got.Totals.Requests != 3 || got.Totals.AdditionalEvents != 1 {
			t.Fatal(c)
		}
		assertPrice(t, c.Total, 3.15, 3.15)
		assertPrice(t, got.Models[0].EstimatedCost.Total, 2.4, 2.4)
		if page == 1 {
			assertPrice(t, got.Events[0].EstimatedCost.Total, .75, .75)
		}
	}
}

func TestPriceDeepSeekTimeWindows(t *testing.T) {
	for _, tc := range []struct {
		timestamp string
		peak      bool
	}{
		{"2026-12-29T00:59:59Z", false}, {"2026-12-29T01:00:00Z", true}, {"2026-12-29T04:00:00Z", false},
		{"2026-12-29T14:00:00+08:00", true}, {"2026-12-29T10:00:00Z", false},
		{"2026-12-26T02:00:00Z", false}, {"2027-01-01T02:00:00Z", false}, {"2027-02-08T06:00:00Z", false},
	} {
		at, err := time.Parse(time.RFC3339, tc.timestamp)
		if err != nil {
			t.Fatal(err)
		}
		factor := 1.0
		if tc.peak {
			factor = 2
		}
		for model, offPeak := range map[string]float64{"deepseek/deepseek-v4-pro": .66 + .022 + 1.98, "deepseek-flash": .15 + .003 + .6, "DeepSeek-V4.1-Flash-1214": .15 + .003 + .6} {
			e := pricedEvent(model, 2000, 1000, 0, 1000)
			e.Timestamp = at
			want := offPeak * factor / 1000
			assertPrice(t, estimateCost(e).Total, want, want)
		}
	}
}

func TestPriceOnlySupportedModels(t *testing.T) {
	for _, id := range []string{"kimi-k3", "grok-4.7", "muse-spark-1.3", "foo/gpt-5", "gemini-4-carbon-custom", "unknown"} {
		e := pricedEvent(id, 1000, 100, 0, 10)
		if c := estimateCost(e); c.Unknown != 1 || c.Priced != 0 {
			t.Fatalf("unexpected rate for %q", id)
		}
	}
}
