package main

import "github.com/prometheus/client_golang/prometheus"

var (
	requestsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "gpu_autoscaler_requests_total",
		Help: "Total inference requests received",
	})
	requestDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "gpu_autoscaler_request_duration_seconds",
		Help:    "Request latency",
		Buckets: []float64{0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
	})
	inflightRequests = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "gpu_autoscaler_inflight_requests",
		Help: "Requests currently being served by workers",
	})
	activeWorkers = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "gpu_autoscaler_active_workers",
		Help: "Workers that are healthy and receiving traffic",
	})
	gpuUtilization = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "gpu_autoscaler_gpu_utilization",
		Help: "Average GPU utilization across the workers that report it",
	})
	scaleEvents = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gpu_autoscaler_scale_events_total",
		Help: "Completed scale events by direction",
	}, []string{"direction"})
)

func init() {
	prometheus.MustRegister(requestsTotal, requestDuration, inflightRequests,
		activeWorkers, gpuUtilization, scaleEvents)
}
