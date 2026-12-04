package sessionredis

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"fatsecret-mcp/internal/utils/requesterror"
)

type Config struct {
	URL     string
	Timeout time.Duration
	LockTTL time.Duration
}

type Repository struct {
	client          *redis.Client
	timeout         time.Duration
	lockTTL         time.Duration
	commandDuration *prometheus.HistogramVec
}

var releaseLock = redis.NewScript(`
	if redis.call("GET", KEYS[1]) == ARGV[1] then
		return redis.call("DEL", KEYS[1])
	end
	return 0
`)

type redisLogger struct{}

func (redisLogger) Printf(ctx context.Context, format string, args ...any) {
	slog.ErrorContext(ctx, fmt.Sprintf(format, args...), "component", "redis")
}

func OpenRepository(ctx context.Context, config Config) (*Repository, error) {
	options, err := redis.ParseURL(config.URL)
	if err != nil {
		return nil, errors.New("invalid REDIS_URL")
	}
	if config.Timeout <= 0 || config.LockTTL <= 0 {
		return nil, errors.New("Redis timeout and lock TTL must be positive")
	}

	options.MaxRetries = -1
	options.ContextTimeoutEnabled = true
	options.DialTimeout = config.Timeout
	options.ReadTimeout = config.Timeout
	options.WriteTimeout = config.Timeout

	pingCtx, cancel := context.WithTimeout(ctx, config.Timeout)
	defer cancel()

	redis.SetLogger(redisLogger{})
	client := redis.NewClient(options)
	commandDuration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "fatsecret_mcp_redis_command_duration_seconds",
		Help: "Duration of Redis commands and pipelines including those that return errors.",
	}, []string{"outcome"})
	client.AddHook(commandMetrics{duration: commandDuration})
	err = client.Ping(pingCtx).Err()
	if err != nil {
		_ = client.Close()

		return nil, fmt.Errorf("connect to Redis for FatSecret write locks: %w", err)
	}

	return &Repository{
		client:          client,
		timeout:         config.Timeout,
		lockTTL:         config.LockTTL,
		commandDuration: commandDuration,
	}, nil
}

func (r *Repository) Close() error {
	err := r.client.Close()
	if err != nil {
		return fmt.Errorf("close Redis for FatSecret write locks: %w", err)
	}

	return nil
}

func (r *Repository) AcquireWriteLock(ctx context.Context, sessionID uuid.UUID) (func(), error) {
	key := "fatsecret-mcp:write:" + sessionID.String()
	token := rand.Text()

	acquired, err := r.client.SetNX(ctx, key, token, r.lockTTL).Result()
	if err != nil {
		return nil, fmt.Errorf("acquire Redis lock for FatSecret write: %w", err)
	}
	if !acquired {
		return nil, requesterror.Message("another FatSecret write is in progress; wait for it to finish")
	}

	return func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.timeout)
		defer cancel()

		// If Redis is unavailable, the key still expires at its TTL.
		err := releaseLock.Run(releaseCtx, r.client, []string{key}, token).Err()
		if err != nil {
			slog.ErrorContext(releaseCtx, "release FatSecret write lock", "error", err)
		}
	}, nil
}
