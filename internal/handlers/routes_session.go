package handlers

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"net/http"

	"github.com/labstack/echo/v5"

	"fatsecret-mcp/internal/domain/session"
)

func (h handler) cookieRefreshForm(c *echo.Context) error {
	pending, err := h.sessionUsecase.CheckCookieUpdateToken(c.Request().Context(), c.Param("updateToken"))
	switch {
	case err != nil:
		logHTTPError(c, err)

		return (sessionProblem{
			Status:  http.StatusServiceUnavailable,
			Message: "Try opening this link again in a moment.",
		}).write(c)
	case !pending:
		return (sessionProblem{
			Status:  http.StatusGone,
			Message: "This link has expired or was already used. Request a new link in ChatGPT.",
		}).write(c)
	default:
		return (cookieRefreshForm{
			Status: http.StatusOK,
		}).write(c)
	}
}

func (h handler) cookieRefreshSubmit(c *echo.Context) error {
	removeCookie := c.Request().PostForm.Get("action") == "remove"
	err := h.sessionUsecase.UpdateCookie(c.Request().Context(), session.UpdateCookieRequest{
		UpdateToken:  c.Param("updateToken"),
		CookieInput:  c.Request().PostForm.Get("cookie_header"),
		RemoveCookie: removeCookie,
	})
	switch {
	case errors.Is(err, session.ErrInvalidCookie):
		return (cookieRefreshForm{
			Status:        http.StatusUnprocessableEntity,
			InvalidCookie: true,
		}).write(c)
	case errors.Is(err, session.ErrInvalidCookieUpdateToken):
		return (sessionProblem{
			Status:  http.StatusGone,
			Message: "This link has expired or was already used. Request a new link in ChatGPT.",
		}).write(c)
	case err != nil:
		logHTTPError(c, err)

		return (sessionProblem{
			Status:  http.StatusServiceUnavailable,
			Message: "Try updating the session again in a moment.",
		}).write(c)
	case removeCookie:
		return (sessionPage{
			Title:       "Signed out of FatSecret in ChatGPT",
			Description: "The saved cookie was removed. Return to ChatGPT to request a new update link when you want to sign in again.",
		}).write(c, http.StatusOK)
	default:
		return (sessionPage{
			Title:       "FatSecret session updated",
			Description: "Return to ChatGPT and retry your request.",
		}).write(c, http.StatusOK)
	}
}

type cookieRefreshForm struct {
	Status        int
	InvalidCookie bool
}

func (reply cookieRefreshForm) write(c *echo.Context) error {
	return (sessionPage{
		Title:         "Update your FatSecret session",
		InvalidCookie: reply.InvalidCookie,
		ShowForm:      true,
		ShowSignOut:   true,
	}).write(c, reply.Status)
}

type sessionPage struct {
	Title            string
	Description      string
	InteractionToken string
	InvalidCookie    bool
	ShowForm         bool
	ShowSignOut      bool
}

//go:embed templates/session.html
var sessionHTML string

//go:embed templates/session.css
var sessionCSS []byte

func sessionStyles(c *echo.Context) error {
	return c.Blob(http.StatusOK, "text/css; charset=utf-8", sessionCSS)
}

var fatSecretSessionPage = template.Must(template.New("session").Parse(sessionHTML))

type sessionProblem struct {
	Status  int
	Message string
}

func (reply sessionProblem) write(c *echo.Context) error {
	return (sessionPage{
		Title:       "FatSecret session unavailable",
		Description: reply.Message,
	}).write(c, reply.Status)
}

func sessionPageHeaders(c *echo.Context) {
	oauthNoCache(c)
	header := c.Response().Header()
	header.Set("Content-Type", "text/html; charset=utf-8")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action 'self' https://chatgpt.com; base-uri 'none'; frame-ancestors 'none'")
}

func (page sessionPage) write(c *echo.Context, status int) error {
	sessionPageHeaders(c)

	var body bytes.Buffer
	err := fatSecretSessionPage.Execute(&body, page)
	if err != nil {
		logHTTPError(c, err)
		c.Response().Header().Set(echo.HeaderContentType, echo.MIMETextPlainCharsetUTF8)

		return c.String(http.StatusInternalServerError, "session page unavailable\n")
	}

	err = c.HTMLBlob(status, body.Bytes())
	if err != nil {
		return fmt.Errorf("FatSecret session page: write HTML: %w", err)
	}

	return nil
}
