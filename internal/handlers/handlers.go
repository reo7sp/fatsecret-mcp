package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/prometheus/client_golang/prometheus"

	"fatsecret-mcp/internal/domain/diary"
	"fatsecret-mcp/internal/domain/food"
	"fatsecret-mcp/internal/domain/session"
)

type Config struct {
	MCPOperationTimeout   time.Duration
	PublicURL             string
	PostgresHealthTimeout time.Duration
}

//go:generate go tool mockgen -source=handlers.go -destination=handlers_mock_test.go -package=handlers -mock_names=postgresHealthChecker=MockPostgresHealthChecker,diaryUsecase=MockDiaryUsecase,foodUsecase=MockFoodUsecase,sessionUsecase=MockSessionUsecase

type postgresHealthChecker interface {
	Ping(context.Context) error
}

type diaryUsecase interface {
	CreateDiaryEntry(context.Context, diary.CreateDiaryEntryRequest) (diary.CreateDiaryEntryResponse, error)
	ListDiaryEntries(context.Context, diary.ListDiaryEntriesRequest) (diary.ListDiaryEntriesResponse, error)
	UpdateDiaryEntry(context.Context, diary.UpdateDiaryEntryRequest) (diary.DiaryEntry, error)
	DeleteDiaryEntry(context.Context, diary.DeleteDiaryEntryRequest) (bool, error)

	SearchDiaryFoods(context.Context, diary.SearchDiaryFoodsRequest) (diary.SearchDiaryFoodsResponse, error)
}

type foodUsecase interface {
	UpdateCustomFood(context.Context, food.UpdateCustomFoodRequest) (food.CustomFoodDetails, error)
	DeleteCustomFood(context.Context, food.DeleteCustomFoodRequest) (bool, error)

	SearchCustomFoods(context.Context, food.SearchCustomFoodsRequest) ([]food.FoodItem, error)
	ListPortions(context.Context, food.ListPortionsRequest) ([]food.Portion, error)
}

type sessionUsecase interface {
	GetSession(context.Context, uuid.UUID) (session.Session, error)
	AcquireWriteLock(context.Context, uuid.UUID) (func(), error)
	AuthenticateAccessToken(context.Context, string) (uuid.UUID, error)

	RegisterClient(context.Context, session.RegisterClientRequest) (session.RegisterClientResponse, error)
	BeginAuthorization(context.Context, session.BeginAuthorizationRequest) (string, error)
	CompleteAuthorization(context.Context, session.CompleteAuthorizationRequest) (session.CompleteAuthorizationResponse, error)
	ExchangeToken(context.Context, session.ExchangeTokenRequest) (session.ExchangeTokenResponse, error)

	CreateCookieUpdateToken(context.Context, uuid.UUID) (string, error)
	CheckCookieUpdateToken(context.Context, string) (bool, error)
	UpdateCookie(context.Context, session.UpdateCookieRequest) error
}

type handler struct {
	metrics metrics
	config  Config
	issuer  string

	postgresHealth postgresHealthChecker
	diaryUsecase   diaryUsecase
	foodUsecase    foodUsecase
	sessionUsecase sessionUsecase
}

func New(
	config Config,
	postgresHealth postgresHealthChecker,
	diaryUsecase diaryUsecase,
	foodUsecase foodUsecase,
	sessionUsecase sessionUsecase,
	metricCollectors ...prometheus.Collector,
) http.Handler {
	h := handler{
		metrics:        newMetrics(metricCollectors...),
		config:         config,
		issuer:         OAuthIssuer(config.PublicURL),
		postgresHealth: postgresHealth,
		diaryUsecase:   diaryUsecase,
		foodUsecase:    foodUsecase,
		sessionUsecase: sessionUsecase,
	}

	router := echo.NewWithConfig(echo.Config{
		Logger:           slog.Default(),
		HTTPErrorHandler: handleHTTPError,
		Router:           echo.NewRouter(echo.RouterConfig{AutoHandleHEAD: true}),
	})
	router.Use(h.accessLog)
	router.GET("/metrics", echo.WrapHandler(h.metrics.endpoint))

	router.GET("/healthz", h.health)
	router.Any("/mcp", echo.WrapHandler(h.mcpHandler()), h.mcpDeadline, h.bearerAuth)

	router.GET("/.well-known/oauth-authorization-server", h.authorizationServerMetadata)
	router.GET("/.well-known/oauth-protected-resource", h.resourceMetadata)
	router.GET(resourceMetadataPath, h.resourceMetadata)

	router.POST("/register", h.oauthRegister)
	router.GET("/assets/session.css", sessionStyles)
	router.GET("/authorize", h.oauthAuthorize)
	router.POST("/authorize", h.oauthCompleteAuthorization, h.sessionForm)
	router.POST("/token", h.oauthToken)

	router.GET("/session/:updateToken", h.cookieRefreshForm)
	router.POST("/session/:updateToken", h.cookieRefreshSubmit, h.sessionForm)

	return router
}

// OAuthIssuer returns the public origin for an MCP URL, allowing HTTP on the local loopback.
func OAuthIssuer(publicURL string) string {
	address, err := url.Parse(publicURL)
	if err != nil || address.Hostname() == "" || address.User != nil ||
		address.RawQuery != "" || address.ForceQuery || address.Fragment != "" || address.RawPath != "" {
		return ""
	}

	if address.Scheme != "https" && !(address.Scheme == "http" && address.Hostname() == "127.0.0.1") {
		return ""
	}

	switch address.Path {
	case "", "/", "/mcp", "/mcp/":
		return address.Scheme + "://" + address.Host
	default:
		return ""
	}
}
