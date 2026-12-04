package handlers

import (
	"context"
	"net/http"

	"github.com/labstack/echo/v5"
)

func (h handler) health(c *echo.Context) error {
	ctx, cancel := context.WithTimeout(c.Request().Context(), h.config.PostgresHealthTimeout)
	defer cancel()

	err := h.postgresHealth.Ping(ctx)
	if err != nil {
		logHTTPError(c, err)
		c.Response().Header().Set("X-Content-Type-Options", "nosniff")

		return c.String(http.StatusServiceUnavailable, "service unavailable\n")
	}

	return c.NoContent(http.StatusNoContent)
}
