// Command proxy is an OpenAI-compatible load balancer that launches and
// terminates GPU workers according to load.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	cfg := ScalingConfig{
		MinWorkers:         envParse("MIN_WORKERS", 1, strconv.Atoi),
		MaxWorkers:         envParse("MAX_WORKERS", 8, strconv.Atoi),
		ScaleUpThreshold:   envParse("SCALE_UP_THRESHOLD", 3.0, parseFloat),
		ScaleDownThreshold: envParse("SCALE_DOWN_THRESHOLD", 0.3, parseFloat),
		CooldownUp:         envParse("COOLDOWN_SCALE_UP", time.Minute, time.ParseDuration),
		CooldownDown:       envParse("COOLDOWN_SCALE_DOWN", 2*time.Minute, time.ParseDuration),
		BootTimeout:        envParse("BOOT_TIMEOUT", 15*time.Minute, time.ParseDuration),
		DrainTimeout:       envParse("DRAIN_TIMEOUT", 2*time.Minute, time.ParseDuration),
	}
	if err := cfg.Validate(); err != nil {
		log.Fatal(err)
	}
	interval := envParse("CHECK_INTERVAL", 5*time.Second, time.ParseDuration)
	if interval <= 0 {
		log.Fatal("CHECK_INTERVAL must be positive")
	}
	provider, err := NewProvider(os.Getenv("CLOUD_PROVIDER"))
	if err != nil {
		log.Fatal(err)
	}

	pool := NewPool(splitList(getEnv("WORKER_URLS", "")))
	scaler := NewAutoscaler(cfg, pool, provider)
	srv := &Server{pool: pool, autoscaler: scaler, adminToken: os.Getenv("ADMIN_TOKEN")}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			scaler.Tick(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	httpServer := &http.Server{
		Addr:              ":" + getEnv("PROXY_PORT", "8080"),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdown)
		for _, w := range pool.Snapshot() {
			if w.ID != "" {
				log.Printf("[proxy] still running at the provider: %s", w.ID)
			}
		}
	}()

	log.Printf("[proxy] listening on %s", httpServer.Addr)
	if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-done
}

func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimRight(strings.TrimSpace(v), "/"); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func parseFloat(s string) (float64, error) { return strconv.ParseFloat(s, 64) }

// envParse stops the program on a malformed value: a typo in MAX_WORKERS
// should not silently become a different limit.
func envParse[T any](key string, fallback T, parse func(string) (T, error)) T {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback
	}
	v, err := parse(raw)
	if err != nil {
		log.Fatalf("%s: %v", key, err)
	}
	return v
}
