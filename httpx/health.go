package httpx

import (
	"context"
	"net/http"
	"time"
)

// HealthCheck represents one named readiness probe.
type HealthCheck struct {
	Name  string
	Check func(context.Context) error
}

// HealthOptions configures HealthHandler.
type HealthOptions struct {
	Version string
	Timeout time.Duration // defaults to 2s
	Checks  []HealthCheck
}

type healthResponse struct {
	Status  string            `json:"status"`
	Version string            `json:"version,omitempty"`
	Checks  map[string]string `json:"checks,omitempty"`
}

// HealthHandler returns an http.Handler executing all Checks with Timeout.
// It responds 200 {"status":"ok"} when all pass and 503 {"status":"unavailable"}
// if any check fails (returning only "failed" without leaking raw error text).
func HealthHandler(opts HealthOptions) http.Handler {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	checks := append([]HealthCheck(nil), opts.Checks...)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()

		resp := healthResponse{
			Status:  "ok",
			Version: opts.Version,
		}
		status := http.StatusOK
		if len(checks) > 0 {
			resp.Checks = make(map[string]string, len(checks))
			for _, chk := range checks {
				if chk.Check == nil {
					continue
				}
				if err := chk.Check(ctx); err != nil {
					resp.Checks[chk.Name] = "failed"
					resp.Status = "unavailable"
					status = http.StatusServiceUnavailable
				} else {
					resp.Checks[chk.Name] = "ok"
				}
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		_ = WriteJSON(w, status, resp)
	})
}
