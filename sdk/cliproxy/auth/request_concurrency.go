package auth

import (
	"context"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// RequestConcurrencyError is a local admission refusal. It must not be retried
// against a different account or treated as an upstream quota observation.
type RequestConcurrencyError struct{ Scope string }

func (e *RequestConcurrencyError) Error() string {
	return e.Scope + " request concurrency limit reached"
}
func (*RequestConcurrencyError) StatusCode() int     { return http.StatusTooManyRequests }
func (*RequestConcurrencyError) ErrorCode() string   { return "request_concurrency_exceeded" }
func (*RequestConcurrencyError) IsRequestStop() bool { return true }

type requestTarget struct{ kind, name string }

func targetForAuth(a *Auth) requestTarget {
	if group := a.Attributes["concurrency_group"]; group != "" {
		return requestTarget{"provider", group}
	}
	if IsConfigAPIKeyAuth(a) || strings.HasPrefix(a.Attributes["source"], "config:") {
		// Flat SDK configs without v8 provenance have one credential per entry.
		return requestTarget{"provider", a.ID}
	}
	if name := strings.TrimSpace(a.FileName); name != "" {
		return requestTarget{"auth file", name}
	}
	if a.Attributes["path"] != "" {
		return requestTarget{"auth file", a.ID}
	}
	return requestTarget{}
}

func (t requestTarget) limit(c config.RequestConcurrencyConfig) config.RequestLimit {
	switch t.kind {
	case "auth file":
		if n, ok := c.Files[t.name]; ok {
			return n
		}
		return c.PerFile
	case "provider":
		if n, ok := c.Providers[t.name]; ok {
			return n
		}
		return c.PerProvider
	default:
		return 0
	}
}

func (s *inFlightScope) releaseSlotLocked() {
	if !s.admitted {
		return
	}
	t := s.tracker
	t.admitted--
	t.activeByTarget[s.target]--
	if t.activeByTarget[s.target] == 0 {
		delete(t.activeByTarget, s.target)
	}
	s.admitted = false
}

func (s *inFlightScope) releaseSlot() {
	if s == nil {
		return
	}
	s.tracker.mu.Lock()
	defer s.tracker.mu.Unlock()
	s.releaseSlotLocked()
}

// The standalone in-flight scope already follows cancellation and stream end.
// Check and acquire both limits atomically. Track even unlimited executions so
// enabling limits on reload does not grant extra slots to new requests.
func (m *Manager) admitRequest(ctx context.Context, auth *Auth) error {
	scope, _ := ctx.Value(inFlightScopeContextKey{}).(*inFlightScope)
	if scope == nil {
		return nil
	}
	target := targetForAuth(auth)
	t := scope.tracker
	t.mu.Lock()
	defer t.mu.Unlock()
	// A failover may use a different credential within the same request.
	scope.releaseSlotLocked()
	if cfg, _ := m.runtimeConfig.Load().(*config.Config); cfg != nil {
		limits := cfg.RequestConcurrency
		if n := int(limits.Global); n > 0 && t.admitted >= n {
			return &RequestConcurrencyError{Scope: "global"}
		}
		if n := int(target.limit(limits)); n > 0 && t.activeByTarget[target] >= n {
			return &RequestConcurrencyError{Scope: target.kind}
		}
	}
	if t.activeByTarget == nil {
		t.activeByTarget = make(map[requestTarget]int)
	}
	t.admitted++
	t.activeByTarget[target]++
	scope.admitted = true
	scope.target = target
	return nil
}
