package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"
)

type workerState string

const (
	stateBooting   workerState = "booting"   // launched, has not passed a health check yet
	stateReady     workerState = "ready"     // receives traffic
	stateUnhealthy workerState = "unhealthy" // was ready, failed its last health check
	stateDraining  workerState = "draining"  // finishes its requests, then is terminated
)

// Worker is one inference server. ID is empty for the workers listed in
// WORKER_URLS: the autoscaler did not launch them, so it never terminates them.
type Worker struct {
	ID       string
	URL      string // empty until the cloud provider assigns an address
	State    workerState
	Inflight int
	Since    time.Time // when the worker entered State
}

// Pool holds the workers. Every field of a Worker is guarded by Pool.mu.
type Pool struct {
	mu      sync.Mutex
	workers []*Worker
	client  *http.Client
	now     func() time.Time
}

func NewPool(urls []string) *Pool {
	p := &Pool{client: &http.Client{Timeout: 5 * time.Second}, now: time.Now}
	for _, u := range urls {
		p.workers = append(p.workers, &Worker{URL: u, State: stateBooting, Since: p.now()})
	}
	return p
}

// Acquire reserves a slot on the ready worker with the fewest requests in
// flight. Choosing and counting happen under one lock, so concurrent requests
// do not all pick the same worker.
func (p *Pool) Acquire() (w *Worker, url string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.workers {
		if c.State == stateReady && (w == nil || c.Inflight < w.Inflight) {
			w = c
		}
	}
	if w == nil {
		return nil, ""
	}
	w.Inflight++
	inflightRequests.Inc()
	return w, w.URL
}

func (p *Pool) Release(w *Worker) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Inflight--
	inflightRequests.Dec()
}

// MarkUnhealthy stops traffic to a worker until its next good health check.
func (p *Pool) MarkUnhealthy(w *Worker) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w.State == stateReady {
		p.setState(w, stateUnhealthy)
	}
}

func (p *Pool) Add(inst Instance) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.workers = append(p.workers, &Worker{ID: inst.ID, URL: inst.URL, State: stateBooting, Since: p.now()})
}

func (p *Pool) remove(w *Worker) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, c := range p.workers {
		if c == w {
			p.workers = append(p.workers[:i], p.workers[i+1:]...)
			break
		}
	}
	p.updateGauge()
}

// DrainNewest starts draining the most recently launched worker. Workers that
// are still booting go first because they are not serving anyone.
func (p *Pool) DrainNewest() (Worker, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var pick *Worker
	for _, w := range p.workers {
		if w.ID == "" || w.State == stateDraining {
			continue
		}
		if pick == nil || w.State == stateBooting || pick.State != stateBooting {
			pick = w
		}
	}
	if pick == nil {
		return Worker{}, false
	}
	p.setState(pick, stateDraining)
	return *pick, true
}

// DrainStuck drains launched workers that never became healthy, or stopped
// being healthy, for longer than timeout. They cost money and serve nothing.
func (p *Pool) DrainStuck(timeout time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, w := range p.workers {
		stuck := w.State == stateBooting || w.State == stateUnhealthy
		if w.ID != "" && stuck && p.now().Sub(w.Since) > timeout {
			log.Printf("[pool] worker %s was %s for more than %s, draining it", w.ID, w.State, timeout)
			p.setState(w, stateDraining)
		}
	}
}

// Drained lists the draining workers that can be terminated: idle ones, and
// ones that used up the drain timeout.
func (p *Pool) Drained(timeout time.Duration) []*Worker {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*Worker
	for _, w := range p.workers {
		if w.State == stateDraining && (w.Inflight == 0 || p.now().Sub(w.Since) > timeout) {
			out = append(out, w)
		}
	}
	return out
}

// Stats is what the scaling decision is based on.
type Stats struct {
	Inflight int
	Serving  int // ready plus booting: the capacity that exists or is on its way
	Total    int // every worker that may still cost money, draining included
	Owned    int // launched by the autoscaler and not draining
}

func (p *Pool) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := Stats{Total: len(p.workers)}
	for _, w := range p.workers {
		s.Inflight += w.Inflight
		if w.State == stateReady || w.State == stateBooting {
			s.Serving++
		}
		if w.ID != "" && w.State != stateDraining {
			s.Owned++
		}
	}
	return s
}

func (p *Pool) Snapshot() []Worker {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Worker, len(p.workers))
	for i, w := range p.workers {
		out[i] = *w
	}
	return out
}

// CheckHealth probes every worker at the same time, so one slow worker does
// not delay the rest.
func (p *Pool) CheckHealth(ctx context.Context, provider CloudProvider) {
	p.mu.Lock()
	workers := append([]*Worker(nil), p.workers...)
	p.mu.Unlock()

	var (
		wg       sync.WaitGroup
		utilMu   sync.Mutex
		utilSum  float64
		reported int
	)
	for _, w := range workers {
		wg.Add(1)
		go func(w *Worker) {
			defer wg.Done()
			healthy, util := p.probe(ctx, provider, w)
			if util != nil {
				utilMu.Lock()
				utilSum += *util
				reported++
				utilMu.Unlock()
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			switch {
			case w.State == stateDraining:
			case healthy && w.State != stateReady:
				p.setState(w, stateReady)
			case !healthy && w.State == stateReady:
				p.setState(w, stateUnhealthy)
			}
		}(w)
	}
	wg.Wait()
	if reported > 0 {
		gpuUtilization.Set(utilSum / float64(reported))
	}
}

func (p *Pool) probe(ctx context.Context, provider CloudProvider, w *Worker) (bool, *float64) {
	p.mu.Lock()
	id, url := w.ID, w.URL
	p.mu.Unlock()

	if url == "" {
		resolved, err := provider.Address(ctx, id)
		if err != nil {
			log.Printf("[pool] address of %s: %v", id, err)
		}
		if resolved == "" {
			return false, nil
		}
		url = resolved
		p.mu.Lock()
		w.URL = url
		p.mu.Unlock()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/health", nil)
	if err != nil {
		return false, nil
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return false, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, nil
	}
	// vLLM answers /health with an empty body, so utilization is optional.
	var body struct {
		GPUUtilization *float64 `json:"gpu_utilization"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return true, body.GPUUtilization
}

// setState needs p.mu to be held.
func (p *Pool) setState(w *Worker, s workerState) {
	log.Printf("[pool] worker %s%s: %s -> %s", w.ID, w.URL, w.State, s)
	w.State = s
	w.Since = p.now()
	p.updateGauge()
}

// updateGauge needs p.mu to be held.
func (p *Pool) updateGauge() {
	ready := 0
	for _, w := range p.workers {
		if w.State == stateReady {
			ready++
		}
	}
	activeWorkers.Set(float64(ready))
}
