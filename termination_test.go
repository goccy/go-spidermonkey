package spidermonkey_test

// What ends an interpreter other than Close, and what a caller can still do
// with one that has ended: a script inside a builtin that never looks for an
// interrupt, a trap of the engine, and calls after Close.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	spidermonkey "github.com/goccy/go-spidermonkey"
)

// uninterruptible spends minutes in one native substring search (its worst
// case, quadratic in the length), which never looks for an interrupt. The search
// calls needle, a host function (see cancelledByNeedle), for what to search for:
// what needle does happens inside the search.
const uninterruptible = `"a".repeat(1 << 23).indexOf({ toString: needle })`

func newInterpreter(t *testing.T) *spidermonkey.JS {
	t.Helper()
	js, err := spidermonkey.New(spidermonkey.Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { js.Close() })
	return js
}

func wantTerminated(t *testing.T, js *spidermonkey.JS) {
	t.Helper()
	if _, err := js.Eval(context.Background(), "1"); !errors.Is(err, spidermonkey.ErrTerminated) {
		t.Errorf("Eval on an ended interpreter: err = %v, want ErrTerminated", err)
	}
	if err := js.Close(); err != nil {
		t.Errorf("Close of an ended interpreter: %v", err)
	}
	if _, err := js.Eval(context.Background(), "1"); !errors.Is(err, spidermonkey.ErrClosed) {
		t.Errorf("Eval after Close: err = %v, want ErrClosed", err)
	}
}

// cancelledByNeedle returns a context that needle, defined here, cancels. No
// JavaScript runs between that and the search, so the interrupt is never seen.
func cancelledByNeedle(t *testing.T, js *spidermonkey.JS, size int) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := js.Global().DefineFunc("needle", func(spidermonkey.Config, []spidermonkey.Value) (spidermonkey.Value, error) {
		cancel()
		return spidermonkey.ValueOf(strings.Repeat("a", size) + "b"), nil
	}); err != nil {
		t.Fatal(err)
	}
	return ctx
}

func TestContextStopsBuiltinThatIgnoresInterrupts(t *testing.T) {
	t.Parallel()
	js := newInterpreter(t)
	ctx := cancelledByNeedle(t, js, 1<<22)
	_, err := js.Eval(ctx, uninterruptible)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, spidermonkey.ErrTerminated) {
		t.Fatalf("err = %v, want both Canceled and ErrTerminated", err)
	}
	wantTerminated(t, js)
}

// The call that is stopped was made by a host function, so guest code of the
// outer script waits below it. That code must not run on.
func TestStopInsideHostFunctionEndsOuterScript(t *testing.T) {
	t.Parallel()
	js := newInterpreter(t)
	ctx := cancelledByNeedle(t, js, 1<<22)
	var inner error
	resumed := false
	global := js.Global()
	if err := global.DefineFunc("nested", func(spidermonkey.Config, []spidermonkey.Value) (spidermonkey.Value, error) {
		_, inner = js.Eval(ctx, uninterruptible)
		return spidermonkey.Undefined(), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := global.DefineFunc("resumed", func(spidermonkey.Config, []spidermonkey.Value) (spidermonkey.Value, error) {
		resumed = true
		return spidermonkey.Undefined(), nil
	}); err != nil {
		t.Fatal(err)
	}
	_, err := js.Eval(context.Background(), `try { nested() } catch {} resumed()`)
	if !errors.Is(inner, spidermonkey.ErrTerminated) {
		t.Errorf("inner err = %v, want ErrTerminated", inner)
	}
	if !errors.Is(err, spidermonkey.ErrTerminated) {
		t.Errorf("outer err = %v, want ErrTerminated", err)
	}
	if resumed {
		t.Error("the outer script ran on after the interpreter ended")
	}
	wantTerminated(t, js)
}

// A host function that outlasts the grace period is not guest code running on:
// the interrupt ends the script when the function returns, and the interpreter
// stays usable.
func TestCancelDuringSlowHostFunctionKeepsInterpreter(t *testing.T) {
	t.Parallel()
	js := newInterpreter(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := js.Global().DefineFunc("slow", func(spidermonkey.Config, []spidermonkey.Value) (spidermonkey.Value, error) {
		cancel()
		time.Sleep(1500 * time.Millisecond)
		return spidermonkey.Undefined(), nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.Eval(ctx, `slow(); while (true) {}`); err != context.Canceled {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	r, err := js.Eval(context.Background(), "1 + 1")
	if err != nil || r.Value.String() != "2" {
		t.Fatalf("Eval after the interrupt = %v, %v", r, err)
	}
}

// Stopping an interpreter that has had agents could end the host process, so
// the call is waited for instead.
func TestCancelWithAgentsWaitsForBuiltin(t *testing.T) {
	t.Parallel()
	js := newInterpreter(t)
	agents := js.Agents()
	if _, err := agents.Spawn("", `__agent__.post("done")`); err != nil {
		t.Fatal(err)
	}
	receiveOne(t, agents)

	ctx := cancelledByNeedle(t, js, 1<<16)
	_, err := js.Eval(ctx, `"a".repeat(1 << 17).indexOf({ toString: needle })`)
	if err != nil && err != context.Canceled {
		t.Fatalf("err = %v, want none or Canceled", err)
	}
	if _, err := js.Eval(context.Background(), "1"); err != nil {
		t.Fatalf("the interpreter ended: %v", err)
	}
}

// Without another agent nobody could ever wake this wait: the engine traps.
func TestTrapEndsInterpreter(t *testing.T) {
	t.Parallel()
	js := newInterpreter(t)
	_, err := js.Eval(context.Background(), `Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0)`)
	if !errors.Is(err, spidermonkey.ErrTerminated) {
		t.Fatalf("err = %v, want ErrTerminated", err)
	}
	wantTerminated(t, js)
}

func TestCallsRacingCloseFailCleanly(t *testing.T) {
	t.Parallel()
	js := newInterpreter(t)
	ended := make(chan error)
	for range 8 {
		go func() {
			for {
				ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
				_, err := js.Eval(ctx, "for (let i = 0; i < 1e5; i++);")
				cancel()
				if err != nil && err != context.DeadlineExceeded {
					ended <- err
					return
				}
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	if err := js.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	for range 8 {
		if err := <-ended; !errors.Is(err, spidermonkey.ErrClosed) {
			t.Errorf("err = %v, want ErrClosed", err)
		}
	}
	if err := js.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestConcurrentCloseClosesOnce(t *testing.T) {
	t.Parallel()
	for range 20 {
		js, err := spidermonkey.New(spidermonkey.Config{})
		if err != nil {
			t.Fatal(err)
		}
		js.Global()
		closed := make(chan error)
		for range 4 {
			go func() { closed <- js.Close() }()
		}
		for range 4 {
			if err := <-closed; err != nil {
				t.Errorf("Close: %v", err)
			}
		}
	}
}

// A call whose context ends while it waits for the interpreter is given up; the
// call that holds the interpreter is somebody else's and runs to its end.
func TestCancelWhileWaitingSparesRunningCall(t *testing.T) {
	t.Parallel()
	js := newInterpreter(t)
	started := make(chan struct{})
	if err := js.Global().DefineFunc("started", func(spidermonkey.Config, []spidermonkey.Value) (spidermonkey.Value, error) {
		close(started)
		return spidermonkey.Undefined(), nil
	}); err != nil {
		t.Fatal(err)
	}
	running := make(chan error, 1)
	go func() {
		// A builtin that outlasts the grace period and sees no interrupt.
		_, err := js.Eval(context.Background(), `started(); "a".repeat(1 << 17).indexOf("a".repeat(1 << 16) + "b")`)
		running <- err
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	for {
		// The waiting call may also win the lock and simply succeed.
		if _, err := js.Eval(ctx, "1"); err != nil {
			if err != context.DeadlineExceeded {
				t.Errorf("waiting call: err = %v, want DeadlineExceeded", err)
			}
			break
		}
	}
	if err := <-running; err != nil {
		t.Errorf("running call: %v", err)
	}
	if _, err := js.Eval(context.Background(), "1"); err != nil {
		t.Errorf("Eval afterwards: %v", err)
	}
}

// The interrupt of a cancelled call must not reach the call after it.
func TestLateInterruptDoesNotReachNextCall(t *testing.T) {
	t.Parallel()
	js := newInterpreter(t)
	for i := range 300 {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(time.Duration(i) * time.Microsecond)
			cancel()
		}()
		js.Eval(ctx, "for (let i = 0; i < 300; i++);")
		cancel()
		r, err := js.Eval(context.Background(), "for (var n = 0; n < 100; n++); n")
		if err != nil || r.Error != nil || r.Value.String() != "100" {
			t.Fatalf("call after cancelled call %d = %+v, %v", i, r, err)
		}
	}
}

// A nested script consumes the interrupt; the outer one must get its own.
func TestNestedScriptDoesNotConsumeOuterInterrupt(t *testing.T) {
	t.Parallel()
	js := newInterpreter(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := js.Global().DefineFunc("nested", func(spidermonkey.Config, []spidermonkey.Value) (spidermonkey.Value, error) {
		cancel()
		js.Eval(context.Background(), "while (true) {}")
		return spidermonkey.Undefined(), nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.Eval(ctx, "nested(); while (true) {}"); err != context.Canceled {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if _, err := js.Eval(context.Background(), "1"); err != nil {
		t.Fatalf("the interpreter ended: %v", err)
	}
}
