package users

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"friendship/identity"
)

var ErrInvalidSearch = errors.New("некорректные параметры поиска пользователей")

type SearchItem struct {
	ID        uint   `json:"id"`
	Name      string `json:"name"`
	Us        string `json:"us"`
	Image     string `json:"image"`
	IsPrivate bool   `json:"isPrivate" binding:"required"`
}

type SearchResult struct {
	Items   []SearchItem `json:"items"`
	Page    int          `json:"page"`
	Limit   int          `json:"limit"`
	HasMore bool         `json:"hasMore"`
}

type SearchQuery struct {
	ViewerID uint
	Text     string
	ByUS     bool
	Offset   int
	Limit    int
}

type SearchStore interface {
	SearchVisibleUsers(context.Context, SearchQuery) ([]SearchItem, error)
}

type SearchService struct {
	store SearchStore
}

func NewSearchService(store SearchStore) *SearchService {
	return &SearchService{store: store}
}

func (s *SearchService) Search(ctx context.Context, viewerID uint, q string, page, limit int) (SearchResult, error) {
	if viewerID == 0 {
		return SearchResult{}, ErrUnauthenticated
	}
	if page < 1 || page > 10000 || limit < 1 || limit > 100 || len(q) > 512 || !utf8.ValidString(q) {
		return SearchResult{}, ErrInvalidSearch
	}
	text, byUS := strings.CutPrefix(strings.TrimSpace(q), "@")
	text = identity.CleanSearch(text, byUS)
	maxLength := 100
	if byUS {
		maxLength = 32
	}
	if text == "" || utf8.RuneCountInString(text) > maxLength {
		return SearchResult{}, ErrInvalidSearch
	}

	items, err := s.store.SearchVisibleUsers(ctx, SearchQuery{
		ViewerID: viewerID, Text: text, ByUS: byUS,
		Offset: (page - 1) * limit, Limit: limit + 1,
	})
	if err != nil {
		return SearchResult{}, err
	}
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	if items == nil {
		items = []SearchItem{}
	}
	return SearchResult{Items: items, Page: page, Limit: limit, HasMore: hasMore}, nil
}
