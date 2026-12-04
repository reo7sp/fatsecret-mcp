package diaryfatsecret

import (
	"context"
	"errors"
	"fmt"

	"fatsecret-mcp/internal/clients/fatsecret"
	"fatsecret-mcp/internal/domain/diary"
	"fatsecret-mcp/internal/domain/food"
	"fatsecret-mcp/internal/domain/session"
)

type client interface {
	CreateDiaryEntry(context.Context, fatsecret.CreateDiaryEntryRequest) (fatsecret.CreateDiaryEntryResponse, error)
	ListDiaryEntries(context.Context, fatsecret.ListDiaryEntriesRequest) (fatsecret.ListDiaryEntriesResponse, error)
	UpdateDiaryEntry(context.Context, fatsecret.UpdateDiaryEntryRequest) (fatsecret.UpdateDiaryEntryResponse, error)
	DeleteDiaryEntry(context.Context, fatsecret.DeleteDiaryEntryRequest) (fatsecret.DeleteDiaryEntryResponse, error)

	SearchDiaryFoods(context.Context, fatsecret.SearchDiaryFoodsRequest) (fatsecret.SearchDiaryFoodsResponse, error)
}

type repository struct {
	client client
}

func NewUsecase(fatsecretClient client, foodUsecase *food.Usecase) *diary.Usecase {
	return diary.NewUsecase(&repository{client: fatsecretClient}, foodUsecase)
}

func (r *repository) CreateDiaryEntry(ctx context.Context, request diary.RepositoryCreateDiaryEntryRequest) (diary.DiaryEntry, error) {
	response, err := r.client.CreateDiaryEntry(ctx, fatsecret.CreateDiaryEntryRequest{
		AuthCookie: request.Entry.Session.AuthCookie,
		Day:        request.EpochDay,
		FoodID:     request.Entry.FoodID,
		Name:       request.Entry.Name,
		Meal:       request.Entry.Meal,
		Amount:     request.Entry.Amount,
		PortionID:  request.Entry.PortionID,
	})
	if err != nil {
		return diary.DiaryEntry{}, diaryError(fmt.Sprintf("log FatSecret food %d for %s", request.Entry.FoodID, request.Entry.Day), err)
	}

	return diary.DiaryEntry{
		EntryID:   response.Entry.EntryID,
		FoodID:    response.Entry.FoodID,
		Name:      response.Entry.Name,
		Day:       request.Entry.Day,
		Meal:      response.Entry.Meal,
		Amount:    response.Entry.Amount,
		PortionID: response.Entry.PortionID,
	}, nil
}

func (r *repository) ListDiaryEntries(ctx context.Context, request diary.RepositoryListDiaryEntriesRequest) ([]diary.DiaryEntry, error) {
	response, err := r.client.ListDiaryEntries(ctx, fatsecret.ListDiaryEntriesRequest{
		AuthCookie: request.AuthCookie,
		Day:        request.EpochDay,
	})
	if err != nil {
		return nil, diaryError(fmt.Sprintf("list FatSecret diary entries for day %d", request.EpochDay), err)
	}

	entries := make([]diary.DiaryEntry, 0, len(response.Entries))
	for _, entry := range response.Entries {
		entries = append(entries, diary.DiaryEntry{
			EntryID:   entry.EntryID,
			FoodID:    entry.FoodID,
			Name:      entry.Name,
			Meal:      entry.Meal,
			Amount:    entry.Amount,
			PortionID: entry.PortionID,
			Portion:   entry.Portion,
			Calories:  entry.Calories,
			Protein:   entry.Protein,
			Fat:       entry.Fat,
			Carbs:     entry.Carbs,
		})
	}

	return entries, nil
}

func (r *repository) UpdateDiaryEntry(ctx context.Context, request diary.RepositoryUpdateDiaryEntryRequest) (diary.DiaryEntry, error) {
	response, err := r.client.UpdateDiaryEntry(ctx, fatsecret.UpdateDiaryEntryRequest{
		AuthCookie: request.Entry.Session.AuthCookie,
		Day:        request.EpochDay,
		EntryID:    request.Entry.EntryID,
		Name:       request.Entry.Name,
		Meal:       request.Entry.Meal,
		Amount:     request.Entry.Amount,
		PortionID:  request.Entry.PortionID,
	})
	if err != nil {
		return diary.DiaryEntry{}, diaryError(fmt.Sprintf("update FatSecret diary entry %d for %s", request.Entry.EntryID, request.Entry.Day), err)
	}

	return diary.DiaryEntry{
		EntryID:   response.Entry.EntryID,
		FoodID:    response.Entry.FoodID,
		Name:      response.Entry.Name,
		Day:       request.Entry.Day,
		Meal:      response.Entry.Meal,
		Amount:    response.Entry.Amount,
		PortionID: response.Entry.PortionID,
	}, nil
}

func (r *repository) DeleteDiaryEntry(ctx context.Context, request diary.RepositoryDeleteDiaryEntryRequest) (bool, error) {
	response, err := r.client.DeleteDiaryEntry(ctx, fatsecret.DeleteDiaryEntryRequest{
		AuthCookie: request.AuthCookie,
		Day:        request.EpochDay,
		EntryID:    request.EntryID,
	})
	if err != nil {
		return false, diaryError(fmt.Sprintf("delete FatSecret diary entry %d for day %d", request.EntryID, request.EpochDay), err)
	}

	return response.Deleted, nil
}

func (r *repository) SearchDiaryFoods(ctx context.Context, request diary.RepositorySearchDiaryFoodsRequest) (diary.SearchDiaryFoodsResponse, error) {
	response, err := r.client.SearchDiaryFoods(ctx, fatsecret.SearchDiaryFoodsRequest{
		AuthCookie: request.AuthCookie,
		Query:      request.Query,
		StartDay:   request.StartDay,
		EndDay:     request.EndDay,
		Limit:      request.Limit,
	})
	if err != nil {
		return diary.SearchDiaryFoodsResponse{}, diaryError("search FatSecret diary entries", err)
	}

	foods := make([]food.FoodItem, 0, len(response.Foods))
	for _, item := range response.Foods {
		foods = append(foods, food.FoodItem(item))
	}

	return diary.SearchDiaryFoodsResponse{
		Foods:   foods,
		HasMore: response.HasMore,
	}, nil
}

func diaryError(operation string, err error) error {
	switch {
	case errors.Is(err, fatsecret.ErrDiaryEntryMismatch):
		err = errors.Join(diary.ErrWriteUnconfirmed, diary.ErrEntryMismatch, err)
	case errors.Is(err, fatsecret.ErrWriteUnconfirmed):
		err = errors.Join(diary.ErrWriteUnconfirmed, err)
	case errors.Is(err, fatsecret.ErrEntryNotFound):
		err = diary.ErrEntryNotFound
	case errors.Is(err, fatsecret.ErrSessionExpired):
		err = session.ErrCookieExpired
	}

	return fmt.Errorf("FatSecret diary repository: %s: %w", operation, err)
}
