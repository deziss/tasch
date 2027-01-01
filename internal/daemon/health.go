package daemon

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/deziss/tasch/internal/config"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// schedulerStallThreshold is how long the dispatch loop may go without a tick before /health
// reports the master unhealthy. The loop ticks once a second.
const schedulerStallThreshold = 30 * time.Second

// --- Health Endpoints ---

func startHealthAndMetrics(srv *schedulerServer, cfg *config.Config) *http.Server {
	port := cfg.Ports.Metrics
	initMetrics()
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		// Liveness reflects the scheduling loop, not just the HTTP server. A constant 200 stayed
		// green after the dispatch goroutine died, so nothing ever restarted a wedged master.
		last := srv.lastTick.Load()
		if last > 0 && time.Since(time.Unix(0, last)) > schedulerStallThreshold {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status": "unhealthy", "reason": "scheduling loop stalled",
				"last_tick_seconds_ago": int(time.Since(time.Unix(0, last)).Seconds()),
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/ready", func(w http.ResponseWriter, r *http.Request) {
		members := srv.clusterMembers()
		w.Header().Set("Content-Type", "application/json")
		if ok, reason := srv.readiness(); !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "not_ready", "reason": reason})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "ready", "members": len(members),
			"queue_depth": srv.queue.QueueLen(), "draining": srv.draining.Load(),
		})
	})
	bind := cfg.MetricsBind
	if bind == "" {
		bind = "0.0.0.0"
	}
	addr := fmt.Sprintf("%s:%d", bind, port)

	// Explicit timeouts: the zero-value http.Server has none, so a handful of connections
	// dribbling headers could exhaust the master's file descriptors.
	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		slog.Info("health and metrics listening", "addr", addr)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("health/metrics server error", "error", err)
		}
	}()
	return server
}
