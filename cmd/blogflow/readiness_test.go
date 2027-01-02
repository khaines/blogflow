package main

import (
	"errors"
	"testing"
	"time"
)

// The deterministic cases for the startup wait. With both listeners started
// as goroutines the first stage can catch the ops bind error before the public
// listener is bound, so a real-binary run cannot tell which stage consumed it;
// these channel cases can. waitUntilReady is two waitBinding stages sharing one
// deadline, so the cases cover every branch of both: the first stage's public
// error, ops error, deadline and no-ops-port exit, and the second stage's ops
// error (the real-world ordering where the public listener binds first and the
// ops bind fails a moment later), ops-ready and deadline. The direct
// counterexample to the #508 guarantee is the ops stage's error case: the ops
// error arrives after the public listener is bound and the wait returns it as
// a failure rather than reporting ready. #508
func TestWaitUntilReady_ChannelCases(t *testing.T) {
	opsBindErr := errors.New("ops server: listen tcp 192.0.2.1:9091: bind: can't assign requested address")
	short := 100 * time.Millisecond

	t.Run("ops error arrives first: returned, not ready", func(t *testing.T) {
		publicReady, opsReady := make(chan struct{}), make(chan struct{})
		publicErr, opsErr := make(chan error, 1), make(chan error, 1)
		opsErr <- opsBindErr
		err := waitUntilReady(publicReady, opsReady, publicErr, opsErr, short)
		var failure *startFailure
		if !errors.As(err, &failure) || !errors.Is(err, errOpsServerFailed) {
			t.Fatalf("err = %v, want the ops bind failure", err)
		}
		if failure.err != opsBindErr {
			t.Errorf("carried error = %v, want the listener's own", failure.err)
		}
	})

	t.Run("ops never ready and no error: the shared deadline ends the wait", func(t *testing.T) {
		publicReady, opsReady := make(chan struct{}), make(chan struct{})
		close(publicReady)
		err := waitUntilReady(publicReady, opsReady, nil, nil, short)
		if !errors.Is(err, errReadyTimeout) {
			t.Fatalf("err = %v, want the timeout", err)
		}
	})

	t.Run("ops ready closes: nil, both bound", func(t *testing.T) {
		publicReady, opsReady := make(chan struct{}), make(chan struct{})
		close(publicReady)
		close(opsReady)
		if err := waitUntilReady(publicReady, opsReady, nil, nil, short); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
	})

	t.Run("no ops port: nil channels, ready as soon as the public listener is", func(t *testing.T) {
		publicReady := make(chan struct{})
		done := make(chan error, 1)
		go func() { done <- waitUntilReady(publicReady, nil, nil, nil, short) }()
		close(publicReady)
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
		case <-time.After(short):
			t.Fatal("the wait ran to the timeout with no ops port; it must end when the public listener is bound")
		}
	})

	t.Run("public error: returned", func(t *testing.T) {
		publicReady := make(chan struct{})
		publicErr := make(chan error, 1)
		publicErr <- errors.New("server: listen tcp :8080: bind: address already in use")
		err := waitUntilReady(publicReady, nil, publicErr, nil, short)
		var failure *startFailure
		if !errors.As(err, &failure) || !errors.Is(err, errServerFailed) {
			t.Fatalf("err = %v, want the public bind failure", err)
		}
	})

	t.Run("a nil from an error channel is a failure, as before", func(t *testing.T) {
		publicReady := make(chan struct{})
		publicErr := make(chan error, 1)
		publicErr <- nil
		err := waitUntilReady(publicReady, nil, publicErr, nil, short)
		var failure *startFailure
		if !errors.As(err, &failure) || !errors.Is(err, errServerFailed) {
			t.Fatalf("err = %v, want the public bind failure", err)
		}
		if failure.err != nil {
			t.Errorf("carried error = %v, want nil", failure.err)
		}
	})

	// The ops stage is pinned by calling waitBinding directly with the ops
	// error already buffered and opsReady open: only the error case is ready,
	// so the select cannot pick another branch. Going through waitUntilReady
	// would not be deterministic — with publicReady closed and the ops error
	// buffered, the first stage's select has two ready cases and picks one at
	// random, so it could consume the ops error before the second stage ever
	// runs. #508
	t.Run("ops stage: ops error after the public listener is bound", func(t *testing.T) {
		opsReady := make(chan struct{})
		opsErr := make(chan error, 1)
		opsErr <- opsBindErr
		err := waitBinding(opsReady, []bindingError{{errOpsServerFailed, opsErr}}, time.After(short))
		var failure *startFailure
		if !errors.As(err, &failure) || !errors.Is(err, errOpsServerFailed) {
			t.Fatalf("err = %v, want the ops bind failure", err)
		}
		if failure.err != opsBindErr {
			t.Errorf("carried error = %v, want the listener's own", failure.err)
		}
	})

	t.Run("ops stage: a nil from the ops error channel is a failure, as before", func(t *testing.T) {
		opsReady := make(chan struct{})
		opsErr := make(chan error, 1)
		opsErr <- nil
		err := waitBinding(opsReady, []bindingError{{errOpsServerFailed, opsErr}}, time.After(short))
		var failure *startFailure
		if !errors.As(err, &failure) || !errors.Is(err, errOpsServerFailed) {
			t.Fatalf("err = %v, want the ops bind failure", err)
		}
		if failure.err != nil {
			t.Errorf("carried error = %v, want nil", failure.err)
		}
	})

	// The waitUntilReady-level counterpart to the two ops-stage cases above:
	// it pins the WIRING that hands the ops error channel to the second stage,
	// not just the branch. The public listener is already bound, so the first
	// stage returns on the closed publicReady; the ops bind error is delivered a
	// moment later, which is what makes the first stage finish first and leaves
	// the second stage as the code under test — a pre-buffered error would give
	// the first stage's select two ready cases and make it pick at random, as
	// the comment above the ops-stage cases explains. The deadline carries a
	// generous margin over the delivery delay. #508
	t.Run("ops bind fails after the public listener is bound: the second stage returns the failure", func(t *testing.T) {
		publicReady, opsReady := make(chan struct{}), make(chan struct{})
		close(publicReady)
		publicErr, opsErr := make(chan error, 1), make(chan error, 1)
		go func() {
			time.Sleep(20 * time.Millisecond)
			opsErr <- opsBindErr
		}()
		err := waitUntilReady(publicReady, opsReady, publicErr, opsErr, 3*time.Second)
		var failure *startFailure
		if !errors.As(err, &failure) || !errors.Is(err, errOpsServerFailed) {
			t.Fatalf("err = %v, want the ops bind failure", err)
		}
		if failure.err != opsBindErr {
			t.Errorf("carried error = %v, want the delivered ops bind error", failure.err)
		}
	})

	// The first stage's deadline branch, behind a guard so a mutant that makes
	// the wait block forever fails fast instead of hanging the suite. #508
	t.Run("public listener never binds and no error: the first wait's deadline ends it", func(t *testing.T) {
		publicReady := make(chan struct{})
		done := make(chan error, 1)
		go func() { done <- waitUntilReady(publicReady, nil, nil, nil, short) }()
		select {
		case err := <-done:
			if !errors.Is(err, errReadyTimeout) {
				t.Fatalf("err = %v, want the timeout", err)
			}
		case <-time.After(20 * short):
			t.Fatal("the first wait never returned; a dropped deadline case would block startup forever")
		}
	})
}
