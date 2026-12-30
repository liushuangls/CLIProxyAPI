package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type deliveryReconcileResultHook struct {
	NoopHook
	results chan Result
}

func (h *deliveryReconcileResultHook) OnResult(_ context.Context, result Result) {
	select {
	case h.results <- result:
	default:
	}
}

func TestWrapStreamResultCanceledWithQueuedFailure(t *testing.T) {
	terminal := &Error{HTTPStatus: http.StatusBadGateway, Code: ErrorCodeTransientTransport, Message: "upstream produced no output"}
	for _, tc := range []struct {
		name   string
		err    error
		paired bool
		want   int
	}{
		{"explicit upstream failure", terminal, true, 1},
		{"unpaired transient gateway error", terminal, false, 0},
		{"client cancellation", context.Canceled, false, 0},
		{"client deadline", context.DeadlineExceeded, false, 0},
		{"cancellation after error payload", context.Canceled, true, 0},
		{"deadline after error payload", context.DeadlineExceeded, true, 0},
		{"unclassified gateway error", &Error{HTTPStatus: http.StatusBadGateway}, false, 0},
		{"transport teardown", &Error{Code: ErrorCodeTransientTransport}, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hook := &deliveryReconcileResultHook{results: make(chan Result, 2)}
			manager := NewManager(nil, nil, hook)
			auth := &Auth{ID: "queued-failure", Provider: "aistudio", Status: StatusActive}
			if _, err := manager.Register(t.Context(), auth); err != nil {
				t.Fatal(err)
			}
			// Reproduce a downstream cancel before the final error chunk is consumed.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			// The executor tags the translated error payload, not the terminal
			// error itself. A duplicate error must not count as another attempt.
			var buffered []cliproxyexecutor.StreamChunk
			if tc.paired {
				buffered = []cliproxyexecutor.StreamChunk{{
					Payload: []byte("event: error\ndata: {}\n\n"), PairedTerminalError: true,
				}}
			}
			queue := make(chan cliproxyexecutor.StreamChunk, 2)
			queue <- cliproxyexecutor.StreamChunk{Err: tc.err}
			queue <- cliproxyexecutor.StreamChunk{Err: tc.err}
			close(queue)
			res := manager.wrapStreamResult(ctx, auth, auth.Provider, "model", "model", nil, buffered, queue,
				OAuthModelAliasResult{}, false, cliproxyexecutor.Options{Stream: true}, 1)
			for range res.Chunks {
			}
			if got := len(hook.results); got != tc.want {
				t.Fatalf("recorded %d results, want %d", got, tc.want)
			}
			if tc.want == 1 {
				result := <-hook.results
				if result.Success || result.Error == nil || result.Error.Code != terminal.Code || result.Error.HTTPStatus != terminal.HTTPStatus {
					t.Fatalf("unexpected terminal result: %+v", result)
				}
			}
			current, ok := manager.GetByID(auth.ID)
			if !ok || current.Unavailable || !current.NextRetryAfter.IsZero() || current.Success != 0 || int(current.Failed) != tc.want {
				t.Fatal("unexpected credential counters or cooldown after cancellation")
			}
		})
	}
}

func TestWrapStreamResultCanceledBeforeBufferedErrorPair(t *testing.T) {
	auth := &Auth{ID: "buffered-pair", Provider: "aistudio", Status: StatusActive}
	hook := &deliveryReconcileResultHook{results: make(chan Result, 2)}
	manager := NewManager(nil, nil, hook)
	if _, err := manager.Register(t.Context(), auth); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	terminal := &Error{HTTPStatus: http.StatusBadGateway, Code: ErrorCodeTransientTransport, Message: "upstream produced no output"}
	buffered := []cliproxyexecutor.StreamChunk{
		{Payload: []byte("data: {}\n\n")},
		{Payload: []byte("event: error\ndata: {}\n\n"), PairedTerminalError: true},
		{Err: terminal},
	}
	remaining := make(chan cliproxyexecutor.StreamChunk, 1)
	remaining <- cliproxyexecutor.StreamChunk{Err: terminal}
	close(remaining)
	res := manager.wrapStreamResult(ctx, auth, auth.Provider, "model", "model", nil, buffered, remaining,
		OAuthModelAliasResult{}, false, cliproxyexecutor.Options{Stream: true}, manager.nextExecutionSeq())
	// Withhold the reader until the failure is recorded. The wrapper must
	// inspect the buffered pair even when the first payload can't be sent.
	assertIssue9403UncooledFailure(t, manager, auth.ID, "model", hook.results)
	for range res.Chunks {
		t.Fatal("forwarded a chunk after cancellation")
	}
	if len(hook.results) != 0 {
		t.Fatal("duplicate terminal error was recorded twice")
	}
}

func TestWrapStreamResultFragmentedTerminalChunkReconcilesOnEarlyCancel(t *testing.T) {
	hook := &deliveryReconcileResultHook{results: make(chan Result, 4)}
	manager := NewManager(nil, nil, hook)
	auth := &Auth{ID: "auth-fragmented-terminal", Provider: "plugin-provider", Status: StatusActive}

	deliveryCtx, finishDelivery := coreusage.WithStreamDelivery(context.Background())
	ctx, cancel := context.WithCancel(deliveryCtx)
	defer cancel()

	remaining := make(chan cliproxyexecutor.StreamChunk, 3)
	remaining <- cliproxyexecutor.StreamChunk{
		Payload: []byte("event: response.completed\ndata: {\"type\":\"response."),
	}
	remaining <- cliproxyexecutor.StreamChunk{
		Payload: []byte("completed\",\"response\":{\"id\":\"resp_frag_1\",\"status\":\"completed\"}}\n\n"),
	}
	// Keep remaining open after the fragmented terminal chunks to simulate upstream
	// teardown lag while downstream completes early.

	res := manager.wrapStreamResultWithCancel(
		ctx,
		auth,
		"plugin-provider",
		"test-model",
		"test-model",
		nil,
		nil,
		remaining,
		OAuthModelAliasResult{},
		true,
		cliproxyexecutor.Options{Stream: true},
		1,
		nil,
	)

	for range 2 {
		select {
		case chunk, ok := <-res.Chunks:
			if !ok || len(chunk.Payload) == 0 {
				t.Fatalf("unexpected chunk = (%+v, ok=%v)", chunk, ok)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out reading fragmented terminal chunks")
		}
	}

	// Downstream reassembled response.completed, delivered it, and cancels early.
	finishDelivery(nil)
	cancel()

	for range res.Chunks {
	}

	select {
	case recorded := <-hook.results:
		if !recorded.Success || !recorded.CompletedResponse || recorded.AuthID != auth.ID {
			t.Fatalf("recorded result = %+v, want Success=true CompletedResponse=true AuthID=%q", recorded, auth.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for recordExecutionResult after fragmented terminal chunk")
	}
}

func TestStreamCompletionTrackerFragments(t *testing.T) {
	t.Run("split_with_trailing_newline", func(t *testing.T) {
		var tracker streamCompletionTracker
		comp, incomp := tracker.Observe([]byte("dat"))
		if comp || incomp {
			t.Fatalf("fragment 1 = (%v, %v), want (false, false)", comp, incomp)
		}
		comp, incomp = tracker.Observe([]byte("a: {\"type\":\"response."))
		if comp || incomp {
			t.Fatalf("fragment 2 = (%v, %v), want (false, false)", comp, incomp)
		}
		comp, incomp = tracker.Observe([]byte("completed\",\"response\":{\"status\":\"completed\"}}\n\n"))
		if !comp || incomp {
			t.Fatalf("fragment 3 = (%v, %v), want (true, false)", comp, incomp)
		}
	})

	t.Run("split_without_trailing_newline", func(t *testing.T) {
		var tracker streamCompletionTracker
		comp, incomp := tracker.Observe([]byte("data: {\"type\":\"response."))
		if comp || incomp {
			t.Fatalf("fragment 1 = (%v, %v), want (false, false)", comp, incomp)
		}
		comp, incomp = tracker.Observe([]byte("completed\",\"response\":{\"status\":\"completed\"}}"))
		if !comp || incomp {
			t.Fatalf("fragment 2 = (%v, %v), want (true, false)", comp, incomp)
		}
	})

	t.Run("split_incomplete_terminal", func(t *testing.T) {
		var tracker streamCompletionTracker
		comp, incomp := tracker.Observe([]byte("data: {\"type\":\"response.in"))
		if comp || incomp {
			t.Fatalf("fragment 1 = (%v, %v), want (false, false)", comp, incomp)
		}
		comp, incomp = tracker.Observe([]byte("complete\",\"response\":{\"status\":\"incomplete\"}}\n"))
		if comp || !incomp {
			t.Fatalf("fragment 2 = (%v, %v), want (false, true)", comp, incomp)
		}
	})
}

func TestWrapStreamResultIncompleteTerminalReconcilesOnEarlyCancel(t *testing.T) {
	hook := &deliveryReconcileResultHook{results: make(chan Result, 4)}
	manager := NewManager(nil, nil, hook)
	auth := &Auth{ID: "auth-incomplete-terminal", Provider: "plugin-provider", Status: StatusActive}

	deliveryCtx, finishDelivery := coreusage.WithStreamDelivery(context.Background())
	ctx, cancel := context.WithCancel(deliveryCtx)
	defer cancel()

	remaining := make(chan cliproxyexecutor.StreamChunk, 2)
	remaining <- cliproxyexecutor.StreamChunk{
		Payload: []byte("event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp_inc_1\",\"status\":\"incomplete\"}}\n\n"),
	}

	res := manager.wrapStreamResultWithCancel(
		ctx,
		auth,
		"plugin-provider",
		"test-model",
		"test-model",
		nil,
		nil,
		remaining,
		OAuthModelAliasResult{},
		true,
		cliproxyexecutor.Options{Stream: true},
		1,
		nil,
	)

	select {
	case chunk, ok := <-res.Chunks:
		if !ok || len(chunk.Payload) == 0 {
			t.Fatalf("unexpected chunk = (%+v, ok=%v)", chunk, ok)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out reading response.incomplete chunk")
	}

	// Downstream delivered response.incomplete and acknowledged delivery with nil
	// before the upstream stream reached EOF.
	finishDelivery(nil)
	cancel()

	for range res.Chunks {
	}

	select {
	case recorded := <-hook.results:
		if !recorded.Success || recorded.CompletedResponse || recorded.AuthID != auth.ID {
			t.Fatalf("recorded result = %+v, want Success=true CompletedResponse=false AuthID=%q", recorded, auth.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for recordExecutionResult after delivered response.incomplete")
	}
}
