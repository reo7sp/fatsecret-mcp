package sessionredis

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"fatsecret-mcp/internal/domain/session"
)

func TestWriteLocksAreScopedToSessionAndReleaseOnlyTheOwnersKey(t *testing.T) {
	address := os.Getenv("TEST_REDIS_URL")
	if address == "" {
		t.Skip("set TEST_REDIS_URL to use a disposable Redis instance")
	}

	ctx := t.Context()
	redisRepo, err := OpenRepository(ctx, Config{
		URL:     address,
		Timeout: time.Second,
		LockTTL: time.Minute,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, redisRepo.Close())
	})

	sessionUsecase := session.NewUsecase(nil, redisRepo, nil, "")
	sessionID := uuid.New()
	key := "fatsecret-mcp:write:" + sessionID.String()
	lockCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	release, err := sessionUsecase.AcquireWriteLock(lockCtx, sessionID)
	require.NoError(t, err)
	t.Cleanup(release)

	_, err = sessionUsecase.AcquireWriteLock(ctx, sessionID)
	require.ErrorContains(t, err, "another FatSecret write is in progress")
	releaseOther, err := redisRepo.AcquireWriteLock(ctx, uuid.New())
	require.NoError(t, err)
	releaseOther()

	cancel()
	release()
	release, err = sessionUsecase.AcquireWriteLock(ctx, sessionID)
	require.NoError(t, err)
	t.Cleanup(release)

	err = redisRepo.client.Del(ctx, key).Err()
	require.NoError(t, err)
	releaseNext, err := redisRepo.AcquireWriteLock(ctx, sessionID)
	require.NoError(t, err)
	t.Cleanup(releaseNext)

	release()
	_, err = sessionUsecase.AcquireWriteLock(ctx, sessionID)
	require.ErrorContains(t, err, "another FatSecret write is in progress")

	releaseNext()
	releaseFinal, err := redisRepo.AcquireWriteLock(ctx, sessionID)
	require.NoError(t, err)
	releaseFinal()
}
