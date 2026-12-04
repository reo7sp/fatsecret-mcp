package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (h handler) accessLog(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		started := time.Now()
		err := next(c)
		if err != nil {
			c.Echo().HTTPErrorHandler(c, err)
		}

		_, status := echo.ResolveResponseStatus(c.Response(), nil)
		ctx := c.Request().Context()
		route := c.Path()
		if route == "" {
			route = "unmatched"
		}
		duration := time.Since(started)
		if route != "/metrics" {
			h.metrics.observeHTTP(route, status, duration)
		}

		fields := []slog.Attr{
			slog.String("method", c.Request().Method),
			slog.String("route", route),
			slog.Int("status", status),
			slog.Duration("duration", duration),
		}
		sessionID := sessionIDFromRequest(ctx)
		if sessionID != uuid.Nil {
			fields = append(fields, slog.String("session_id", sessionID.String()))
		}
		slog.LogAttrs(ctx, slog.LevelInfo, "HTTP access", fields...)

		return nil
	}
}

func logHTTPError(c *echo.Context, err error) {
	slog.ErrorContext(c.Request().Context(), "HTTP request failed", "method", c.Request().Method, "route", c.Path(), "error", err)
}

func handleHTTPError(c *echo.Context, err error) {
	var status echo.HTTPStatusCoder
	if !errors.As(err, &status) || status.StatusCode() < 400 || status.StatusCode() >= 500 {
		logHTTPError(c, err)
		err = echo.ErrInternalServerError
	}

	echo.DefaultHTTPErrorHandler(false)(c, err)
}

type sessionIDKey struct{}

func sessionIDFromRequest(ctx context.Context) uuid.UUID {
	sessionID, _ := ctx.Value(sessionIDKey{}).(uuid.UUID)

	return sessionID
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
