package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeProvider struct {
	url          string
	launchErr    error
	terminateErr error
	launched     int
	terminated   []string
}

func (f *fakeProvider) Launch(context.Context) (Instance, error) {
	if f.launchErr != nil {
		return Instance{}, f.launchErr
	}
	f.launched++
	return Instance{ID: "w" + string(rune('0'+f.launched)), URL: f.url}, nil
}
func (f *fakeProvider) Address(context.Context, string) (string, error) { return f.url, nil }
func (f *fakeProvider) Terminate(_ context.Context, id string) error {
	if f.terminateErr != nil {
		return f.terminateErr
	}
	f.terminated = append(f.terminated, id)
	return nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func testConfig() ScalingConfig {
	return ScalingConfig{MinWorkers: 1, MaxWorkers: 3, ScaleUpThreshold: 3, ScaleDownThreshold: 0.3,
		CooldownUp: time.Minute, CooldownDown: 2 * time.Minute, BootTimeout: 15 * time.Minute, DrainTimeout: time.Minute}
}

func workerServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			return
		}
		h(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func setup(t *testing.T, cfg ScalingConfig, p *fakeProvider, urls ...string) (*Autoscaler, *Pool, *clock) {
	t.Helper()
	c := &clock{time.Unix(1_000_000, 0)}
	pool := NewPool(nil)
	pool.now = c.now
	for _, u := range urls {
		pool.workers = append(pool.workers, &Worker{URL: u, State: stateBooting, Since: c.t})
	}
	a := NewAutoscaler(cfg, pool, p)
	a.now = c.now
	return a, pool, c
}

func acquire(t *testing.T, p *Pool, n int) []*Worker {
	t.Helper()
	var out []*Worker
	for i := 0; i < n; i++ {
		w, _ := p.Acquire()
		if w == nil {
			t.Fatal("no worker available")
		}
		out = append(out, w)
	}
	return out
}

func TestLaunchedWorkerReceivesTrafficAndIsTerminatedWhenIdle(t *testing.T) {
	s := workerServer(t, func(http.ResponseWriter, *http.Request) {})
	p := &fakeProvider{url: s.URL}
	a, pool, c := setup(t, testConfig(), p, s.URL)
	ctx := context.Background()

	a.Tick(ctx)
	held := acquire(t, pool, 4) // 4 requests on 1 worker, above the threshold of 3
	a.Tick(ctx)
	if p.launched != 1 {
		t.Fatalf("launched %d workers, want 1", p.launched)
	}
	a.Tick(ctx) // the new worker passes its health check
	w, _ := pool.Acquire()
	if w.ID != "w1" {
		t.Fatalf("next request went to %q, want the new idle worker", w.ID)
	}

	for _, h := range append(held, w) {
		pool.Release(h)
	}
	a.Tick(ctx)
	c.advance(time.Minute)
	a.Tick(ctx)
	if len(p.terminated) != 0 {
		t.Fatal("terminated before load had been low for the whole cooldown")
	}
	c.advance(time.Minute)
	a.Tick(ctx)
	if len(p.terminated) != 1 || p.terminated[0] != "w1" || len(pool.Snapshot()) != 1 {
		t.Fatalf("terminated %v, %d workers left", p.terminated, len(pool.Snapshot()))
	}
	c.advance(time.Hour)
	a.Tick(ctx)
	if len(p.terminated) != 1 {
		t.Fatal("went below MIN_WORKERS")
	}
}

func TestDecide(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	long := now.Add(-time.Hour)
	tests := []struct {
		name             string
		stats            Stats
		lastUp, lowSince time.Time
		want             decision
	}{
		{"load at the threshold holds", Stats{Inflight: 3, Serving: 1, Total: 1}, time.Time{}, time.Time{}, hold},
		{"load above the threshold", Stats{Inflight: 4, Serving: 1, Total: 1}, time.Time{}, time.Time{}, scaleUp},
		{"booting workers count as capacity", Stats{Inflight: 4, Serving: 2, Total: 2}, time.Time{}, time.Time{}, hold},
		{"cooldown blocks a second launch", Stats{Inflight: 9, Serving: 1, Total: 1}, now.Add(-time.Second), time.Time{}, hold},
		{"maximum counts draining workers", Stats{Inflight: 9, Serving: 1, Total: 3}, time.Time{}, time.Time{}, hold},
		{"below the minimum", Stats{Serving: 0, Total: 0}, time.Time{}, time.Time{}, scaleUp},
		{"low for long enough", Stats{Serving: 2, Total: 2, Owned: 1}, long, long, scaleDown},
		{"low load just started", Stats{Serving: 2, Total: 2, Owned: 1}, long, time.Time{}, hold},
		{"never removes configured workers", Stats{Serving: 2, Total: 2, Owned: 0}, long, long, hold},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := NewAutoscaler(testConfig(), NewPool(nil), &fakeProvider{})
			a.now = func() time.Time { return now }
			a.lastUp, a.lowSince = tt.lastUp, tt.lowSince
			if got := a.decide(tt.stats); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDrainWaitsForRequestsUntilTimeout(t *testing.T) {
	s := workerServer(t, func(http.ResponseWriter, *http.Request) {})
	cfg := testConfig()
	cfg.MinWorkers = 0
	p := &fakeProvider{url: s.URL}
	a, pool, c := setup(t, cfg, p)
	ctx := context.Background()
	if _, err := a.ScaleUp(ctx); err != nil {
		t.Fatal(err)
	}
	a.Tick(ctx)
	acquire(t, pool, 1)
	if _, err := a.ScaleDown(); err != nil {
		t.Fatal(err)
	}
	if w, _ := pool.Acquire(); w != nil {
		t.Fatal("a draining worker got a new request")
	}
	a.Tick(ctx)
	if len(p.terminated) != 0 {
		t.Fatal("terminated with a request in flight")
	}
	c.advance(2 * time.Minute)
	a.Tick(ctx)
	if len(p.terminated) != 1 {
		t.Fatal("not terminated after the drain timeout")
	}
}

func TestFailedTerminationIsRetried(t *testing.T) {
	cfg := testConfig()
	cfg.MinWorkers = 0
	p := &fakeProvider{terminateErr: errors.New("503")}
	a, pool, _ := setup(t, cfg, p)
	ctx := context.Background()
	_, _ = a.ScaleUp(ctx)
	_, _ = a.ScaleDown()
	a.Tick(ctx)
	if len(pool.Snapshot()) != 1 {
		t.Fatal("lost track of a worker that is still running")
	}
	p.terminateErr = nil
	a.Tick(ctx)
	if len(p.terminated) != 1 || len(pool.Snapshot()) != 0 {
		t.Fatal("termination was not retried")
	}
}

func TestWorkerThatNeverBootsIsTerminated(t *testing.T) {
	cfg := testConfig()
	cfg.MinWorkers = 0
	p := &fakeProvider{url: "http://127.0.0.1:1"}
	a, _, c := setup(t, cfg, p)
	_, _ = a.ScaleUp(context.Background())
	c.advance(16 * time.Minute)
	a.Tick(context.Background())
	if len(p.terminated) != 1 {
		t.Fatal("a worker stuck in boot was left running")
	}
}

func TestFailedLaunchWaitsForCooldown(t *testing.T) {
	p := &fakeProvider{launchErr: errors.New("no capacity")}
	a, _, _ := setup(t, testConfig(), p)
	a.Tick(context.Background())
	p.launchErr = nil
	a.Tick(context.Background())
	if p.launched != 0 {
		t.Fatal("retried inside the cooldown")
	}
}

func TestAcquireSpreadsConcurrentRequests(t *testing.T) {
	pool := NewPool([]string{"a", "b", "c"})
	for _, w := range pool.workers {
		w.State = stateReady
	}
	var wg sync.WaitGroup
	for i := 0; i < 300; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); pool.Acquire() }()
	}
	wg.Wait()
	for _, w := range pool.Snapshot() {
		if w.Inflight != 100 {
			t.Errorf("worker %s has %d requests, want 100", w.URL, w.Inflight)
		}
	}
}

func newTestServer(t *testing.T, token string, urls ...string) (*httptest.Server, *Pool) {
	t.Helper()
	a, pool, _ := setup(t, testConfig(), &fakeProvider{}, urls...)
	pool.CheckHealth(context.Background(), a.provider)
	s := httptest.NewServer((&Server{pool: pool, autoscaler: a, adminToken: token}).Handler())
	t.Cleanup(s.Close)
	return s, pool
}

func TestProxyStreamsTokensAsTheyArrive(t *testing.T) {
	release := make(chan struct{})
	worker := workerServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = w.Write(body)
		w.(http.Flusher).Flush()
		<-release
	})
	s, _ := newTestServer(t, "", worker.URL)
	resp, err := http.Post(s.URL+"/v1/completions", "application/json", strings.NewReader("first"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	defer close(release)
	buf := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "first" {
		t.Fatalf("got %q, %v before the worker finished", buf, err)
	}
}

func TestDeadWorkerStopsReceivingTraffic(t *testing.T) {
	worker := workerServer(t, func(http.ResponseWriter, *http.Request) {})
	s, pool := newTestServer(t, "", worker.URL)
	worker.Close()
	for _, want := range []int{http.StatusBadGateway, http.StatusServiceUnavailable} {
		resp, err := http.Post(s.URL+"/v1/completions", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("got %d, want %d", resp.StatusCode, want)
		}
	}
	if n := pool.Stats().Inflight; n != 0 {
		t.Fatalf("%d requests leaked", n)
	}
}

func TestAdminNeedsMethodAndToken(t *testing.T) {
	s, _ := newTestServer(t, "secret")
	tests := []struct {
		method, token string
		want          int
	}{
		{http.MethodGet, "secret", http.StatusMethodNotAllowed},
		{http.MethodPost, "", http.StatusUnauthorized},
		{http.MethodPost, "wrong", http.StatusUnauthorized},
		{http.MethodPost, "secret", http.StatusAccepted},
	}
	for _, tt := range tests {
		req, _ := http.NewRequest(tt.method, s.URL+"/admin/scale/up", nil)
		req.Header.Set("Authorization", "Bearer "+tt.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tt.want {
			t.Errorf("%s with token %q: got %d, want %d", tt.method, tt.token, resp.StatusCode, tt.want)
		}
	}
}

// fakeAPI records requests and answers from a "METHOD path" table.
func fakeAPI(t *testing.T, answers map[string]string) (apiClient, *[]string) {
	t.Helper()
	var calls []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key" {
			t.Errorf("wrong authorization header")
		}
		body, _ := io.ReadAll(r.Body)
		route := r.Method + " " + r.URL.Path
		calls = append(calls, route+" "+string(body))
		answer, ok := answers[route]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(s.Close)
	return apiClient{base: s.URL, key: "key", http: s.Client()}, &calls
}

func TestRunpodProvider(t *testing.T) {
	api, calls := fakeAPI(t, map[string]string{"POST /pods": `{"id":"abc"}`})
	p := &RunpodProvider{api: api, gpuType: "NVIDIA RTX A4000", image: "img", model: "org/model"}
	inst, err := p.Launch(context.Background())
	if err != nil || inst != (Instance{"abc", "https://abc-8000.proxy.runpod.net"}) {
		t.Fatalf("got %+v, %v", inst, err)
	}
	var sent struct {
		Image string
		Cmd   []string
		GPU   struct{ ID string }
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix((*calls)[0], "POST /pods ")), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Image != "img" || sent.GPU.ID != "NVIDIA RTX A4000" || strings.Join(sent.Cmd, " ") != "--model org/model" {
		t.Errorf("sent %+v", sent)
	}
	if err := p.Terminate(context.Background(), "abc"); err != nil {
		t.Errorf("a pod that is already gone should count as terminated: %v", err)
	}
	if !strings.HasPrefix((*calls)[1], "DELETE /pods/abc") {
		t.Errorf("called %q", (*calls)[1])
	}
}

func TestLambdaProvider(t *testing.T) {
	answers := map[string]string{
		"POST /instance-operations/launch":    `{"data":{"instance_ids":["i1"]}}`,
		"GET /instances/i1":                   `{"data":{"status":"booting"}}`,
		"POST /instance-operations/terminate": `{"data":{"terminated_instances":[]}}`,
	}
	api, calls := fakeAPI(t, answers)
	p := &LambdaProvider{api: api, region: "us-east-1", instanceType: "gpu_1x_a10", sshKey: "k", image: "img", model: "m"}
	ctx := context.Background()
	inst, err := p.Launch(ctx)
	if err != nil || inst != (Instance{ID: "i1"}) {
		t.Fatalf("got %+v, %v", inst, err)
	}
	if !strings.Contains((*calls)[0], `"instance_type_name":"gpu_1x_a10"`) || !strings.Contains((*calls)[0], `"ssh_key_names":["k"]`) {
		t.Errorf("sent %s", (*calls)[0])
	}
	if addr, err := p.Address(ctx, "i1"); addr != "" || err != nil {
		t.Errorf("booting instance: got %q, %v", addr, err)
	}
	answers["GET /instances/i1"] = `{"data":{"ip":"198.51.100.2"}}`
	if addr, _ := p.Address(ctx, "i1"); addr != "http://198.51.100.2:8000" {
		t.Errorf("got %q", addr)
	}
	if err := p.Terminate(ctx, "i1"); err != nil {
		t.Fatal(err)
	}
	if last := (*calls)[len(*calls)-1]; last != `POST /instance-operations/terminate {"instance_ids":["i1"]}` {
		t.Errorf("sent %s", last)
	}
}
