//go:build !cgo

package database

import (
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func getSQLiteDialector(dsn string) gorm.Dialector {
	return sqlite.Open(dsn)
}
