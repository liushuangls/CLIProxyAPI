package usagehistory

import (
	"context"
	"encoding/binary"
	"hash/maphash"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// CacheDiagnosis is the only comparison data saved with an event. It describes
// observable differences, not the provider's private tokenization or cache state.
type CacheDiagnosis struct {
	Reason             string     `json:"reason"`
	PreviousAt         *time.Time `json:"previous_at,omitempty"`
	PreviousRead       int64      `json:"previous_read"`
	Message            int        `json:"message,omitempty"`
	PreviousTTLSeconds int64      `json:"previous_ttl_seconds,omitempty"`
}

// Prompt holds process-local fingerprints only. Neither the original text nor
// these fingerprints are persisted or added to the public usage record.
type Prompt struct {
	tools, system, key uint64
	messages           []uint64
}

type promptContextKey struct{}

var promptSeed = maphash.MakeSeed()

func fingerprint(parts ...string) uint64 {
	var h maphash.Hash
	h.SetSeed(promptSeed)
	for _, part := range parts {
		var size [8]byte
		binary.LittleEndian.PutUint64(size[:], uint64(len(part)))
		h.Write(size[:])
		h.WriteString(part)
	}
	return h.Sum64()
}

// Ignore moving cache markers and the per-request Claude billing preamble.
// Only descend through protocol envelopes, never into arbitrary tool arguments.
func contentHash(node ojson.Result, system bool) uint64 {
	var h maphash.Hash
	h.SetSeed(promptSeed)
	var write func(ojson.Result, int)
	write = func(v ojson.Result, depth int) {
		if depth > 0 && v.IsArray() {
			h.WriteByte('[')
			v.ForEach(func(_, item ojson.Result) bool {
				if system && strings.HasPrefix(item.Get("text").String(), "x-anthropic-billing-header:") {
					return true
				}
				write(item, depth-1)
				return true
			})
			h.WriteByte(']')
		} else if depth > 0 && v.IsObject() {
			h.WriteByte('{')
			v.ForEach(func(k, field ojson.Result) bool {
				if k.Str == "cache_control" {
					return true
				}
				h.WriteString(k.Raw)
				if k.Str == "content" || k.Str == "parts" {
					write(field, depth-1)
				} else {
					h.WriteString(field.Raw)
				}
				h.WriteByte(0)
				return true
			})
			h.WriteByte('}')
		} else {
			h.WriteString(v.Raw)
		}
		h.WriteByte(0)
	}
	write(node, 3)
	return h.Sum64()
}

const maxPromptMessages = 2048

// CapturePrompt reads the final translated payload synchronously. No payload
// slice or JSON node may escape into the asynchronous usage dispatcher.
func CapturePrompt(payload []byte) *Prompt {
	root := util.ParseGJSONBytesNoCopy(payload)
	if !root.IsObject() {
		return nil
	}
	// Read the envelope once. Large messages must not be rescanned for every
	// absent optional field. A server-side continuation has no complete prefix.
	var messages, system, tools, cacheKey, cachedContent ojson.Result
	var continuation bool
	var readEnvelope func(ojson.Result, int)
	readEnvelope = func(obj ojson.Result, depth int) {
		obj.ForEach(func(k, v ojson.Result) bool {
			switch k.Str {
			case "request", "interaction":
				if depth == 0 && v.IsObject() {
					readEnvelope(v, depth+1)
				}
			case "previous_response_id", "previous_interaction_id":
				continuation = continuation || v.String() != ""
			case "system", "instructions", "systemInstruction", "system_instruction":
				system = v
			case "messages", "contents", "input":
				messages = v
			case "tools":
				tools = v
			case "prompt_cache_key":
				cacheKey = v
			case "cachedContent", "cached_content":
				cachedContent = v
			}
			return true
		})
	}
	readEnvelope(root, 0)
	if continuation || (!messages.IsArray() && messages.Type != ojson.String) {
		return nil
	}
	prompt := &Prompt{
		tools:  contentHash(tools, false),
		system: contentHash(system, true),
		key:    fingerprint(cacheKey.Raw, cachedContent.Raw),
	}
	if messages.IsArray() {
		messages.ForEach(func(_, message ojson.Result) bool {
			prompt.messages = append(prompt.messages, contentHash(message, false))
			return len(prompt.messages) <= maxPromptMessages
		})
	} else {
		prompt.messages = []uint64{contentHash(messages, false)}
	}
	if len(prompt.messages) == 0 || len(prompt.messages) > maxPromptMessages {
		return nil
	}
	return prompt
}

// WithPrompt carries a snapshot only as far as the in-process history sink.
func WithPrompt(ctx context.Context, prompt *Prompt) context.Context {
	if prompt == nil || ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, promptContextKey{}, prompt)
}

type previousPrompt struct {
	prompt       *Prompt
	at, finished time.Time
	read, ttl    int64
}

// Only report a TTL when the previous write was attributed to a single bucket.
func writeTTL(detail usage.Detail, written int64) int64 {
	if written <= 0 {
		return 0
	}
	for _, v := range []struct {
		tokens  *int64
		seconds int64
	}{
		{detail.CacheCreation5mTokens, 300}, {detail.CacheCreation30mTokens, 1800},
		{detail.CacheCreation1hTokens, 3600}, {detail.CacheCreation12hTokens, 43200},
	} {
		if v.tokens != nil && *v.tokens == written {
			return v.seconds
		}
	}
	return 0
}

func (p *Prompt) compare(previous *Prompt) (string, int) {
	switch {
	case p.key != previous.key:
		return "cache_key", 0
	case p.tools != previous.tools:
		return "tools", 0
	case p.system != previous.system:
		return "system", 0
	}
	for i, digest := range previous.messages {
		if i >= len(p.messages) {
			return "shorter", 0
		}
		if p.messages[i] != digest {
			return "message", i + 1
		}
	}
	return "same", 0
}

// Called only in the serialized write transaction after execution deduplication.
func (s *Store) diagnose(ctx context.Context, r usage.Record, e Event, p *Prompt) *CacheDiagnosis {
	if e.Failed || e.AdditionalUsage || !usage.GenerateEnabled(r.Generate) || e.Tokens.Input == 0 || e.Quality != usage.TokenAccountingQualityComplete {
		return nil
	}
	session := r.SessionID
	if session == "" {
		session = util.SessionIDFromContext(ctx)
	}
	if session == "" || p == nil {
		if e.Tokens.CacheRead != 0 {
			return nil
		}
		if session == "" {
			return &CacheDiagnosis{Reason: "no_session"}
		}
		return &CacheDiagnosis{Reason: "unavailable"}
	}
	scope := fingerprint(r.APIKey, r.AccessProvider, r.AuthIndex, r.AuthID, r.Provider, r.Model, r.ResponseModel, session)
	last := s.prompts.GetOrAdd(scope, func() *previousPrompt { return &previousPrompt{} })
	if last.prompt != nil && !e.Timestamp.After(last.at) {
		if e.Tokens.CacheRead == 0 {
			return &CacheDiagnosis{Reason: "overlap"}
		}
		return nil
	}
	prior := *last
	*last = previousPrompt{prompt: p, at: e.Timestamp, finished: e.Timestamp.Add(r.Latency), read: e.Tokens.CacheRead, ttl: writeTTL(r.Detail, e.Tokens.CacheWrite)}
	if e.Tokens.CacheRead > 0 && e.Tokens.CacheRead >= prior.read {
		return nil
	}
	if prior.prompt == nil || prior.at.Before(s.cutoff()) {
		return &CacheDiagnosis{Reason: "first"}
	}
	if e.Timestamp.Before(prior.finished) {
		return &CacheDiagnosis{Reason: "overlap"}
	}
	reason, message := p.compare(prior.prompt)
	return &CacheDiagnosis{Reason: reason, Message: message, PreviousAt: &prior.at, PreviousRead: prior.read, PreviousTTLSeconds: prior.ttl}
}
