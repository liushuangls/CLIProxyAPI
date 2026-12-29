package usagehistory

import "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"

// PricingDetail is optional on old gob records. Only token counts are persisted.
// Explicit presence bits preserve a reported zero through gob round trips.
type PricingDetail struct {
	ShortWrites, LongWrites                                       int64
	ImageInput, CachedImage, ImageOutput                          int64
	AudioInput, CachedAudio                                       int64
	HasImageInput, HasCachedImage, HasImageOutput, HasCachedAudio bool
}

func capturePricingDetail(d usage.Detail) *PricingDetail {
	var p PricingDetail
	for _, ptr := range []*int64{d.CacheCreation5mTokens, d.CacheCreation30mTokens} {
		if ptr != nil {
			p.ShortWrites += *ptr
		}
	}
	for _, ptr := range []*int64{d.CacheCreation1hTokens, d.CacheCreation12hTokens} {
		if ptr != nil {
			p.LongWrites += *ptr
		}
	}
	if d.ImageInputTokens != nil {
		p.HasImageInput = true
		p.ImageInput = *d.ImageInputTokens
	}
	if d.CachedImageTokens != nil {
		p.HasCachedImage = true
		p.CachedImage = *d.CachedImageTokens
	}
	if d.ImageOutputTokens != nil {
		p.HasImageOutput = true
		p.ImageOutput = *d.ImageOutputTokens
	}
	if d.AudioInputTokens != nil {
		p.AudioInput = *d.AudioInputTokens
	}
	if d.CachedAudioTokens != nil {
		p.HasCachedAudio = true
		p.CachedAudio = *d.CachedAudioTokens
	}
	if p == (PricingDetail{}) {
		return nil
	}
	return &p
}

// USDRange is a point estimate when both endpoints agree. Keep full precision
// until rendering, including sub-cent requests and mixed pricing tiers.
type USDRange struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

type CostEstimate struct {
	Total      USDRange `json:"total_usd"`
	Input      USDRange `json:"input_usd"`
	CacheRead  USDRange `json:"cache_read_usd"`
	CacheWrite USDRange `json:"cache_write_usd"`
	Output     USDRange `json:"output_usd"`
	Priced     int64    `json:"priced"`
	Unknown    int64    `json:"unknown"`
	Incomplete int64    `json:"incomplete"`
	// Only individual events identify a specific rate. A model rollup can
	// contain several response models, dates or prompt lengths.
	RateModel string `json:"rate_model,omitempty"`
}

func (u *USDRange) add(v USDRange) { u.Min += v.Min; u.Max += v.Max }
func (c *CostEstimate) add(e *CostEstimate) {
	if e == nil {
		return
	}
	c.Total.add(e.Total)
	c.Input.add(e.Input)
	c.CacheRead.add(e.CacheRead)
	c.CacheWrite.add(e.CacheWrite)
	c.Output.add(e.Output)
	c.Priced += e.Priced
	c.Unknown += e.Unknown
	c.Incomplete += e.Incomplete
}

func amount(n int64, rate float64) float64 { return float64(n) * rate / 1_000_000 }

// splitPrice charges between lo and hi of the n tokens at the second rate.
func splitPrice(n, lo, hi int64, first, second float64) USDRange {
	a := amount(n-lo, first) + amount(lo, second)
	b := amount(n-hi, first) + amount(hi, second)
	return USDRange{Min: min(a, b), Max: max(a, b)}
}

func estimateCost(e Event) *CostEstimate {
	t := e.Tokens
	if e.Quality != usage.TokenAccountingQualityComplete || t.Unclassified != 0 || t.Total <= 0 || t.Input < 0 || t.Output < 0 || t.Reasoning < 0 || t.Reasoning > t.Output ||
		t.CacheRead < 0 || t.CacheWrite < 0 || t.CacheRead > t.Input || t.CacheWrite > t.Input-t.CacheRead || t.Total-t.Input != t.Output {
		return &CostEstimate{Incomplete: 1}
	}
	id := rateID(e.Model)
	r := standardRates(id, t.Input, e.Timestamp)
	if e.ResponseModel != "" && !e.AdditionalUsage {
		served := rateID(e.ResponseModel)
		if actual := standardRates(served, t.Input, e.Timestamp); actual.input > 0 {
			id, r = served, actual
		}
	}
	if r.input == 0 {
		return &CostEstimate{Unknown: 1}
	}
	if t.CacheRead > 0 && r.read == 0 || t.CacheWrite > 0 && r.shortWrite == 0 {
		return &CostEstimate{Incomplete: 1}
	}
	var d PricingDetail
	if e.PricingDetail != nil {
		d = *e.PricingDetail
	}
	if d.ShortWrites < 0 || d.LongWrites < 0 || d.LongWrites > t.CacheWrite || d.ShortWrites > t.CacheWrite-d.LongWrites {
		return &CostEstimate{Incomplete: 1}
	}
	c := &CostEstimate{Priced: 1, RateModel: id}
	uncached := t.Input - t.CacheRead - t.CacheWrite
	c.Input = splitPrice(uncached, 0, 0, r.input, 0)
	c.CacheRead = splitPrice(t.CacheRead, 0, 0, r.read, 0)
	c.CacheWrite = splitPrice(t.CacheWrite, d.LongWrites, t.CacheWrite-d.ShortWrites, r.shortWrite, r.longWrite)
	c.Output = splitPrice(t.Output, 0, 0, r.output, 0)
	if r.imageOutput > 0 {
		if d.ImageOutput < 0 || d.ImageOutput > t.Output-t.Reasoning {
			return &CostEstimate{Incomplete: 1}
		}
		high := d.ImageOutput
		if !d.HasImageOutput {
			high = t.Output - t.Reasoning
		}
		c.Output = splitPrice(t.Output, d.ImageOutput, high, r.output, r.imageOutput)
	}
	if r.imageInput > 0 || r.audioInput > 0 {
		in, read := r.imageInput, r.imageRead
		extra, cached, known, cacheKnown := d.ImageInput, d.CachedImage, d.HasImageInput, d.HasCachedImage
		if r.audioInput > 0 {
			// Historical text models without modality counts use standard text rates.
			in, read = r.audioInput, r.audioRead
			extra, cached, known, cacheKnown = d.AudioInput, d.CachedAudio, true, d.HasCachedAudio
		}
		if extra < 0 || extra > t.Input || cached < 0 || cached > t.CacheRead {
			return &CostEstimate{Incomplete: 1}
		}
		lo, hi := int64(0), t.CacheRead
		if known {
			lo = max(lo, extra-uncached)
			hi = min(hi, extra)
		}
		if cacheKnown {
			if cached < lo || cached > hi {
				return &CostEstimate{Incomplete: 1}
			}
			lo, hi = cached, cached
		}
		if lo > hi {
			return &CostEstimate{Incomplete: 1}
		}
		c.CacheRead = splitPrice(t.CacheRead, lo, hi, r.read, read)
		minExtra, maxExtra := int64(0), uncached
		if known {
			minExtra, maxExtra = extra-hi, extra-lo
		}
		c.Input = splitPrice(uncached, minExtra, maxExtra, r.input, in)
		if known && hi != lo {
			// A cached image token can't also be an uncached image token. Evaluate
			// both feasible endpoints rather than summing independent worst cases.
			a, b := c.Input.Min+c.CacheRead.Max, c.Input.Max+c.CacheRead.Min
			c.Total = USDRange{Min: min(a, b), Max: max(a, b)}
		} else {
			c.Total = c.Input
			c.Total.add(c.CacheRead)
		}
	} else {
		c.Total = c.Input
		c.Total.add(c.CacheRead)
	}
	c.Total.add(c.CacheWrite)
	c.Total.add(c.Output)
	return c
}
