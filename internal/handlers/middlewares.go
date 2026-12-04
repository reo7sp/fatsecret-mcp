package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func (h handler) accessLog(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		started := time.Now()
		err := next(c)
		if err != nil {
			c.Echo().HTTPErrorHandler(c, err)
		}

		route := c.Path()
		if route == "/metrics" {
			return nil
		}
		if route == "" {
			route = "unmatched"
		}

		_, status := echo.ResolveResponseStatus(c.Response(), nil)
		ctx := c.Request().Context()
		duration := time.Since(started)
		h.metrics.observeHTTP(route, status, duration)

		fields := []slog.Attr{
			slog.String("method", c.Request().Method),
			slog.String("route", route),
			slog.Int("status", status),
			slog.Uint64("duration_ms", uint64(duration.Milliseconds())),
		}
		sessionID := sessionIDFromRequest(ctx)
		if sessionID != uuid.Nil {
			fields = append(fields, slog.String("session_id", sessionID.String()))
		}
		slog.LogAttrs(ctx, slog.LevelInfo, "HTTP access", fields...)

		return nil
	}
}

func handleHTTPError(c *echo.Context, err error) {
	var status echo.HTTPStatusCoder
	if !errors.As(err, &status) || status.StatusCode() < 400 || status.StatusCode() >= 500 {
		logHTTPError(c, err)
		err = echo.ErrInternalServerError
	}

	echo.DefaultHTTPErrorHandler(false)(c, err)
}

func logHTTPError(c *echo.Context, err error) {
	slog.ErrorContext(c.Request().Context(), "HTTP request failed", "method", c.Request().Method, "route", c.Path(), "error", err)
}

func (h handler) bearerAuth(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		header := c.Response().Header()
		header.Set("Cache-Control", "no-store")
		r := c.Request()
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		hasBearer := strings.EqualFold(scheme, "Bearer") && token != ""
		if hasBearer && len(token) == 43 {
			sessionID, err := h.sessionUsecase.AuthenticateAccessToken(r.Context(), token)
			if err != nil {
				logHTTPError(c, err)
				header.Set("X-Content-Type-Options", "nosniff")

				return c.String(http.StatusServiceUnavailable, "authentication unavailable\n")
			}
			if sessionID != uuid.Nil {
				ctx := context.WithValue(r.Context(), sessionIDKey{}, sessionID)
				c.SetRequest(r.WithContext(ctx))

				return next(c)
			}
		}

		challenge := `Bearer resource_metadata="` + h.issuer + resourceMetadataPath + `"`
		if hasBearer {
			challenge += `, error="invalid_token"`
		}
		header.Set("WWW-Authenticate", challenge)
		header.Set("X-Content-Type-Options", "nosniff")

		return c.String(http.StatusUnauthorized, "unauthorized\n")
	}
}

type sessionIDKey struct{}

func sessionIDFromRequest(ctx context.Context) uuid.UUID {
	sessionID, _ := ctx.Value(sessionIDKey{}).(uuid.UUID)

	return sessionID
}

func (h handler) sessionForm(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		headers := c.Request().Header
		origin := headers.Get("Origin")
		// With no-referrer, browser form navigations can send an opaque Origin.
		sameOriginForm := origin == "null" &&
			headers.Get("Sec-Fetch-Site") == "same-origin" &&
			headers.Get("Sec-Fetch-Mode") == "navigate" &&
			headers.Get("Sec-Fetch-Dest") == "document"
		if origin != "" && origin != h.issuer && !sameOriginForm {
			return (sessionProblem{
				Status:  http.StatusForbidden,
				Message: "Open the session page in your browser and try again.",
			}).write(c)
		}
		if !readOAuthForm(c) {
			return (sessionProblem{
				Status:  http.StatusBadRequest,
				Message: "Open the session page and try again.",
			}).write(c)
		}

		return next(c)
	}
}

func (h handler) mcpAccessLog(next mcp.MethodHandler) mcp.MethodHandler {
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
		duration := time.Since(started)
		h.metrics.observeToolCall(tool, outcome, duration)

		fields := []slog.Attr{
			slog.String("tool", tool),
			slog.String("status", outcome),
			slog.Uint64("duration_ms", uint64(duration.Milliseconds())),
		}
		sessionID := sessionIDFromRequest(ctx)
		if sessionID != uuid.Nil {
			fields = append(fields, slog.String("session_id", sessionID.String()))
		}
		slog.LogAttrs(ctx, slog.LevelInfo, "MCP tool call", fields...)

		if err != nil {
			// The SDK requires a JSON-RPC error to retain its wire code.
			var wire *jsonrpc.Error
			if errors.As(err, &wire) {
				return result, wire
			}

			return result, fmt.Errorf("MCP tools/call: dispatch tool: %w", err)
		}

		return result, nil
	}
}

type toolOutcomeKey struct{}

func setToolOutcome(ctx context.Context, outcome string) {
	if value, ok := ctx.Value(toolOutcomeKey{}).(*string); ok {
		*value = outcome
	}
}

func mcpProtocolErrors(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
		result, err := next(ctx, method, request)
		if err == nil {
			return result, nil
		}

		var wire *jsonrpc.Error
		if errors.As(err, &wire) {
			switch wire.Code {
			case jsonrpc.CodeInvalidParams, jsonrpc.CodeInvalidRequest, jsonrpc.CodeMethodNotFound, jsonrpc.CodeParseError:
				return nil, wire
			}
		}
		slog.ErrorContext(ctx, "MCP protocol request failed", "method", method, "error", err)

		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: internalErrorMessage}
	}
}

type mcpDeadlineKey struct{}

func (h handler) mcpDeadline(next echo.HandlerFunc) echo.HandlerFunc {
	if h.config.MCPOperationTimeout <= 0 {
		return next
	}

	return func(c *echo.Context) error {
		r := c.Request()
		ctx, cancel := context.WithTimeout(r.Context(), h.config.MCPOperationTimeout)
		defer cancel()

		deadline, _ := ctx.Deadline()
		c.SetRequest(r.WithContext(context.WithValue(ctx, mcpDeadlineKey{}, deadline)))

		return next(c)
	}
}

func mcpRequestDeadline(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
		// The SDK detaches cancellation from the HTTP request on older protocol versions.
		deadline, ok := ctx.Value(mcpDeadlineKey{}).(time.Time)
		if !ok {
			return next(ctx, method, request)
		}
		if current, ok := ctx.Deadline(); ok && !deadline.Before(current) {
			return next(ctx, method, request)
		}

		ctx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()

		return next(ctx, method, request)
	}
}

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
			Help: "MCP tool calls by tool and status.",
		}, []string{"tool", "status"}),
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

func (m metrics) observeToolCall(tool, outcome string, duration time.Duration) {
	m.toolCalls.WithLabelValues(tool, outcome).Inc()
	m.toolCallDuration.WithLabelValues(tool).Observe(duration.Seconds())
}
