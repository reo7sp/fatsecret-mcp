package handlers

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type metrics struct {
	endpoint            http.Handler
	httpRequests        *prometheus.CounterVec
	httpRequestDuration *prometheus.HistogramVec
	toolCalls           *prometheus.CounterVec
	toolCallDuration    *prometheus.HistogramVec
}

func newMetrics(extraCollectors ...prometheus.Collector) metrics {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	registry.MustRegister(extraCollectors...)
	register := promauto.With(registry)
	buckets := []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 40, 65, 80}

	return metrics{
		endpoint: promhttp.HandlerFor(registry, promhttp.HandlerOpts{}),
		httpRequests: register.NewCounterVec(prometheus.CounterOpts{
			Name: "fatsecret_mcp_http_requests_total",
			Help: "HTTP requests by route and response status.",
		}, []string{"route", "status"}),
		httpRequestDuration: register.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "fatsecret_mcp_http_request_duration_seconds",
			Help:    "HTTP request duration by route.",
			Buckets: buckets,
		}, []string{"route"}),
		toolCalls: register.NewCounterVec(prometheus.CounterOpts{
			Name: "fatsecret_mcp_tool_calls_total",
			Help: "MCP tool calls by tool and outcome.",
		}, []string{"tool", "outcome"}),
		toolCallDuration: register.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "fatsecret_mcp_tool_duration_seconds",
			Help:    "MCP tool call duration.",
			Buckets: buckets,
		}, []string{"tool"}),
	}
}

func (m metrics) observeHTTP(route string, status int, duration time.Duration) {
	m.httpRequests.WithLabelValues(route, strconv.Itoa(status)).Inc()
	m.httpRequestDuration.WithLabelValues(route).Observe(duration.Seconds())
}

type toolOutcomeKey struct{}

func setToolOutcome(ctx context.Context, outcome string) {
	if value, ok := ctx.Value(toolOutcomeKey{}).(*string); ok {
		*value = outcome
	}
}

func (m metrics) trackToolCall(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
		call, ok := request.(*mcp.CallToolRequest)
		if method != "tools/call" || !ok {
			return next(ctx, method, request)
		}

		started := time.Now()
		outcome := "success"
		result, err := next(context.WithValue(ctx, toolOutcomeKey{}, &outcome), method, request)

		// A protocol rejection can contain an arbitrary, unregistered tool name.
		tool := "undispatched"
		if err != nil {
			outcome = "internal_error"
			var wire *jsonrpc.Error
			if errors.As(err, &wire) && wire.Code != jsonrpc.CodeInternalError {
				outcome = "request_error"
			}
		} else if call.Params != nil {
			tool = call.Params.Name
			// The SDK rejects invalid arguments before calling the typed handler.
			reply, ok := result.(*mcp.CallToolResult)
			if ok && reply.IsError && outcome == "success" {
				outcome = "request_error"
			}
		}
		m.toolCalls.WithLabelValues(tool, outcome).Inc()
		m.toolCallDuration.WithLabelValues(tool).Observe(time.Since(started).Seconds())

		return result, err
	}
}
