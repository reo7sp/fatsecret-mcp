package diary

import (
	"context"
	"errors"

	"fatsecret-mcp/internal/utils/fatsecretcookie"
	"fatsecret-mcp/internal/utils/requesterror"
)

var (
	ErrWriteUnconfirmed = errors.New("FatSecret write outcome is unknown; inspect the diary before retrying")
	ErrEntryMismatch    = errors.New("FatSecret diary entry differs from requested values")
	ErrEntryNotFound    = requesterror.Message("FatSecret diary entry was not found on the specified day")
)

type RepositoryCreateDiaryEntryRequest struct {
	Entry    CreateDiaryEntryRequest
	EpochDay int64
}

type RepositoryListDiaryEntriesRequest struct {
	AuthCookie fatsecretcookie.Auth
	EpochDay   int64
}

type RepositoryUpdateDiaryEntryRequest struct {
	Entry    UpdateDiaryEntryRequest
	EpochDay int64
}

type RepositoryDeleteDiaryEntryRequest struct {
	AuthCookie fatsecretcookie.Auth
	EntryID    int64
	EpochDay   int64
}

type RepositorySearchDiaryFoodsRequest struct {
	AuthCookie fatsecretcookie.Auth
	Query      string
	StartDay   int64
	EndDay     int64
	Limit      int
}

//go:generate go tool mockgen -source=repository.go -destination=repository_mock_test.go -package=diary -mock_names=repository=MockRepository

type repository interface {
	CreateDiaryEntry(context.Context, RepositoryCreateDiaryEntryRequest) (DiaryEntry, error)
	ListDiaryEntries(context.Context, RepositoryListDiaryEntriesRequest) ([]DiaryEntry, error)
	UpdateDiaryEntry(context.Context, RepositoryUpdateDiaryEntryRequest) (DiaryEntry, error)
	DeleteDiaryEntry(context.Context, RepositoryDeleteDiaryEntryRequest) (bool, error)

	SearchDiaryFoods(context.Context, RepositorySearchDiaryFoodsRequest) (SearchDiaryFoodsResponse, error)
}
