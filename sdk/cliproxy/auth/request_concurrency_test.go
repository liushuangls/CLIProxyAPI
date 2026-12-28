package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"

	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestRequestConcurrencyGlobalFive(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&config.Config{RequestConcurrency: config.RequestConcurrencyConfig{Global: 5}})
	auth := &Auth{FileName: "file.json"}
	var wg sync.WaitGroup
	// Keep every granted scope open until all simultaneous contenders have
	// returned. A blocking implementation cannot pass this test.
	outcomes := make(chan error, 40)
	scopes := make([]*inFlightScope, cap(outcomes))
	for i := range scopes {
		scope := m.beginInFlight("")
		scopes[i] = scope
		wg.Go(func() { outcomes <- m.admitRequest(contextWithInFlightScope(t.Context(), scope), auth) })
	}
	wg.Wait()
	close(outcomes)
	accepted := 0
	for err := range outcomes {
		if err == nil {
			accepted++
			continue
		}
		if e, ok := errors.AsType[*RequestConcurrencyError](err); !ok || e.Scope != "global" || e.StatusCode() != 429 {
			t.Fatal(err)
		}
	}
	if accepted != 5 {
		t.Fatalf("admitted %d requests, want 5", accepted)
	}
	for _, s := range scopes {
		s.end()
	}
	if m.inFlightTracker.admitted != 0 || len(m.inFlightTracker.activeByTarget) != 0 {
		t.Fatal("leaked permits")
	}
}

func TestRequestConcurrencyFileOverrides(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&config.Config{RequestConcurrency: config.RequestConcurrencyConfig{Global: 5, PerFile: 1, Files: map[string]config.RequestLimit{"a.json": 2, "c.json": 0}}})
	for i, name := range []string{"a.json", "a.json", "a.json", "b.json", "b.json", "c.json", "c.json"} {
		s := m.beginInFlight("")
		defer s.end()
		err := m.admitRequest(contextWithInFlightScope(t.Context(), s), &Auth{FileName: name})
		if i == 2 || i == 4 {
			if e, ok := errors.AsType[*RequestConcurrencyError](err); !ok || e.Scope != "auth file" || e.StatusCode() != 429 {
				t.Fatalf("call %d: %v", i, err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
}
func TestRequestConcurrencyScopeSwitch(t *testing.T) {
	m := NewManager(nil, nil, nil)
	p := func(id string) *Auth {
		return &Auth{ID: id, Attributes: map[string]string{"concurrency_group": "shared"}}
	}
	ctx := t.Context()
	s := m.beginInFlight("")
	defer s.end()
	first := contextWithInFlightScope(ctx, s)
	if err := m.admitRequest(first, p("one")); err != nil {
		t.Fatal(err)
	}
	m.SetConfig(&config.Config{RequestConcurrency: config.RequestConcurrencyConfig{PerProvider: 1}})
	other := m.beginInFlight("")
	defer other.end()
	second := contextWithInFlightScope(ctx, other)
	if e, ok := errors.AsType[*RequestConcurrencyError](m.admitRequest(second, p("two"))); !ok || e.Scope != "provider" {
		t.Fatal("multiple keys bypassed the group limit after reload")
	}
	if err := m.admitRequest(first, &Auth{FileName: "f.json"}); err != nil {
		t.Fatal(err)
	}
	if err := m.admitRequest(second, p("two")); err != nil {
		t.Fatal("prior group not released", err)
	}
	s.end()
	other.end()
	if m.inFlightTracker.admitted != 0 {
		t.Fatal("slot leak")
	}
}

func TestRequestConcurrencyStreamAndCount(t *testing.T) {
	chunks := make(chan executor.StreamChunk, 1)
	chunks <- executor.StreamChunk{Payload: []byte("hello")}
	exec := &inFlightStreamExecutor{id: "request-gate", chunks: chunks}
	m := NewManager(nil, nil, nil)
	m.SetConfig(&config.Config{RequestConcurrency: config.RequestConcurrencyConfig{Global: 1}})
	m.SetRetryConfig(3, time.Second, 3)
	m.RegisterExecutor(exec)
	registerInFlightAuth(t, m, "request-gate-1", exec.id, "gate-model")
	req := executor.Request{Model: "gate-model", Payload: []byte(`{"input":"hi"}`)}
	providers := []string{exec.id}
	opts := executor.Options{}
	stream, err := m.ExecuteStream(t.Context(), providers, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	<-stream.Chunks
	_, plain := m.Execute(t.Context(), providers, req, opts)
	_, count := m.ExecuteCount(t.Context(), providers, req, opts)
	_, streamErr := m.ExecuteStream(t.Context(), providers, req, opts)
	for _, err := range []error{plain, count, streamErr} {
		if e, ok := errors.AsType[*RequestConcurrencyError](err); !ok || e.StatusCode() != 429 || e.Scope != "global" {
			t.Fatalf("unexpected error %v", err)
		}
	}
	close(chunks)
	for range stream.Chunks {
	}
	if m.inFlightTracker.admitted != 0 {
		t.Fatal("stream ended before permit released")
	}
	if a, ok := m.GetByID("request-gate-1"); !ok || a.Unavailable || a.LastError != nil {
		t.Fatal("local rejection changed credential state")
	}
}

func TestRequestConcurrencyCanceledStreamReleasesSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		m.SetConfig(&config.Config{RequestConcurrency: config.RequestConcurrencyConfig{Global: 1}})
		s := m.beginInFlight("")
		ctx, cancel := context.WithCancel(contextWithInFlightScope(t.Context(), s))
		defer cancel()
		a := &Auth{FileName: "file.json"}
		if err := m.admitRequest(ctx, a); err != nil {
			t.Fatal(err)
		}
		input := make(chan executor.StreamChunk)
		out := wrapInFlightStreamResult(&executor.StreamResult{Chunks: input}, s, ctx)
		cancel()
		synctest.Wait()
		next := m.beginInFlight("")
		defer next.end()
		if err := m.admitRequest(contextWithInFlightScope(t.Context(), next), a); err != nil {
			t.Fatal(err)
		}
		close(input)
		for range out.Chunks {
		}
		if m.inFlightTracker.admitted != 1 {
			t.Fatal("canceled stream released twice")
		}
	})
}
