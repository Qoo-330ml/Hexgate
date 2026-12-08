package migrations

import (
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestV52RemoveAffCodesDropsOnlyAffCodeColumns(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TABLE emby_user_accounts (id integer primary key, aff_code text, inviter_emby_user_id text)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TABLE emby_invites (id integer primary key, aff_code text, inviter_emby_user_id text)`).Error; err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`CREATE INDEX idx_emby_user_accounts_aff_code ON emby_user_accounts(aff_code)`,
		`CREATE INDEX idx_emby_invites_aff_code ON emby_invites(aff_code)`,
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}

	if err := v52RemoveAffCodes()[0].Up(db); err != nil {
		t.Fatal(err)
	}

	for _, table := range []string{"emby_user_accounts", "emby_invites"} {
		if db.Migrator().HasColumn(table, "aff_code") {
			t.Fatalf("%s.aff_code still exists", table)
		}
		if !db.Migrator().HasColumn(table, "inviter_emby_user_id") {
			t.Fatalf("%s.inviter_emby_user_id was removed", table)
		}
	}
}
