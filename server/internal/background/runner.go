package background

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	ErrStopped  = errors.New("background runner stopped")
	ErrBusy     = errors.New("background work already owned")
	ErrCapacity = errors.New("background capacity exhausted")
)

// Unlimited removes a Limit bound. Zero and omitted limits never mean unlimited.
const Unlimited = -1

// Limit declares the capacity of one kind of work.
type Limit struct {
	// Running bounds reservations holding a run slot through settlement.
	// It must be positive or Unlimited.
	Running int
	// Queued bounds StartQueued work waiting for a run slot. Zero refuses
	// queued work while every slot is taken.
	Queued int
	// Timeout cancels each run once it holds a slot; zero sets no deadline.
	Timeout time.Duration
}

// Runner keeps keys and per-kind capacity reserved through settlement.
// Runner is safe for concurrent use; construct it with New.
type Runner struct {
	mu      sync.Mutex
	limits  map[string]Limit
	used    map[string]int
	work    map[string]*Reservation
	stopped bool
	done    chan struct{}
	idle    chan struct{}
	slots   map[string]chan struct{}
}

// Reservation owns a key and capacity until Run settles or Release abandons it.
type Reservation struct {
	runner    *Runner
	kind, key string
	ctx       context.Context
	cancel    context.CancelCauseFunc
	timeout   time.Duration
	started   bool
	released  bool
	permit    chan struct{}
}

// New creates a runner that admits only the declared kinds; work of any other
// kind fails with ErrCapacity. New panics on a limit outside its documented range.
func New(limits map[string]Limit) *Runner {
	copyLimits := make(map[string]Limit, len(limits))
	slots := make(map[string]chan struct{})
	for kind, limit := range limits {
		if limit.Running <= 0 && limit.Running != Unlimited || limit.Queued < 0 && limit.Queued != Unlimited || limit.Timeout < 0 {
			panic(fmt.Sprintf("background: invalid limit for kind %q: %+v", kind, limit))
		}
		copyLimits[kind] = limit
		if limit.Running > 0 {
			slots[kind] = make(chan struct{}, limit.Running)
		}
	}
	idle := make(chan struct{})
	close(idle)
	return &Runner{limits: copyLimits, used: map[string]int{}, work: map[string]*Reservation{}, done: make(chan struct{}), idle: idle, slots: slots}
}

// Reserve claims key across all kinds, returning ErrBusy if it is already owned.
// Call Run or Release for every successful reservation, including after Stop.
func (r *Runner) Reserve(kind, key string) (*Reservation, error) {
	return r.reserve(kind, key, false)
}

func (r *Runner) reserve(kind, key string, queued bool) (*Reservation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return nil, ErrStopped
	}
	if _, exists := r.work[key]; exists {
		return nil, ErrBusy
	}
	limit, declared := r.limits[kind]
	if !declared {
		return nil, fmt.Errorf("%w: undeclared kind %q", ErrCapacity, kind)
	}
	if limit.Running != Unlimited && (!queued || limit.Queued != Unlimited) {
		admitted := limit.Running
		if queued {
			admitted += limit.Queued
		}
		if r.used[kind] >= admitted {
			return nil, ErrCapacity
		}
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	work := &Reservation{runner: r, kind: kind, key: key, ctx: ctx, cancel: cancel, timeout: limit.Timeout}
	if slots := r.slots[kind]; !queued && slots != nil {
		slots <- struct{}{} // used < limit while holding mu guarantees space.
		work.permit = slots
	}
	if len(r.work) == 0 {
		r.idle = make(chan struct{})
	}
	r.work[key] = work
	r.used[kind]++
	return work, nil
}

func (w *Reservation) Context() context.Context { return w.ctx }

// Run blocks through settlement and may be called once, even after cancellation.
func (w *Reservation) Run(run func(context.Context) error, settle func(error)) error {
	return w.run(nil, run, settle)
}

// run calls run once acquire, if any, has taken a slot. The kind's timeout
// starts there, so time spent queued does not count against it.
func (w *Reservation) run(acquire, run func(context.Context) error, settle func(error)) error {
	r := w.runner
	r.mu.Lock()
	if w.started || w.released {
		r.mu.Unlock()
		return ErrBusy
	}
	w.started = true
	r.mu.Unlock()
	defer w.finish()
	err := Call(w.ctx, func(ctx context.Context) error {
		if acquire != nil {
			if err := acquire(ctx); err != nil {
				return err
			}
		}
		if w.timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, w.timeout)
			defer cancel()
		}
		return run(ctx)
	})
	if settle != nil {
		settleErr := Call(context.WithoutCancel(w.ctx), func(context.Context) error { settle(err); return nil })
		err = errors.Join(err, settleErr)
	}
	return err
}

// Release abandons an unstarted reservation; Run retains started work until settlement ends.
func (w *Reservation) Release() {
	r := w.runner
	r.mu.Lock()
	defer r.mu.Unlock()
	if !w.started {
		w.releaseLocked()
	}
}

func (w *Reservation) finish() {
	w.runner.mu.Lock()
	defer w.runner.mu.Unlock()
	w.releaseLocked()
}

func (w *Reservation) releaseLocked() {
	r := w.runner
	if w.released {
		return
	}
	w.released = true
	w.cancel(context.Canceled)
	if w.permit != nil {
		<-w.permit
	}
	delete(r.work, w.key)
	r.used[w.kind]--
	if len(r.work) == 0 {
		close(r.idle)
	}
	if r.stopped && len(r.work) == 0 {
		close(r.done)
	}
}

func (r *Runner) Start(kind, key string, run func(context.Context) error, settle func(error)) error {
	w, err := r.Reserve(kind, key)
	if err != nil {
		return err
	}
	go w.Run(run, settle)
	return nil
}

// StartQueued reserves key immediately and waits for per-kind capacity before
// running. It returns ErrCapacity once running and queued work fill the kind's
// limits. Queued and running work both retain ownership through settlement.
func (r *Runner) StartQueued(kind, key string, run func(context.Context) error, settle func(error)) error {
	w, err := r.reserve(kind, key, true)
	if err != nil {
		return err
	}
	go w.run(w.acquire, run, settle)
	return nil
}

func (w *Reservation) acquire(ctx context.Context) error {
	r := w.runner
	if slots := r.slots[w.kind]; slots != nil {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		r.mu.Lock()
		w.permit = slots
		r.mu.Unlock()
	}
	return ctx.Err()
}

// WaitIdle waits for the current batch to settle without closing admission.
func (r *Runner) WaitIdle(ctx context.Context) error {
	r.mu.Lock()
	idle := r.idle
	r.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runner) Cancel(key string, cause error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if w := r.work[key]; w != nil {
		w.cancel(cause)
	}
}

// Stop closes admission and cancels work; owners must still Run or Release reservations.
func (r *Runner) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return
	}
	r.stopped = true
	for _, w := range r.work {
		w.cancel(context.Canceled)
	}
	if len(r.work) == 0 {
		close(r.done)
	}
}

// Wait waits for Stop and for all reservations to be released.
func (r *Runner) Wait(ctx context.Context) error {
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Used counts reservations, including queued work and work still settling.
func (r *Runner) Used(kind string) int { r.mu.Lock(); defer r.mu.Unlock(); return r.used[kind] }
