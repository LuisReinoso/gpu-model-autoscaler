package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Server struct {
	pool       *Pool
	autoscaler *Autoscaler
	adminToken string
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "healthy"})
	})
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/v1/", s.proxy)
	mux.HandleFunc("/admin/workers", s.admin(http.MethodGet, s.listWorkers))
	mux.HandleFunc("/admin/scale/up", s.admin(http.MethodPost, s.scaleUp))
	mux.HandleFunc("/admin/scale/down", s.admin(http.MethodPost, s.scaleDown))
	return mux
}

func (s *Server) proxy(w http.ResponseWriter, r *http.Request) {
	requestsTotal.Inc()
	worker, addr := s.pool.Acquire()
	if worker == nil {
		writeError(w, http.StatusServiceUnavailable, "no healthy workers available")
		return
	}
	defer s.pool.Release(worker)
	start := time.Now()
	defer func() { requestDuration.Observe(time.Since(start).Seconds()) }()

	target, err := url.Parse(addr)
	if err != nil {
		writeError(w, http.StatusBadGateway, "worker has an invalid address")
		return
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	director := rp.Director
	rp.Director = func(req *http.Request) {
		director(req)
		req.Host = target.Host // hosted workers route by host name
	}
	rp.FlushInterval = -1 // send streamed tokens as they arrive
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if r.Context().Err() != nil {
			return // the client left, the worker is fine
		}
		log.Printf("[proxy] worker %s: %v", addr, err)
		s.pool.MarkUnhealthy(worker)
		writeError(w, http.StatusBadGateway, "worker unavailable")
	}
	rp.ServeHTTP(w, r)
}

// admin checks the method, and the bearer token when ADMIN_TOKEN is set.
func (s *Server) admin(method string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			w.Header().Set("Allow", method)
			writeError(w, http.StatusMethodNotAllowed, "use "+method)
			return
		}
		got, want := r.Header.Get("Authorization"), "Bearer "+s.adminToken
		if s.adminToken != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			writeError(w, http.StatusUnauthorized, "missing or wrong admin token")
			return
		}
		next(w, r)
	}
}

func (s *Server) listWorkers(w http.ResponseWriter, _ *http.Request) {
	type info struct {
		ID       string      `json:"id,omitempty"`
		URL      string      `json:"url"`
		State    workerState `json:"state"`
		Inflight int         `json:"active_requests"`
	}
	out := []info{}
	for _, wk := range s.pool.Snapshot() {
		out = append(out, info{wk.ID, wk.URL, wk.State, wk.Inflight})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"workers": out, "total": len(out)})
}

func (s *Server) scaleUp(w http.ResponseWriter, r *http.Request) {
	inst, err := s.autoscaler.ScaleUp(r.Context())
	switch {
	case errors.Is(err, errAtMax):
		writeError(w, http.StatusConflict, err.Error())
	case err != nil:
		log.Printf("[admin] scale up: %v", err)
		writeError(w, http.StatusBadGateway, "the cloud provider refused the launch, see the log")
	default:
		writeJSON(w, http.StatusAccepted, inst)
	}
}

func (s *Server) scaleDown(w http.ResponseWriter, _ *http.Request) {
	id, err := s.autoscaler.ScaleDown()
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"draining": id})
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
