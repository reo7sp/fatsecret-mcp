package fatsecret

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// InstrumentHTTP must be called before the client starts handling requests.
func (c *Client) InstrumentHTTP() prometheus.Collector {
	registry := prometheus.NewRegistry()
	register := promauto.With(registry)
	requests := register.NewCounterVec(prometheus.CounterOpts{
		Name: "fatsecret_mcp_fatsecret_http_requests_total",
		Help: "HTTP requests sent to FatSecret by response status or transport error.",
	}, []string{"status"})
	duration := register.NewHistogram(prometheus.HistogramOpts{
		Name:    "fatsecret_mcp_fatsecret_http_request_duration_seconds",
		Help:    "Time to receive a FatSecret HTTP response or transport error.",
		Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 15, 30},
	})
	transport := c.http.Transport
	c.http.Transport = promhttp.RoundTripperFunc(
		func(request *http.Request) (*http.Response, error) {
			started := time.Now()
			response, err := transport.RoundTrip(request)
			duration.Observe(time.Since(started).Seconds())
			if err != nil {
				requests.WithLabelValues("transport_error").Inc()

				return nil, fmt.Errorf("send instrumented HTTP request to FatSecret: %w", err)
			}
			requests.WithLabelValues(strconv.Itoa(response.StatusCode)).Inc()

			return response, nil
		},
	)

	return registry
}
