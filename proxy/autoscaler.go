package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

type ScalingConfig struct {
	MinWorkers         int
	MaxWorkers         int
	ScaleUpThreshold   float64 // requests in flight per worker
	ScaleDownThreshold float64
	CooldownUp         time.Duration // minimum time between two launches
	CooldownDown       time.Duration // how long load must stay low before a removal
	BootTimeout        time.Duration
	DrainTimeout       time.Duration
}

func (c ScalingConfig) Validate() error {
	switch {
	case c.MinWorkers < 0 || c.MaxWorkers < 1 || c.MinWorkers > c.MaxWorkers:
		return fmt.Errorf("need 0 <= MIN_WORKERS <= MAX_WORKERS and MAX_WORKERS >= 1, got %d and %d", c.MinWorkers, c.MaxWorkers)
	case c.ScaleDownThreshold >= c.ScaleUpThreshold:
		return fmt.Errorf("SCALE_DOWN_THRESHOLD (%g) must be below SCALE_UP_THRESHOLD (%g)", c.ScaleDownThreshold, c.ScaleUpThreshold)
	}
	return nil
}

type decision int

const (
	hold decision = iota
	scaleUp
	scaleDown
)

var (
	errAtMax       = errors.New("already at MAX_WORKERS")
	errNothingToGo = errors.New("no launched worker to remove")
)

type Autoscaler struct {
	cfg      ScalingConfig
	pool     *Pool
	provider CloudProvider
	now      func() time.Time

	mu       sync.Mutex // one scaling operation at a time
	lastUp   time.Time
	lowSince time.Time // zero while load is not low
}

func NewAutoscaler(cfg ScalingConfig, pool *Pool, provider CloudProvider) *Autoscaler {
	return &Autoscaler{cfg: cfg, pool: pool, provider: provider, now: time.Now}
}

// Tick runs one round of the control loop: refresh health, terminate what
// finished draining, then decide whether to launch or remove a worker.
func (a *Autoscaler) Tick(ctx context.Context) {
	a.pool.CheckHealth(ctx, a.provider)

	a.mu.Lock()
	defer a.mu.Unlock()
	a.pool.DrainStuck(a.cfg.BootTimeout)
	a.reap(ctx)

	switch a.decide(a.pool.Stats()) {
	case scaleUp:
		if _, err := a.launch(ctx); err != nil {
			log.Printf("[autoscaler] scale up: %v", err)
		}
	case scaleDown:
		if _, err := a.drain(); err != nil {
			log.Printf("[autoscaler] scale down: %v", err)
		}
		a.reap(ctx)
	}
}

// decide needs a.mu to be held.
func (a *Autoscaler) decide(s Stats) decision {
	now := a.now()
	load := float64(s.Inflight)
	if s.Serving > 0 {
		load /= float64(s.Serving)
	}

	if load >= a.cfg.ScaleDownThreshold {
		a.lowSince = time.Time{}
	} else if a.lowSince.IsZero() {
		a.lowSince = now
	}

	cooled := a.lastUp.IsZero() || now.Sub(a.lastUp) >= a.cfg.CooldownUp
	if (s.Serving < a.cfg.MinWorkers || load > a.cfg.ScaleUpThreshold) && s.Total < a.cfg.MaxWorkers && cooled {
		return scaleUp
	}
	if !a.lowSince.IsZero() && now.Sub(a.lowSince) >= a.cfg.CooldownDown &&
		s.Serving > a.cfg.MinWorkers && s.Owned > 0 {
		return scaleDown
	}
	return hold
}

// ScaleUp launches a worker on request, within MAX_WORKERS.
func (a *Autoscaler) ScaleUp(ctx context.Context) (Instance, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.launch(ctx)
}

// ScaleDown starts draining a worker on request. The control loop terminates it.
func (a *Autoscaler) ScaleDown() (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.drain()
}

func (a *Autoscaler) launch(ctx context.Context) (Instance, error) {
	if a.pool.Stats().Total >= a.cfg.MaxWorkers {
		return Instance{}, errAtMax
	}
	// A failed launch also starts the cooldown, so an outage at the provider
	// is not answered with a request on every tick.
	a.lastUp = a.now()
	inst, err := a.provider.Launch(ctx)
	if err != nil {
		return Instance{}, err
	}
	a.pool.Add(inst)
	a.lowSince = time.Time{}
	scaleEvents.WithLabelValues("up").Inc()
	log.Printf("[autoscaler] launched %s", inst.ID)
	return inst, nil
}

func (a *Autoscaler) drain() (string, error) {
	w, ok := a.pool.DrainNewest()
	if !ok {
		return "", errNothingToGo
	}
	a.lowSince = time.Time{}
	return w.ID, nil
}

// reap terminates drained workers. A worker leaves the pool only after the
// provider confirms, so a failed call is retried on the next tick instead of
// leaving a GPU running that nobody tracks.
func (a *Autoscaler) reap(ctx context.Context) {
	for _, w := range a.pool.Drained(a.cfg.DrainTimeout) {
		if err := a.provider.Terminate(ctx, w.ID); err != nil {
			log.Printf("[autoscaler] terminate %s, will retry: %v", w.ID, err)
			continue
		}
		a.pool.remove(w)
		scaleEvents.WithLabelValues("down").Inc()
		log.Printf("[autoscaler] terminated %s", w.ID)
	}
}
