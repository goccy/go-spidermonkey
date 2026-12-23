package internal

// Hand-written per-instance surface over the generated bridge.
//
// The generated functions in spidermonkey.go (JsEval, JsGlobal, ...) route
// through module()/globalModule — a single process-wide instance. go-spidermonkey
// instead runs many interpreters concurrently and in isolation, each on its own
// wasm module (its own linear memory, so the C++ "globals" g_cx/g_global live in
// per-module memory). JS below is that per-instance handle: every method drives
// THIS instance's module via js.m.invoke, so there is no global module.
//
// The method IDs and their generated entry points are hand-maintained (see mid*
// and invokers below). They do NOT auto-follow a proto change the way the
// generated functions do — the service numbers its RPCs alphabetically, so ONE
// added method renumbers every later one; re-check the table against
// spidermonkey.go on every regeneration. Everything funnels through the one
// invokeMethod helper, so callers (including the public API) only ever call
// methods; they never touch invoke, an ID or an entry point.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	wasm2go "github.com/goccy/spidermonkeywasm2go"
	"github.com/goccy/spidermonkeywasm2go/base"
)

// ModuleLoaderKey is the reserved go_host_call key the C++ module-resolve hook
// uses to fetch a module's source on a registry miss. It is NUL-prefixed so it
// can never collide with a host function name. An env that recognises it is the
// ES module loader: args are the JSON array [specifier, referrer] and the reply
// is 'R' + the raw module source (or 'E' + an error message) — raw, not JSON,
// because module source is bytes, not a value.
const ModuleLoaderKey = "\x00module-load"

// Reserved go_host_call keys for the agent-side primitives (__agent__ in a
// spawned agent's global). They arrive on the AGENT's goroutine — concurrently
// with main-thread work — and the host owns all communication policy behind
// them. NUL-prefixed like the module loader's key.
const (
	// AgentReceiveKey: args [id]. The host may block this agent's goroutine
	// until it has a value; the reply is 'R' + a clone-handle decimal, or
	// 'E' + message (shutdown / refusal), which unwinds the agent script.
	// This is the BROADCAST channel (one latched value to every agent).
	AgentReceiveKey = "\x00agent-receive"
	// AgentInboxKey: args [id]. Like AgentReceiveKey but the POINT-TO-POINT
	// channel — blocks until this specific agent's inbox has a message
	// (Send delivers per-agent, FIFO). Reply is 'R' + a clone-handle decimal
	// or 'E' + message. This is what a Worker's onmessage is built on.
	AgentInboxKey = "\x00agent-inbox"
	// AgentTryInboxKey: args [id]. NON-blocking inbox poll — reply is 'R' + a
	// clone-handle decimal when a message is waiting, or 'R' with an empty
	// payload when the inbox is empty. An async Worker event loop polls this
	// (yielding to the job queue via a timed Atomics.waitAsync between polls),
	// so an async onmessage's promises still drain.
	AgentTryInboxKey = "\x00agent-try-inbox"
	// AgentPostKey: args [id, cloneHandle]. The host owns the handle from
	// here (JsCloneRead + JsCloneFree on its own thread). Reply 'R'.
	AgentPostKey = "\x00agent-post"
	// AgentSleepKey: args [id, ms]. The host blocks this agent's goroutine
	// for ms milliseconds. Reply 'R'.
	AgentSleepKey = "\x00agent-sleep"
	// AgentNowKey: args [id]. Reply 'R' + monotonic milliseconds (decimal).
	AgentNowKey = "\x00agent-now"
	// AgentExitKey: args [id]; the agent's thread is ending. Reply ignored.
	AgentExitKey = "\x00agent-exit"
)

// Method IDs of the bridge service (service 0). An ID is the RPC's index in
// the generated service, which protoc-gen-wasmify-go emits in ALPHABETICAL
// order — so adding one method renumbers every method that sorts after it.
// They are listed in ID order and must be re-checked against the generated
// spidermonkey.go on every regeneration.
const (
	midAgentInterrupt int32 = iota
	midAgentSpawn
	midAgentWake
	midBytesNew
	midBytesRead
	midCall
	midCloneFree
	midCloneRead
	midCloneWrite
	midClose
	midConstruct
	midDefineConstructor
	midDefineFunction
	midDetachArrayBuffer
	midEval
	midEvalIn
	midEvalModule
	midFreeObject
	midGc
	midGet
	midGlobal
	midInterruptAddr
	midInterruptBitsAddr
	midInterruptBitsVal
	midNew
	midNewFunction
	midNewHTMLDDA
	midNewPlainObject
	midNewRealm
	midRunJobs
	midSet
	midSourceIsModule
	midTakeUnhandledRejections
	midCount
)

// invokers maps a method ID to the generated per-export entry point that
// actually dispatches it. The entry point is what the call reaches; the ID
// alone does not select anything, so pairing them by hand at each call site
// let a wrong pair route a call to the WRONG bridge method with nothing to
// catch it. Indexing one table by the ID makes the pair impossible to get
// wrong anywhere but here.
var invokers = [midCount]func(*base.Module, int32, int32) (int64, error){
	midAgentInterrupt:          wasm2go.Inv_0_0,
	midAgentSpawn:              wasm2go.Inv_0_1,
	midAgentWake:               wasm2go.Inv_0_2,
	midBytesNew:                wasm2go.Inv_0_3,
	midBytesRead:               wasm2go.Inv_0_4,
	midCall:                    wasm2go.Inv_0_5,
	midCloneFree:               wasm2go.Inv_0_6,
	midCloneRead:               wasm2go.Inv_0_7,
	midCloneWrite:              wasm2go.Inv_0_8,
	midClose:                   wasm2go.Inv_0_9,
	midConstruct:               wasm2go.Inv_0_10,
	midDefineConstructor:       wasm2go.Inv_0_11,
	midDefineFunction:          wasm2go.Inv_0_12,
	midDetachArrayBuffer:       wasm2go.Inv_0_13,
	midEval:                    wasm2go.Inv_0_14,
	midEvalIn:                  wasm2go.Inv_0_15,
	midEvalModule:              wasm2go.Inv_0_16,
	midFreeObject:              wasm2go.Inv_0_17,
	midGc:                      wasm2go.Inv_0_18,
	midGet:                     wasm2go.Inv_0_19,
	midGlobal:                  wasm2go.Inv_0_20,
	midInterruptAddr:           wasm2go.Inv_0_21,
	midInterruptBitsAddr:       wasm2go.Inv_0_22,
	midInterruptBitsVal:        wasm2go.Inv_0_23,
	midNew:                     wasm2go.Inv_0_24,
	midNewFunction:             wasm2go.Inv_0_25,
	midNewHTMLDDA:              wasm2go.Inv_0_26,
	midNewPlainObject:          wasm2go.Inv_0_27,
	midNewRealm:                wasm2go.Inv_0_28,
	midRunJobs:                 wasm2go.Inv_0_29,
	midSet:                     wasm2go.Inv_0_30,
	midSourceIsModule:          wasm2go.Inv_0_31,
	midTakeUnhandledRejections: wasm2go.Inv_0_32,
}

// JS is one interpreter: its own wasm module and one SpiderMonkey runtime.
type JS struct {
	m    *Module
	h    uint64       // the runtime handle returned by js_new
	intr *interrupter // resolved once in New; fire() stops a running Eval
	// mmapped is the linear memory when it came from a shared copy-on-write
	// image; Go's GC does not manage it, so Close must unmap it explicitly.
	mmapped []byte
	life    lifecycle
}

// interrupter holds the pre-resolved interrupt addresses so fire can run
// concurrently with a busy Eval (which holds the instance lock). The addresses
// are wasm offsets — stable across memory.grow — so a single resolution at New
// serves every Eval. It is unexported: nothing outside this package touches the
// interrupt directly; EvalContext drives it on the caller's behalf.
type interrupter struct {
	m         *Module
	flagAddr  uint32 // the bridge's own "the host asked" word
	bitsAddr  uint32 // &JSContext::interruptBits_, polled at every loop head (0 = not located)
	bitsValue uint32 // the bit to set in interruptBits_
}

// fire trips the interrupt WITHOUT taking the instance lock — that is the point:
// it runs concurrently with a busy Eval. SpiderMonkey notices at the next
// bytecode loop head and unwinds the script with an uncatchable "JS execution
// interrupted". The writes happen inside base.AccessMemory, which holds the same
// lock memory.grow takes, so for their duration the memory can neither be
// resliced nor relocated. Flag first, then bit: a late flag costs a few
// bytecodes, whereas the reverse order could clear the bit before the flag
// arrives and spin Eval forever.
func (ip *interrupter) fire() {
	base.AccessMemory(ip.m.g, func(mem []byte) {
		if mem == nil {
			return // the interpreter was closed
		}
		binary.LittleEndian.PutUint32(mem[ip.flagAddr:], 1)
		if ip.bitsAddr != 0 {
			bits := binary.LittleEndian.Uint32(mem[ip.bitsAddr:])
			binary.LittleEndian.PutUint32(mem[ip.bitsAddr:], bits|ip.bitsValue)
		}
	})
}

// clear takes back an interrupt the script it was meant for did not consume.
func (ip *interrupter) clear() {
	base.AccessMemory(ip.m.g, func(mem []byte) {
		if mem == nil {
			return
		}
		binary.LittleEndian.PutUint32(mem[ip.flagAddr:], 0)
		if ip.bitsAddr != 0 {
			bits := binary.LittleEndian.Uint32(mem[ip.bitsAddr:])
			binary.LittleEndian.PutUint32(mem[ip.bitsAddr:], bits&^ip.bitsValue)
		}
	})
}

// call is one call made under a context that can be cancelled.
type call struct {
	ctx context.Context
	// entered is closed once the call holds the instance's lock. Until then
	// the guest may be running somebody else's call, which must not be stopped.
	entered chan struct{}
	// done is set, under lifecycle.mu, when the call leaves the guest: from
	// then on neither an interrupt nor a stop may be issued for it.
	done bool
}

// invokeContext is invokeMethod under ctx. The call runs in its own goroutine so
// that this can act the moment ctx is done. A call still waiting for the instance
// is given up, and never enters the guest. One that is running is interrupted,
// which ends the script at its next bytecode loop head, and waited for. The error
// is then ctx.Err(), next to the reply that reports the interrupt.
//
// A script that does not reach a loop head (a native builtin that runs for
// minutes) never sees the interrupt. After stopGrace of guest code running on,
// the instance itself is stopped (see stopGuest), which ends it: the error
// then also wraps ErrTerminated.
func (js *JS) invokeContext(ctx context.Context, mid int32, req []byte) ([]byte, error) {
	if ctx.Done() == nil {
		return js.invokeMethod(mid, req)
	}
	c := &call{ctx: ctx, entered: make(chan struct{})}
	var resp []byte
	var err error
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		resp, err = js.invokeCall(c, mid, req)
	}()
	select {
	case <-returned:
		return resp, err
	case <-ctx.Done():
	}
	select {
	case <-c.entered:
		js.interruptUntil(c, returned)
	default:
		return nil, ctx.Err()
	}
	if err := js.life.ended(); err != nil {
		return nil, errors.Join(ctx.Err(), err)
	}
	return resp, ctx.Err()
}

// interruptUntil interrupts c until returned is closed, and stops the instance
// if that takes too long. The interrupt is repeated because a script nested in
// the call (one a host function runs) can consume it.
func (js *JS) interruptUntil(c *call, returned <-chan struct{}) {
	js.interrupt(c)
	tick := time.NewTicker(stopGrace / stopSamples)
	defer tick.Stop()
	for busy := 0; busy < stopSamples; {
		select {
		case <-returned:
			return
		case <-tick.C:
		}
		js.interrupt(c)
		// The invoke lock is free while a host function or a module loader
		// runs, which is not the guest running on: the interrupt takes effect
		// when that returns, and the grace period starts over. A write to
		// Stdout or Stderr keeps the lock, so one that blocks does count.
		if js.m.mu.TryLock() {
			js.m.mu.Unlock()
			busy = 0
		} else {
			busy++
		}
	}
	js.stopGuest(c)
	<-returned
}

// interrupt fires the interrupt for c unless it has left the guest.
func (js *JS) interrupt(c *call) {
	js.life.mu.Lock()
	defer js.life.mu.Unlock()
	if !c.done {
		js.intr.fire()
	}
}

// leave marks c as out of the guest. The caller holds the instance's lock, so
// an interrupt that came too late for c is gone before the next call enters.
func (js *JS) leave(c *call) {
	js.life.mu.Lock()
	defer js.life.mu.Unlock()
	c.done = true
	if c.ctx.Err() != nil {
		js.intr.clear()
	}
}

const (
	// stopGrace is how long guest code may run on after an interrupt before
	// the instance is stopped, and stopSamples how often that is looked at.
	stopGrace   = time.Second
	stopSamples = 20
)

// ErrTerminated is wrapped by the error of every call on an interpreter that
// has ended: its guest trapped (an access outside its memory, an engine abort
// such as running out of memory), or was stopped because it did not respond to
// an interrupt. The engine was cut off mid-operation, so nothing in the
// instance can be relied on any more; it can only be closed.
var ErrTerminated = errors.New("the interpreter was terminated")

// ErrClosed is the error of every call on a closed interpreter.
var ErrClosed = errors.New("the interpreter is closed")

// lifecycle is what cannot be read back from the instance: whether it has
// ended, and whether it may still be stopped from outside.
type lifecycle struct {
	mu sync.Mutex
	// end is why no call may enter the instance any more; nil while it runs.
	end error
	// agents is set before the first agent starts. The agents' goroutines
	// share the instance's stop request, and one that takes it ends the host
	// process (wasm2go lets a trap on an agent's goroutine take the process
	// down), so an instance that has had agents is never stopped.
	agents bool
}

func (l *lifecycle) ended() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.end
}

func (l *lifecycle) hadAgents() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.agents
}

// startAgents records that the instance has agents from now on, unless it has
// ended.
func (l *lifecycle) startAgents() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.end != nil {
		return l.end
	}
	l.agents = true
	return nil
}

// finish records why the instance ended. The first reason stays.
func (l *lifecycle) finish(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.end == nil {
		l.end = err
	}
}

// close records that the instance is closed, and reports whether it was not
// before: the caller that is told so gives the memory back.
func (l *lifecycle) close() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.end == ErrClosed {
		return false
	}
	l.end = ErrClosed
	return true
}

// stopGuest ends the instance: its code panics within the next steps it takes
// (wasm2go's step budget), or at once if it is parked in Atomics.wait. Unlike
// the interrupt it needs nothing of the engine. It does nothing to an instance
// that has had agents (see lifecycle.agents), or once c has left the guest.
func (js *JS) stopGuest(c *call) {
	js.life.mu.Lock()
	defer js.life.mu.Unlock()
	if c.done || js.life.agents || js.life.end != nil {
		return
	}
	// Ended whether or not the running call gets to notice: the request stays
	// pending in the instance and would stop the next call instead.
	js.life.end = fmt.Errorf("%w: it did not respond to an interrupt", ErrTerminated)
	js.m.g.Interrupt()
	base.EndAgents(js.m.g, base.ErrInterrupted)
}

// EndIfTerminated panics if the instance m has ended, to unwind the guest
// frames below a host function: a call the function made back into the
// interpreter trapped, and the code that called the function must not run on
// over what the trap left behind. The panic ends the outermost call with an
// error, as a trap does. An agent's goroutine is left alone.
func (js *JS) EndIfTerminated(m *base.Module) {
	if m != js.m.g {
		return
	}
	if err := js.life.ended(); err != nil {
		panic(err)
	}
}

// EvalContext runs src under ctx (see invokeContext).
func (js *JS) EvalContext(ctx context.Context, src string) (string, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendString(buf, 2, src)
	buf = pbAppendUint64(buf, 3, uint64(len(src)))
	resp, err := js.invokeContext(ctx, midEval, buf)
	return readScalarAtField(resp, 1, (*pbReader).readString), err
}

// EvalModule compiles src as an ES module registered under specifier, loads its
// dependency graph (each miss asks the env's module loader via ModuleLoaderKey),
// links, evaluates, and drains the job queue. Same {ok,result,error} envelope
// as Eval.
func (js *JS) EvalModule(specifier, src string) (string, error) {
	return js.EvalModuleContext(context.Background(), specifier, src)
}

// EvalModuleContext runs EvalModule under ctx (see invokeContext).
func (js *JS) EvalModuleContext(ctx context.Context, specifier, src string) (string, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendString(buf, 2, specifier)
	buf = pbAppendUint64(buf, 3, uint64(len(specifier)))
	buf = pbAppendString(buf, 4, src)
	buf = pbAppendUint64(buf, 5, uint64(len(src)))
	resp, err := js.invokeContext(ctx, midEvalModule, buf)
	return readScalarAtField(resp, 1, (*pbReader).readString), err
}

// RunJobs performs one step of the host event loop: due host timers, then the
// engine's own job-queue drain (js::RunJobs — microtasks plus cross-thread
// dispatchables). Returns the {ok,result,error} envelope; result is "1" if the
// step made progress, "2" if work is still pending (wait and call again), "0"
// if the queue is idle. The host loops on this to run an event loop.
func (js *JS) RunJobs() (string, error) {
	return js.RunJobsContext(context.Background())
}

// RunJobsContext runs RunJobs under ctx, so a runaway job (a job that spins)
// is interrupted on cancellation just like a runaway Eval.
func (js *JS) RunJobsContext(ctx context.Context) (string, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	resp, err := js.invokeContext(ctx, midRunJobs, buf)
	return readScalarAtField(resp, 1, (*pbReader).readString), err
}

// u32 runs one interrupt-address accessor (handle in, single uint32 out).
func (js *JS) u32(mid int32) (uint32, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	resp, err := js.invokeMethod(mid, buf)
	if err != nil {
		return 0, err
	}
	return readScalarAtField(resp, 1, (*pbReader).readUint32), nil
}

func (js *JS) prepareInterrupter() (*interrupter, error) {
	flagAddr, err := js.u32(midInterruptAddr)
	if err != nil {
		return nil, err
	}
	bitsAddr, err := js.u32(midInterruptBitsAddr)
	if err != nil {
		return nil, err
	}
	bitsValue, err := js.u32(midInterruptBitsVal)
	if err != nil {
		return nil, err
	}
	return &interrupter{m: js.m, flagAddr: flagAddr, bitsAddr: bitsAddr, bitsValue: bitsValue}, nil
}

// AgentSpawn runs src on a NEW agent — its own thread (a goroutine under
// wasm2go), its own JSContext and global, sharing nothing with the main
// runtime but SharedArrayBuffer memory. The agent's __agent__ primitives call
// back through the reserved Agent*Key host-call keys, so the env owns all
// communication policy. Returns the agent's opaque non-zero id.
func (js *JS) AgentSpawn(glue, src string) (uint64, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendString(buf, 2, glue)
	buf = pbAppendUint64(buf, 3, uint64(len(glue)))
	buf = pbAppendString(buf, 4, src)
	buf = pbAppendUint64(buf, 5, uint64(len(src)))
	if err := js.life.startAgents(); err != nil {
		return 0, err
	}
	resp, err := js.invokeMethod(midAgentSpawn, buf)
	if err != nil {
		return 0, err
	}
	id := readScalarAtField(resp, 1, (*pbReader).readUint64)
	if id == 0 {
		return 0, fmt.Errorf("agent spawn failed")
	}
	return id, nil
}

// AgentWake wakes every agent pump parked on the event futex, so an agent whose
// inbox was just filled (Send) delivers promptly.
func (js *JS) AgentWake() error {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	_, err := js.invokeMethod(midAgentWake, buf)
	return err
}

// AgentInterrupt stops ONE agent whatever it is doing, by tripping that agent's
// own JSContext interrupt. Its script ends with an uncatchable exception (guest
// JS cannot swallow it) and the agent leaves instead of resuming its pump.
//
// This is the forceful counterpart to a cooperative stop: a sentinel an agent
// reads between job-queue drains cannot reach a guest that never drains, which
// is exactly the runaway `while(true){}` worker a terminate has to be able to
// stop. It also wakes an agent parked in Atomics.wait or idling on the event
// futex.
//
// Asynchronous: it returns once the agent is signalled, not once it is gone —
// the agent may be mid-bytecode on its own thread, and its exit arrives through
// the usual AgentExitKey. Reports false when no agent with this id is running,
// in which case there is nothing left to stop.
func (js *JS) AgentInterrupt(id uint64) (bool, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendUint64(buf, 2, id)
	resp, err := js.invokeMethod(midAgentInterrupt, buf)
	if err != nil {
		return false, err
	}
	return readScalarAtField(resp, 1, (*pbReader).readUint32) != 0, nil
}

// SourceIsModule reports whether src needs ES-module semantics, decided by the
// engine's own parser rather than by matching import/export against the source
// text. A source is a module when it compiles as one but NOT as CommonJS —
// nearly every script is also a valid module, so it is the CommonJS compile
// failing that isolates the constructs which can appear nowhere else (a
// top-level import/export declaration, import.meta, top-level await).
//
// A source that compiles as neither is broken and reports false; the real load
// then surfaces the syntax error against the file's own name and line numbers.
// Nothing is registered, evaluated or cached — this only parses.
func (js *JS) SourceIsModule(src string) (bool, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendString(buf, 2, src)
	buf = pbAppendUint64(buf, 3, uint64(len(src)))
	resp, err := js.invokeMethod(midSourceIsModule, buf)
	if err != nil {
		return false, err
	}
	res, err := envelopeResult(readScalarAtField(resp, 1, (*pbReader).readString))
	if err != nil {
		return false, err
	}
	return res == "1", nil
}

// TakeUnhandledRejections hands back every promise rejection still unhandled and
// forgets them, as a JSON array of {"reason":<encoding>,"promise":<encoding>} in
// rejection order.
//
// A rejection nobody handled is observable ONLY through the engine: an async
// function's promise is created by the engine, so wrapping Promise host-side
// misses exactly the cases that matter. Call this after a job drain (Eval,
// RunJobs) — by then a rejection the guest handled in the same tick has already
// retracted itself and is not reported. Draining is destructive: each rejection
// is reported exactly once however often this is called.
func (js *JS) TakeUnhandledRejections() (string, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	resp, err := js.invokeMethod(midTakeUnhandledRejections, buf)
	if err != nil {
		return "", err
	}
	return envelopeResult(readScalarAtField(resp, 1, (*pbReader).readString))
}

// CloneWrite structured-clones the value the encoding describes (shared-memory
// objects allowed: a SAB is shared, everything else copied) into a clone
// handle the caller owns. Runs on the main runtime.
func (js *JS) CloneWrite(val string) (uint64, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendString(buf, 2, val)
	buf = pbAppendUint64(buf, 3, uint64(len(val)))
	resp, err := js.invokeMethod(midCloneWrite, buf)
	if err != nil {
		return 0, err
	}
	h := readScalarAtField(resp, 1, (*pbReader).readUint64)
	if h == 0 {
		return 0, fmt.Errorf("value is not structured-clonable")
	}
	return h, nil
}

// CloneRead deserializes a clone handle into the main runtime and returns the
// value encoding. The handle stays valid until CloneFree.
func (js *JS) CloneRead(clone uint64) (string, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendUint64(buf, 2, clone)
	resp, err := js.invokeMethod(midCloneRead, buf)
	if err != nil {
		return "", err
	}
	return readScalarAtField(resp, 1, (*pbReader).readString), nil
}

// CloneFree releases a clone handle.
func (js *JS) CloneFree(clone uint64) error {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, clone)
	_, err := js.invokeMethod(midCloneFree, buf)
	return err
}

// Gc forces a full garbage collection.
func (js *JS) Gc() error {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	_, err := js.invokeMethod(midGc, buf)
	return err
}

// DetachArrayBuffer detaches the ArrayBuffer behind obj. The reply is a value
// encoding: {"k":"undefined"} on success or an error encoding.
func (js *JS) DetachArrayBuffer(obj uint64) (string, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendUint64(buf, 2, obj)
	resp, err := js.invokeMethod(midDetachArrayBuffer, buf)
	if err != nil {
		return "", err
	}
	return readScalarAtField(resp, 1, (*pbReader).readString), nil
}

// NewFunction creates a fresh host-backed guest FUNCTION object (attached to
// nothing) and returns its handle. Guest calls dispatch to env under `key`;
// name is the function's name property, nargs its declared arity. The Go-side
// FuncOf primitive.
func (js *JS) NewFunction(name, key string, nargs uint32) (uint64, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendString(buf, 2, name)
	buf = pbAppendUint64(buf, 3, uint64(len(name)))
	buf = pbAppendString(buf, 4, key)
	buf = pbAppendUint64(buf, 5, uint64(len(key)))
	buf = pbAppendUint64(buf, 6, uint64(nargs))
	resp, err := js.invokeMethod(midNewFunction, buf)
	if err != nil {
		return 0, err
	}
	h := readScalarAtField(resp, 1, (*pbReader).readUint64)
	if h == 0 {
		return 0, fmt.Errorf("function creation failed")
	}
	return h, nil
}

// Construct runs `new fn(...args)` — Call's [[Construct]] counterpart. fn must
// be a constructor (a class or function) handle; args is a JSON array of value
// encodings. The return is the new instance's value encoding.
func (js *JS) Construct(fn uint64, args string) (string, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendUint64(buf, 2, fn)
	buf = pbAppendString(buf, 3, args)
	buf = pbAppendUint64(buf, 4, uint64(len(args)))
	resp, err := js.invokeMethod(midConstruct, buf)
	if err != nil {
		return "", err
	}
	return readScalarAtField(resp, 1, (*pbReader).readString), nil
}

// BytesNew creates a fresh guest Uint8Array holding a copy of data and returns
// its object handle. The bytes cross the bridge RAW — the protobuf channel is
// length-delimited and 8-bit clean — with no base64/JSON encoding.
func (js *JS) BytesNew(data []byte) (uint64, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendBytes(buf, 2, data)
	buf = pbAppendUint64(buf, 3, uint64(len(data)))
	resp, err := js.invokeMethod(midBytesNew, buf)
	if err != nil {
		return 0, err
	}
	h := readScalarAtField(resp, 1, (*pbReader).readUint64)
	if h == 0 {
		return 0, fmt.Errorf("byte array creation failed")
	}
	return h, nil
}

// BytesRead copies the binary contents of the object behind the handle
// (Uint8Array, any other ArrayBuffer view, ArrayBuffer, SharedArrayBuffer)
// out of the guest, raw. The reply is 'B' + bytes or 'E' + message.
func (js *JS) BytesRead(obj uint64) ([]byte, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendUint64(buf, 2, obj)
	resp, err := js.invokeMethod(midBytesRead, buf)
	if err != nil {
		return nil, err
	}
	b := readScalarAtField(resp, 1, (*pbReader).readBytes)
	if len(b) == 0 {
		return nil, fmt.Errorf("malformed bytes reply: empty")
	}
	switch b[0] {
	case 'B':
		return b[1:], nil
	case 'E':
		return nil, fmt.Errorf("%s", b[1:])
	}
	return nil, fmt.Errorf("malformed bytes reply tag %q", b[0])
}

// NewRealm creates a fresh same-compartment realm (standard classes, empty
// host surface) and returns its global object's handle.
func (js *JS) NewRealm() (uint64, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	resp, err := js.invokeMethod(midNewRealm, buf)
	if err != nil {
		return 0, err
	}
	h := readScalarAtField(resp, 1, (*pbReader).readUint64)
	if h == 0 {
		return 0, fmt.Errorf("realm creation failed")
	}
	return h, nil
}

// EvalIn evaluates src as a classic script in the realm of the given global
// handle; the reply is the completion value's encoding ({"k":"error",...} on
// throw). It does NOT drain the job queue.
func (js *JS) EvalIn(global uint64, src string) (string, error) {
	return js.EvalInContext(context.Background(), global, src)
}

// EvalInContext runs EvalIn under ctx (see invokeContext).
func (js *JS) EvalInContext(ctx context.Context, global uint64, src string) (string, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendUint64(buf, 2, global)
	buf = pbAppendString(buf, 3, src)
	buf = pbAppendUint64(buf, 4, uint64(len(src)))
	resp, err := js.invokeContext(ctx, midEvalIn, buf)
	return readScalarAtField(resp, 1, (*pbReader).readString), err
}

// NewHTMLDDA returns a fresh [[IsHTMLDDA]] object handle (emulates undefined;
// yields null when called — document.all semantics).
func (js *JS) NewHTMLDDA() (uint64, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	resp, err := js.invokeMethod(midNewHTMLDDA, buf)
	if err != nil {
		return 0, err
	}
	h := readScalarAtField(resp, 1, (*pbReader).readUint64)
	if h == 0 {
		return 0, fmt.Errorf("IsHTMLDDA creation failed")
	}
	return h, nil
}

// UnlockForHostCallback releases this instance's invoke lock for the duration
// of a guest→host callback, so the callback can re-enter the interpreter
// (Eval, Get, Set, Call, ...) without self-deadlocking on the non-reentrant
// invoke mutex; it returns the function that reacquires the lock. Call it ONLY
// from inside a host import (go_host_call), where the guest is paused waiting
// for the reply: re-entry then continues from the current wasm stack pointer,
// exactly like a native function calling back into the engine.
//
//	relock := js.UnlockForHostCallback()
//	ret, err := userCallback(args)
//	relock()
func (js *JS) UnlockForHostCallback() (relock func()) {
	js.m.mu.Unlock()
	return js.m.mu.Lock
}

// invokeMethod runs one RPC on THIS instance's module and folds in the standard
// bridge error check. The single seam every method funnels through.
func (js *JS) invokeMethod(mid int32, req []byte) ([]byte, error) {
	return js.invokeCall(nil, mid, req)
}

// invokeCall is invokeMethod for c, which is nil for a call that cannot be
// cancelled.
func (js *JS) invokeCall(c *call, mid int32, req []byte) ([]byte, error) {
	resp, err := js.invoke(c, mid, req)
	if err != nil {
		return nil, err
	}
	if e := pbExtractError(resp); e != nil {
		return nil, e
	}
	return resp, nil
}

// invoke is Module.invoke for an instance that can end. A trap ends it, and an
// ended instance is not entered again, not even to free the request: the trap may
// have left the guest's allocator locked. All of that is decided under the
// instance's lock, so that a call waiting for it does not enter an instance the
// call before it ended.
func (js *JS) invoke(c *call, mid int32, req []byte) (resp []byte, err error) {
	js.m.mu.Lock()
	defer js.m.mu.Unlock()
	if c != nil {
		close(c.entered)
		defer js.leave(c)
		if err := c.ctx.Err(); err != nil {
			return nil, err
		}
	}
	if err := js.life.ended(); err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			trap, ok := r.(error)
			if !ok {
				trap = fmt.Errorf("%v", r)
			}
			err = fmt.Errorf("wasm trap: %w", trap)
		}
		if err != nil {
			js.life.finish(fmt.Errorf("%w: %w", ErrTerminated, err))
			resp, err = nil, js.life.ended()
		}
	}()
	g := js.m.g
	ptr := wasm2go.WasmAlloc(g, wptr(len(req)))
	copy(wasm2go.Memory(g)[wptrOff(ptr):], req)
	packed, err := invokers[mid](g, ptr, wptr(len(req)))
	if err != nil {
		return nil, err
	}
	if mid == midClose {
		js.life.close()
	}
	wasm2go.WasmFree(g, ptr)
	respPtr, respLen := decodeResult(g, packed)
	if respLen == 0 {
		return nil, nil
	}
	resp = append(resp, wasm2go.Memory(g)[respPtr:respPtr+respLen]...)
	wasm2go.WasmFree(g, wptr(respPtr))
	return resp, nil
}

func (js *JS) jsNew(maxHeapBytes, nativeStackQuotaBytes uint32) (uint64, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, uint64(maxHeapBytes))
	buf = pbAppendUint64(buf, 2, uint64(nativeStackQuotaBytes))
	resp, err := js.invokeMethod(midNew, buf)
	if err != nil {
		return 0, err
	}
	return readScalarAtField(resp, 1, (*pbReader).readUint64), nil
}

// Close destroys the runtime (JS_DestroyContext) and gives the linear memory
// back. An instance that has ended is not entered again: only its memory is
// given back. Closing twice is a no-op.
func (js *JS) Close() error {
	before := js.life.ended()
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	_, err := js.invokeMethod(midClose, buf)
	switch {
	case errors.Is(err, ErrClosed):
		return nil
	case errors.Is(err, ErrTerminated):
		if !js.life.close() {
			return nil // another Close gives the memory back
		}
		if before != nil {
			err = nil // reported by the call that ended it
		}
		if js.life.hadAgents() {
			// Agents that nobody can stop may still run on this memory, so it
			// stays mapped (docs/engine-followups.md, "A trap leaves agents
			// running").
			return err
		}
	}
	return errors.Join(err, js.m.release(js.mmapped))
}

// release gives the linear memory back once no call runs on it: mapped, when
// the memory is a mapping the instance was handed, or else what the instance
// reserved itself. The instance is left without a memory, so that a call which
// was waiting for the lock traps instead of reaching the released addresses.
func (m *Module) release(mapped []byte) (err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	base.AccessMemory(m.g, func([]byte) {
		wasm2go.ReleaseMemory(m.g)
		if mapped != nil {
			m.g.Memory, m.g.M = nil, nil
			err = base.UnmapMemory(mapped)
		}
	})
	return err
}

// Eval runs src as a classic script and returns the {ok,result,error} JSON
// envelope (see JsEval).
func (js *JS) Eval(src string) (string, error) {
	return js.EvalContext(context.Background(), src)
}

// Global returns a handle to this runtime's global object.
func (js *JS) Global() (uint64, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	resp, err := js.invokeMethod(midGlobal, buf)
	if err != nil {
		return 0, err
	}
	return readScalarAtField(resp, 1, (*pbReader).readUint64), nil
}

// NewPlainObject returns a handle to a fresh plain object (JS_NewPlainObject).
func (js *JS) NewPlainObject() (uint64, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	resp, err := js.invokeMethod(midNewPlainObject, buf)
	if err != nil {
		return 0, err
	}
	return readScalarAtField(resp, 1, (*pbReader).readUint64), nil
}

// Get returns obj[name] as a value ENCODING — the identity-preserving JSON tag
// the C++ codec emits: {"k":"bool|number|string|null|undefined","v":...} for a
// primitive, {"k":"object|function","h":<handle>} for an object (the handle is
// a fresh persistent root the caller must eventually FreeObject), and
// {"k":"error","v":<message>} when the property access threw.
func (js *JS) Get(obj uint64, name string) (string, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendUint64(buf, 2, obj)
	buf = pbAppendString(buf, 3, name)
	buf = pbAppendUint64(buf, 4, uint64(len(name)))
	resp, err := js.invokeMethod(midGet, buf)
	if err != nil {
		return "", err
	}
	return readScalarAtField(resp, 1, (*pbReader).readString), nil
}

// Set assigns obj[name] = the value the encoding `val` describes (same encoding
// language as Get). The reply is {"k":"undefined"} on success or an error
// encoding.
func (js *JS) Set(obj uint64, name, val string) (string, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendUint64(buf, 2, obj)
	buf = pbAppendString(buf, 3, name)
	buf = pbAppendUint64(buf, 4, uint64(len(name)))
	buf = pbAppendString(buf, 5, val)
	buf = pbAppendUint64(buf, 6, uint64(len(val)))
	resp, err := js.invokeMethod(midSet, buf)
	if err != nil {
		return "", err
	}
	return readScalarAtField(resp, 1, (*pbReader).readString), nil
}

// Call invokes the callable fn (an object handle) with `this` (an object handle,
// 0 = undefined) and args — a JSON array of value encodings. The return is one
// value encoding (possibly {"k":"error",...} when the call threw).
func (js *JS) Call(fn, this uint64, args string) (string, error) {
	return js.CallContext(context.Background(), fn, this, args)
}

// CallContext runs Call under ctx, so a callee that spins is interrupted on
// cancellation just like a runaway Eval.
func (js *JS) CallContext(ctx context.Context, fn, this uint64, args string) (string, error) {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendUint64(buf, 2, fn)
	buf = pbAppendUint64(buf, 3, this)
	buf = pbAppendString(buf, 4, args)
	buf = pbAppendUint64(buf, 5, uint64(len(args)))
	resp, err := js.invokeContext(ctx, midCall, buf)
	return readScalarAtField(resp, 1, (*pbReader).readString), err
}

// DefineFunction defines a host-backed function `name` on obj. Guest calls
// dispatch to env under `key`; nargs sets the function's declared arity.
func (js *JS) DefineFunction(obj uint64, name, key string, nargs uint32) error {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendUint64(buf, 2, obj)
	buf = pbAppendString(buf, 3, name)
	buf = pbAppendUint64(buf, 4, uint64(len(name)))
	buf = pbAppendString(buf, 5, key)
	buf = pbAppendUint64(buf, 6, uint64(len(key)))
	buf = pbAppendUint64(buf, 7, uint64(nargs))
	resp, err := js.invokeMethod(midDefineFunction, buf)
	if err != nil {
		return err
	}
	return envelopeError(resp)
}

// DefineConstructor defines a CONSTRUCTABLE host-backed function `name` on obj
// (new name(...) is allowed). Guest constructs dispatch to env under `key`.
func (js *JS) DefineConstructor(obj uint64, name, key string, nargs uint32) error {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, js.h)
	buf = pbAppendUint64(buf, 2, obj)
	buf = pbAppendString(buf, 3, name)
	buf = pbAppendUint64(buf, 4, uint64(len(name)))
	buf = pbAppendString(buf, 5, key)
	buf = pbAppendUint64(buf, 6, uint64(len(key)))
	buf = pbAppendUint64(buf, 7, uint64(nargs))
	resp, err := js.invokeMethod(midDefineConstructor, buf)
	if err != nil {
		return err
	}
	return envelopeError(resp)
}

// FreeObject releases an object handle (deletes its persistent root).
func (js *JS) FreeObject(obj uint64) error {
	buf := pbNewBuf()
	buf = pbAppendUint64(buf, 1, obj)
	_, err := js.invokeMethod(midFreeObject, buf)
	return err
}

// envelopeResult unwraps the {ok,result,error} envelope the bridge returns,
// yielding the result on success and the envelope's own message as an error on
// failure. For the calls whose result is the answer itself (rather than a value
// encoding the caller goes on to decode).
func envelopeResult(s string) (string, error) {
	var r struct {
		Ok     bool   `json:"ok"`
		Result string `json:"result"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		return "", fmt.Errorf("undecodable bridge result: %w", err)
	}
	if !r.Ok {
		return "", fmt.Errorf("%s", r.Error)
	}
	return r.Result, nil
}

// envelopeError decodes the {ok,error} result envelope js_define_function /
// js_set_property_object return and surfaces a false `ok` as a Go error. These
// bridge calls report failure in the envelope, not the proto error field.
func envelopeError(resp []byte) error {
	s := readScalarAtField(resp, 1, (*pbReader).readString)
	if s == "" {
		return nil
	}
	var r struct {
		Ok    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		return nil // not an envelope; nothing to report
	}
	if !r.Ok {
		return fmt.Errorf("%s", r.Error)
	}
	return nil
}
