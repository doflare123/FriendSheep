package users

import (
	"context"

	"friendship/models"
	"gorm.io/gorm"
)

type searchDB interface {
	Model(any) *gorm.DB
}

type gormSearchStore struct {
	db searchDB
}

func NewGORMSearchStore(db searchDB) SearchStore {
	return &gormSearchStore{db: db}
}

func (s *gormSearchStore) SearchVisibleUsers(ctx context.Context, query SearchQuery) ([]SearchItem, error) {
	db := s.db.Model(&models.User{}).WithContext(ctx)
	field := "users.name"
	if query.ByUS {
		field = "users.us"
	}
	// Поиск позиции буквальной подстроки не интерпретирует подчёркивание как шаблон.
	position := "STRPOS"
	if db.Dialector.Name() == "sqlite" {
		position = "INSTR"
	}
	visible := db.Select("users.id, users.name, users.us, users.image, "+
		"COALESCE(privacy.mode = ?, FALSE) AS is_private, "+
		position+"(LOWER("+field+"), LOWER(?)) AS match_position, LENGTH("+field+") AS field_length",
		PrivacyModeClosed, query.Text).
		Joins("LEFT JOIN user_privacies AS privacy ON privacy.user_id = users.id").
		Where("users.id <> ?", query.ViewerID).
		Where("privacy.user_id IS NULL OR privacy.mode IN (?, ?, ?)", PrivacyModeOpen, PrivacyModeCustom, PrivacyModeClosed)

	// Среди совпадений с первой позиции полное совпадение всегда самое короткое.
	var items []SearchItem
	err := db.Table("(?) AS matches", visible).
		Select("id, name, us, image, is_private").
		Where("match_position > 0").
		Order("match_position ASC, field_length ASC, id ASC").
		Offset(query.Offset).Limit(query.Limit).
		Scan(&items).Error
	return items, err
}
