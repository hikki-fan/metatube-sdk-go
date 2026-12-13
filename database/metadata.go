package database

import (
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func MetadataID(provider, id string) clause.Expr {
	if strings.EqualFold(provider, "JavDB") || strings.EqualFold(provider, "JavDBActor") {
		return gorm.Expr("id = ?", id)
	}
	return gorm.Expr("id COLLATE NOCASE = ?", id)
}

func MovieSearchID(rawID, keyword string) clause.Expr {
	return gorm.Expr(`(
		(provider COLLATE NOCASE = 'JavDB' AND id = ?)
		OR (provider COLLATE NOCASE <> 'JavDB' AND id COLLATE NOCASE = ?)
	)`, rawID, keyword)
}
