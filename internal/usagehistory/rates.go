package usagehistory

import (
	"strings"
	"time"
)

// Standard public USD prices per million tokens, not subscription or reseller charges.
// Recheck the linked tariffs when changing the catalog, then bump the revision.
const pricingRevision = "2026-12-29"

type rates struct {
	input, read, output                float64
	shortWrite, longWrite              float64
	imageInput, imageRead, imageOutput float64
	audioInput, audioRead              float64
}

func textRates(input, read, output float64) rates {
	return rates{input: input, read: read, output: output}
}

// OpenAI charges 30-minute and 12-hour writes at 1.25x and 2.5x.
// Claude's 5-minute and 1-hour writes use 1.25x and 2x.
func openAIWriteRates(input, read, output float64) rates {
	r := textRates(input, read, output)
	r.shortWrite, r.longWrite = input*1.25, input*2.5
	return r
}

func claudeRates(input, read, output float64) rates {
	r := textRates(input, read, output)
	r.shortWrite, r.longWrite = input*1.25, input*2
	return r
}

// Match only published IDs and well-defined version/effort suffixes. In
// particular, never guess a price from a user-supplied routing alias.
func rateID(raw string) string {
	id := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), "models/")
	for _, ns := range []string{"openai/", "anthropic/", "google/", "deepseek/"} {
		if name, ok := strings.CutPrefix(id, ns); ok {
			id = name
			break
		}
	}
	for _, layout := range []string{"2006-01-02", "20060102"} {
		if n := len(id) - len(layout); n > 1 && id[n-1] == '-' {
			if _, err := time.Parse(layout, id[n:]); err == nil {
				id = id[:n-1]
				break
			}
		}
	}
	if strings.HasPrefix(id, "claude-") || strings.HasPrefix(id, "gemini-") {
		for _, suffix := range []string{"-thinking", "-xhigh", "-high", "-medium", "-low", "-minimal"} {
			if name, ok := strings.CutSuffix(id, suffix); ok {
				id = name
				break
			}
		}
	}
	if strings.HasPrefix(id, "claude-") {
		id = strings.ReplaceAll(id, ".", "-")
	}
	return id
}

func standardRates(id string, n int64, at time.Time) rates {
	// https://developers.openai.com/api/docs/pricing.md
	// The long-context tier applies to the entire prompt including cached input.
	switch id {
	case "gpt-6.3-astra", "gpt-6.2-astra":
		return openAITier(n, openAIWriteRates(8, .4, 40))
	case "gpt-6-astra":
		return openAITier(n, openAIWriteRates(10, 1, 50))
	case "gpt-6.2-sol", "gpt-6.1-sol":
		return openAITier(n, openAIWriteRates(2, .1, 10))
	case "gpt-6-sol":
		return openAITier(n, openAIWriteRates(2, .2, 10))
	case "gpt-6.1-terra":
		return openAITier(n, openAIWriteRates(1, .05, 5))
	case "gpt-6-luna":
		return openAITier(n, openAIWriteRates(.1, .01, .5))
	case "gpt-5.6-sol":
		return openAITier(n, openAIWriteRates(5, .5, 30))
	case "gpt-5.6-terra":
		return openAITier(n, openAIWriteRates(2, .2, 12))
	case "gpt-5.6-luna":
		return openAITier(n, openAIWriteRates(.2, .02, 1.2))
	case "gpt-5.5":
		return openAITier(n, textRates(5, .5, 30))
	case "gpt-5.4":
		return openAITier(n, textRates(2.5, .25, 15))
	case "gpt-5.5-pro", "gpt-5.4-pro":
		return openAITier(n, textRates(30, 0, 180))
	case "gpt-5.4-mini":
		return textRates(.75, .075, 4.5)
	case "gpt-5.4-nano":
		return textRates(.2, .02, 1.25)
	case "gpt-5.3-codex", "gpt-5.2", "gpt-5.2-codex":
		return textRates(1.75, .175, 14)
	case "gpt-5.2-pro":
		return textRates(21, 0, 168)
	case "gpt-5.1", "gpt-5.1-codex", "gpt-5.1-codex-max", "gpt-5", "gpt-5-codex":
		return textRates(1.25, .125, 10)
	case "gpt-5-mini", "gpt-5.1-codex-mini":
		return textRates(.25, .025, 2)
	case "gpt-5-nano":
		return textRates(.05, .005, .4)
	case "o1":
		return textRates(15, 7.5, 60)
	case "o3-pro":
		return textRates(20, 0, 80)
	case "o3-mini":
		return textRates(1.10, .55, 4.4)
	case "o4-mini":
		return textRates(1.10, .275, 4.4)
	case "gpt-4.1", "o3":
		return textRates(2, .5, 8)
	case "gpt-4.1-mini":
		return textRates(.4, .1, 1.6)
	case "gpt-4.1-nano":
		return textRates(.1, .025, .4)
	case "gpt-4o":
		return textRates(2.5, 1.25, 10)
	case "gpt-4o-mini":
		return textRates(.15, .075, .6)
	case "gpt-image-1":
		return rates{input: 5, read: 1.25, imageInput: 10, imageRead: 2.5, output: 40}
	case "gpt-image-2.6", "gpt-image-2.6-sunburst", "gpt-image-2.6-flare", "gpt-image-2.5", "gpt-image-2.5-sunburst", "gpt-image-2.5-flare", "gpt-image-2":
		return rates{input: 5, read: 1.25, imageInput: 8, imageRead: 2, output: 30}

	// https://cloud.google.com/model-garden/pricing
	// https://aistudio.google.com/docs/pricing
	case "gemini-4-carbon", "gemini-4-argon":
		if !at.IsZero() && at.Before(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
			return textRates(2, .1, 10)
		}
		return textRates(4, .2, 20)
	case "gemini-4-carbon-cyber-permissive", "gemini-4-argon-cyber-permissive":
		return textRates(4, .2, 20)
	case "gemini-4-neon", "gemini-4-neon-cyber-permissive":
		return rates{input: 3, read: .15, output: 15, shortWrite: 3.75, longWrite: 3.75}
	case "gemini-4-hydrogen", "gemini-helium", "gemini-helium-cyber-permissive":
		return rates{input: 1.5, read: .075, output: 7.5, shortWrite: 1.875, longWrite: 1.875}
	case "gemini-titanium", "gemini-titanium-cyber-permissive":
		return rates{input: 6, read: .3, output: 30, shortWrite: 7.5, longWrite: 7.5}
	case "gemini-3.8-flash", "gemini-3.7-flash", "gemini-3.6-flash":
		if at.Before(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
			return textRates(.75, .075, 3.75)
		}
		return textRates(1.5, .15, 7.5)
	case "gemini-3.8-flash-cyber":
		return textRates(1.5, .15, 7.5)
	case "gemini-3.5-flash":
		return textRates(1.5, .15, 9)
	case "gemini-3.5-flash-lite":
		return textRates(.30, .03, 2.50)
	case "gemini-3.1-pro-preview", "gemini-3.1-pro", "gemini-3-pro-preview", "gemini-3-pro":
		if n > 200_000 {
			return textRates(4, .4, 18)
		}
		return textRates(2, .2, 12)
	case "gemini-3-flash-preview", "gemini-3-flash":
		return rates{input: .5, read: .05, output: 3, audioInput: 1, audioRead: .1}
	case "gemini-3.1-flash-lite", "gemini-3.1-flash-lite-preview":
		return rates{input: .25, read: .025, output: 1.5, audioInput: .5, audioRead: .05}
	case "gemini-2.5-pro":
		if n > 200_000 {
			return textRates(2.5, .25, 15)
		}
		return textRates(1.25, .125, 10)
	case "gemini-2.5-flash":
		return rates{input: .3, read: .03, output: 2.5, audioInput: 1, audioRead: .10}
	case "gemini-2.5-flash-lite":
		return rates{input: .1, read: .01, output: .4, audioInput: .3, audioRead: .03}
	case "gemini-2.5-flash-image":
		return rates{input: .3, output: 2.5, imageOutput: 30}
	case "gemini-3-pro-image", "gemini-3-pro-image-preview":
		return rates{input: 2, read: .20, output: 12, imageOutput: 120}
	case "gemini-3.1-flash-image", "gemini-3.1-flash-image-preview":
		return rates{input: .50, read: .05, output: 3, imageOutput: 60}
	case "gemini-3.1-flash-lite-image":
		return rates{input: .25, read: .025, output: 1.5, imageOutput: 30}
	case "gemini-nano-banana-3", "gemini-nano-banana-2.1":
		return rates{input: 1.50, read: .15, output: 7.5, imageOutput: 30}

	// https://platform.claude.com/docs/en/about-claude/pricing
	case "claude-fable-5-2", "claude-mythos-5-2":
		return claudeRates(8, .2, 40)
	case "claude-fable-5-1", "claude-mythos-5-1":
		return claudeRates(10, .25, 50)
	case "claude-fable-5", "claude-mythos-5":
		return claudeRates(10, 1, 50)
	case "claude-opus-5-6", "claude-opus-5-5":
		return claudeRates(4, .2, 20)
	case "claude-opus-5", "claude-opus-4-8", "claude-opus-4-8-fast", "claude-opus-4-7", "claude-opus-4-6", "claude-opus-4-5":
		return claudeRates(5, .5, 25)
	case "claude-opus-4-1", "claude-opus-4":
		return claudeRates(15, 1.5, 75)
	case "claude-sonnet-5-6", "claude-sonnet-5-5":
		return claudeRates(2, .1, 10)
	case "claude-sonnet-5":
		return claudeRates(2, .2, 10)
	case "claude-sonnet-4-6", "claude-sonnet-4-5", "claude-sonnet-4", "claude-3-7-sonnet", "claude-3-5-sonnet":
		return claudeRates(3, .3, 15)
	case "claude-haiku-5-5":
		if n > 100_000 {
			return rates{input: .5, read: .05, output: 2.5, shortWrite: .625, longWrite: 1}
		}
		return rates{input: .10, read: .01, output: .50, shortWrite: .125, longWrite: .20}
	case "claude-haiku-4-5":
		return claudeRates(1, .1, 5)
	case "claude-3-5-haiku":
		return claudeRates(.8, .08, 4)

	// https://api-docs.deepseek.com/quick_start/pricing/
	// Peak windows are evaluated for each request, including cached input.
	case "deepseek-flash", "deepseek-v4-flash", "deepseek-v4-flash-vision-exp", "deepseek-v4.1-flash", "deepseek-v4.1-flash-1214", "deepseek-v4-pro", "deepseek-v4-pro-0813":
		r := textRates(.15, .003, .60)
		if strings.HasPrefix(id, "deepseek-v4-pro") {
			r = textRates(.66, .022, 1.98)
		}
		if deepSeekPeak(at) {
			r.input *= 2
			r.read *= 2
			r.output *= 2
		}
		return r
	}
	return rates{}
}

func openAITier(n int64, r rates) rates {
	if n > 272_000 {
		r.input *= 2
		r.read *= 2
		r.output *= 1.5
		r.shortWrite *= 2
		r.longWrite *= 2
	}
	return r
}

// Peak windows fall within the same calendar date in UTC and China.
// Holiday schedules must be refreshed with the price catalog.
// https://www.beijing.gov.cn/zhengce/zhengcefagui/202511/t20251104_4258873.html
// https://www.forestry.gov.cn/lyj/1/szxx/20261105/695102.html
func deepSeekPeak(at time.Time) bool {
	t := at.UTC()
	h := t.Hour()
	if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday || !(h >= 1 && h < 4 || h >= 6 && h < 10) {
		return false
	}
	y, m, d := t.Date()
	key := int(m)*100 + d
	switch y {
	case 2026:
		return !(key <= 103 || key >= 215 && key <= 223 || key >= 404 && key <= 406 || key >= 501 && key <= 505 || key >= 619 && key <= 621 || key >= 925 && key <= 927 || key >= 1001 && key <= 1007)
	case 2027:
		return !(key <= 103 || key >= 205 && key <= 213 || key >= 403 && key <= 405 || key >= 501 && key <= 505 || key == 609 || key == 915 || key >= 1001 && key <= 1007)
	}
	return true
}
