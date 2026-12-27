package usagehistory

import (
	"context"
	"encoding/binary"
	"hash/maphash"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// CacheDiagnosis is the only comparison data saved with an event. It describes
// observable differences, not the provider's private tokenization or cache state.
type CacheDiagnosis struct {
	ThinkingChanged       bool       `json:"thinking_changed,omitempty"`
	GenerationChanged     bool       `json:"generation_changed,omitempty"`
	PreviousThinkingLevel string     `json:"previous_thinking_level,omitempty"`
	ThinkingLevel         string     `json:"thinking_level,omitempty"`
	PreviousReadMissing   bool       `json:"previous_read_missing,omitempty"`
	Reason                string     `json:"reason"`
	Source                string     `json:"source,omitempty"`
	CommonMessages        int        `json:"common_messages,omitempty"`
	PreviousFinishedAt    *time.Time `json:"previous_finished_at,omitempty"`
	PreviousAt            *time.Time `json:"previous_at,omitempty"`
	PreviousRead          int64      `json:"previous_read"`
	Message               int        `json:"message,omitempty"`
	PreviousTTLSeconds    int64      `json:"previous_ttl_seconds,omitempty"`
}

// Prompt holds process-local fingerprints only. Neither the original text nor
// these fingerprints are persisted or added to the public usage record.
type Prompt struct {
	tools, system, key   uint64
	thinking, generation uint64
	thinkingLevel        string
	messages             []uint64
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
	return contentHashWithID(node, system, "")
}

func contentHashWithID(node ojson.Result, system bool, finalID string) uint64 {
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
				if depth == 3 && k.Str == "id" && finalID != "" {
					h.WriteString(finalID)
				} else if k.Str == "content" || k.Str == "parts" {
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

// Compare Gemini settings separately from message prefixes. Only a known
// level name can be displayed. Schema contents and other values stay private.
func (p *Prompt) captureGeneration(config ojson.Result) {
	if !config.IsObject() {
		return
	}
	var thinking, generation []string
	add := func(name string, v ojson.Result, isThinking bool) {
		value := v.Raw
		if v.IsObject() || v.IsArray() {
			// Ignore object key order but preserve array order and schema field names.
			var nested any
			if err := json.Unmarshal([]byte(value), &nested); err == nil {
				if canonical, errMarshal := json.Marshal(nested); errMarshal == nil {
					value = string(canonical)
				}
			}
		}
		if name == "thinkinglevel" {
			value = strings.ToUpper(strings.TrimSpace(v.String()))
			switch value {
			case "MINIMAL", "LOW", "MEDIUM", "HIGH":
				p.thinkingLevel = strings.Clone(value)
			}
		}
		if isThinking {
			thinking = append(thinking, name+"="+value)
		} else {
			generation = append(generation, name+"="+value)
		}
	}
	normalize := func(key string) string {
		return strings.ToLower(strings.ReplaceAll(key, "_", ""))
	}
	config.ForEach(func(key, value ojson.Result) bool {
		name := normalize(key.Str)
		if name == "thinkingconfig" && value.IsObject() {
			value.ForEach(func(k, v ojson.Result) bool {
				add(normalize(k.Str), v, true)
				return true
			})
		} else {
			add(name, value, name == "thinkinglevel" || name == "thinkingbudget")
		}
		return true
	})
	if len(thinking) > 0 {
		slices.Sort(thinking)
		p.thinking = fingerprint(thinking...)
	}
	if len(generation) > 0 {
		slices.Sort(generation)
		p.generation = fingerprint(generation...)
	}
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
	var messages, system, tools, cacheKey, cachedContent, generation ojson.Result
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
			case "generationConfig", "generation_config":
				generation = v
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
	if continuation {
		return nil
	}
	prompt := capturePrefix(system, tools, cacheKey, cachedContent)
	prompt.captureGeneration(generation)
	return prompt.captureMessages(messages)
}

func capturePrefix(system, tools, cacheKey, cachedContent ojson.Result) *Prompt {
	return &Prompt{
		tools:  contentHash(tools, false),
		system: contentHash(system, true),
		key:    fingerprint(cacheKey.Raw, cachedContent.Raw),
	}
}

// CaptureCodexPromptDoc snapshots finalized Responses inputs without serializing
// the request. Callers invalidate items after payload rules. No JSON views escape.
func CaptureCodexPromptDoc(doc *ojson.Doc, items []ojson.Result) *Prompt {
	if doc == nil || doc.Len() == 0 || doc.Get("previous_response_id").String() != "" {
		return nil
	}
	p := capturePrefix(doc.Get("instructions"), doc.Get("tools"), doc.Get("prompt_cache_key"), ojson.Result{})
	if items == nil {
		return p.captureMessages(doc.Get("input"))
	}
	if len(items) == 0 || len(items) > maxPromptMessages {
		return nil
	}
	p.messages = make([]uint64, len(items))
	for i, item := range items {
		// Looking up a rewritten message would copy its inline images. Only
		// the ID can differ between a sanitized item view and the document.
		var finalID string
		if item.Get("id").Type == ojson.String {
			finalID = doc.Get("input." + strconv.Itoa(i) + ".id").Raw
		}
		p.messages[i] = contentHashWithID(item, false, finalID)
	}
	return p
}

func (prompt *Prompt) captureMessages(messages ojson.Result) *Prompt {
	if messages.IsArray() {
		messages.ForEach(func(_, message ojson.Result) bool {
			prompt.messages = append(prompt.messages, contentHash(message, false))
			return len(prompt.messages) <= maxPromptMessages
		})
	} else if messages.Type == ojson.String {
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

type forkContextKey struct{}
type forkSource struct{ session, original uint64 }

// WithForkSource carries only the matched binding fingerprints. ParentSessionID
// remains the logical branch point, which need not have issued any request.
func WithForkSource(ctx context.Context, session, original string) context.Context {
	if ctx == nil || session == "" || original == "" || session == original {
		return ctx
	}
	return context.WithValue(ctx, forkContextKey{}, forkSource{fingerprint(session), fingerprint(original)})
}

type previousPrompt struct {
	scope, session uint64
	prompt         *Prompt
	at, finished   time.Time
	read, ttl      int64
	readMissing    bool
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

func (p *Prompt) commonMessages(previous *Prompt) int {
	for i := range min(len(p.messages), len(previous.messages)) {
		if p.messages[i] != previous.messages[i] {
			return i
		}
	}
	return min(len(p.messages), len(previous.messages))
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
	n := p.commonMessages(previous)
	switch {
	case n == len(previous.messages):
		return "same", 0
	case n == len(p.messages):
		return "shorter", 0
	default:
		return "message", n + 1
	}
}

// Keep a bounded history of successful requests, including older turns within
// a session. A fork may have more in common with an older turn than the latest.
const maxRecentPrompts = 512

func (s *Store) rememberPrompt(current previousPrompt) {
	if len(s.prompts) < maxRecentPrompts {
		s.prompts = append(s.prompts, current)
		return
	}
	s.prompts[s.nextPrompt] = current
	s.nextPrompt = (s.nextPrompt + 1) % maxRecentPrompts
}

// Prefer known lineage. Without it, a shared system prompt or one common
// greeting is insufficient evidence. Break equal prefix lengths by recency.
func (s *Store) findPrevious(current previousPrompt, hasSession, identified bool, original, parent uint64) (previousPrompt, string) {
	var best previousPrompt
	var source string
	bestRank, bestPrefix := 0, 0
	cutoff := s.cutoff()
	for i := range s.prompts {
		candidate := &s.prompts[i]
		if candidate.scope != current.scope || candidate.at.Before(cutoff) {
			continue
		}
		rank, prefix, kind := 0, 0, ""
		switch {
		case hasSession && candidate.session == current.session:
			rank, kind = 4, "session"
		case !identified || !candidate.at.Before(current.at) || candidate.finished.After(current.at):
			continue
		case original != 0 && candidate.session == original:
			rank, kind = 3, "parent"
		case parent != 0 && candidate.session == parent:
			rank, kind = 2, "parent"
		default:
			if bestRank > 1 {
				continue
			}
			prefix = current.prompt.commonMessages(candidate.prompt)
			if prefix < 2 {
				continue
			}
			rank, kind = 1, "similar"
		}
		if rank > bestRank || (rank == bestRank && (prefix > bestPrefix || (prefix == bestPrefix && candidate.at.After(best.at)))) {
			best, source, bestRank, bestPrefix = *candidate, kind, rank, prefix
		}
	}
	return best, source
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
	identified := strings.TrimSpace(r.APIKey) != ""
	if p == nil || (session == "" && !identified) {
		if e.Tokens.CacheRead != 0 {
			return nil
		}
		if session == "" {
			return &CacheDiagnosis{Reason: "no_session"}
		}
		return &CacheDiagnosis{Reason: "unavailable"}
	}
	current := previousPrompt{
		scope:   fingerprint(r.APIKey, r.AccessProvider, r.AuthIndex, r.AuthID, r.Provider, r.Model, r.ResponseModel),
		session: fingerprint(session), prompt: p, at: e.Timestamp,
		finished: e.Timestamp.Add(max(r.Latency, 0)), read: e.Tokens.CacheRead,
		ttl:         writeTTL(r.Detail, e.Tokens.CacheWrite),
		readMissing: e.CacheReadReport == usage.CacheReadMissing,
	}
	var original, parent uint64
	if ctx != nil {
		if fork, ok := ctx.Value(forkContextKey{}).(forkSource); ok && fork.session == current.session {
			original = fork.original
		}
	}
	if r.ParentSessionID != "" && r.ParentSessionID != session {
		parent = fingerprint(r.ParentSessionID)
	}
	prior, source := s.findPrevious(current, session != "", identified, original, parent)
	if source == "session" && !current.at.After(prior.at) {
		if current.read == 0 {
			return &CacheDiagnosis{Reason: "overlap"}
		}
		return nil
	}
	s.rememberPrompt(current)
	if prior.prompt == nil {
		if current.read > 0 {
			return nil
		}
		if session == "" {
			return &CacheDiagnosis{Reason: "no_session"}
		}
		return &CacheDiagnosis{Reason: "first"}
	}
	thinkingChanged := p.thinking != prior.prompt.thinking
	generationChanged := p.generation != prior.prompt.generation
	if current.read > 0 && current.read >= prior.read && !thinkingChanged && !generationChanged {
		return nil
	}
	if current.at.Before(prior.finished) {
		return &CacheDiagnosis{Reason: "overlap"}
	}
	reason, message := p.compare(prior.prompt)
	diagnosis := &CacheDiagnosis{
		ThinkingChanged: thinkingChanged, GenerationChanged: generationChanged,
		PreviousReadMissing: prior.readMissing,
		Reason:              reason, Source: source, Message: message, CommonMessages: p.commonMessages(prior.prompt),
		PreviousAt: &prior.at, PreviousFinishedAt: &prior.finished,
		PreviousRead: prior.read, PreviousTTLSeconds: prior.ttl,
	}
	if thinkingChanged && p.thinkingLevel != prior.prompt.thinkingLevel {
		diagnosis.ThinkingLevel = p.thinkingLevel
		diagnosis.PreviousThinkingLevel = prior.prompt.thinkingLevel
	}
	return diagnosis
}
