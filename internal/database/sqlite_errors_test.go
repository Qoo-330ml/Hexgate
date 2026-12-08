package database

import (
	"errors"
	"fmt"
	"testing"

	"gorm.io/gorm"
)

func TestIsSQLiteBusy(t *testing.T) {
	base := errors.New("database is locked")

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "sqlite_busy text", err: errors.New("database is locked"), want: true},
		{name: "capitalized", err: errors.New("Database Is Locked"), want: true},
		{name: "locked table", err: errors.New("database table is locked"), want: true},
		{name: "driver code name", err: errors.New("SQLITE_BUSY (5)"), want: true},
		{name: "driver locked code", err: errors.New("SQLITE_LOCKED"), want: true},
		{name: "wrapped", err: fmt.Errorf("adjust wallet: %w", base), want: true},
		{name: "double wrapped", err: fmt.Errorf("handler: %w", fmt.Errorf("wallet: %w", base)), want: true},
		{name: "record not found", err: gorm.ErrRecordNotFound, want: false},
		{name: "constraint", err: errors.New("UNIQUE constraint failed: emby_user_accounts.emby_user_id"), want: false},
		{name: "syntax", err: errors.New("near \"SELEC\": syntax error"), want: false},
		{name: "empty message", err: errors.New(""), want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsSQLiteBusy(tc.err); got != tc.want {
				t.Fatalf("IsSQLiteBusy(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
