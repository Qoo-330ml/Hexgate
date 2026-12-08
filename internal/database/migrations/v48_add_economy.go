package migrations

import (
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

type economyEmbyUserAccountMigrationModel struct {
	ID                uint       `gorm:"primaryKey"`
	EmbyUserID        string     `gorm:"uniqueIndex:idx_emby_user_accounts_emby_user_id;size:128"`
	EmbyUserName      string     `gorm:"size:128"`
	DisplayName       string     `gorm:"size:128"`
	Role              string     `gorm:"size:32;default:user"`
	Enabled           bool       `gorm:"default:true"`
	ExpiresAt         *time.Time `gorm:"index"`
	NeverExpires      bool       `gorm:"default:false"`
	IPThreshold       int        `gorm:"default:0"`
	Granules          int64      `gorm:"default:0"`
	AffCode           string     `gorm:"index:idx_emby_user_accounts_aff_code;size:32"`
	InviterEmbyUserID string     `gorm:"index;size:128"`
	LastCheckinDate   string     `gorm:"size:10"`
	CheckinStreak     int        `gorm:"default:0"`
	Cookie            string     `gorm:"type:text"`
	AccountName       string     `gorm:"size:128"`
	AccountUserID     string     `gorm:"size:128"`
	AccountUserName   string     `gorm:"size:128"`
	BoundAt           *time.Time
	LastLoginAt       *time.Time
	CreatedAt         time.Time `gorm:"autoCreateTime"`
	UpdatedAt         time.Time `gorm:"autoUpdateTime"`
}

func (economyEmbyUserAccountMigrationModel) TableName() string { return "emby_user_accounts" }

type economyEmbyInviteMigrationModel struct {
	Code              string    `gorm:"primaryKey;size:32"`
	ExpiresAt         time.Time `gorm:"index:idx_emby_invites_expires"`
	MaxUses           int
	UsedCount         int
	GroupID           string `gorm:"size:64"`
	AccountExpiryDate *time.Time
	InviterEmbyUserID string `gorm:"index;size:128"`
	InviteeEmbyUserID string `gorm:"index;size:128"`
	CostGranules      int64
	AffCode           string    `gorm:"index;size:32"`
	IsActive          bool      `gorm:"default:true"`
	CreatedBy         string    `gorm:"size:128"`
	CreatedAt         time.Time `gorm:"autoCreateTime"`
	UpdatedAt         time.Time `gorm:"autoUpdateTime"`
	UsedAt            *time.Time
}

func (economyEmbyInviteMigrationModel) TableName() string { return "emby_invites" }

type walletTransactionMigrationModel struct {
	ID             string `gorm:"primaryKey;size:64"`
	EmbyUserID     string `gorm:"index;size:128"`
	EmbyUserName   string `gorm:"size:128"`
	AmountGranules int64
	BalanceAfter   int64
	Type           string    `gorm:"index;size:32"`
	RelatedType    string    `gorm:"size:32"`
	RelatedID      string    `gorm:"index;size:128"`
	Note           string    `gorm:"type:text"`
	Operator       string    `gorm:"size:128"`
	CreatedAt      time.Time `gorm:"autoCreateTime;index"`
}

func (walletTransactionMigrationModel) TableName() string { return "wallet_transactions" }

type shopProductMigrationModel struct {
	ID            string `gorm:"primaryKey;size:64"`
	Name          string `gorm:"size:128"`
	Description   string `gorm:"type:text"`
	ProductType   string `gorm:"index;size:32"`
	PriceGranules int64
	DurationDays  int
	Enabled       bool `gorm:"index;default:true"`
	SortOrder     int  `gorm:"index"`
	Stock         int
	Sold          int
	CreatedAt     time.Time  `gorm:"autoCreateTime"`
	UpdatedAt     time.Time  `gorm:"autoUpdateTime"`
	DeletedAt     *time.Time `gorm:"index"`
}

func (shopProductMigrationModel) TableName() string { return "shop_products" }

type shopOrderMigrationModel struct {
	OrderID       string `gorm:"primaryKey;size:64"`
	EmbyUserID    string `gorm:"index;size:128"`
	EmbyUserName  string `gorm:"size:128"`
	ProductID     string `gorm:"index;size:64"`
	ProductName   string `gorm:"size:128"`
	ProductType   string `gorm:"index;size:32"`
	PriceGranules int64
	DurationDays  int
	Status        string    `gorm:"index;size:32"`
	GrantResult   string    `gorm:"type:text"`
	CreatedAt     time.Time `gorm:"autoCreateTime;index"`
	UpdatedAt     time.Time `gorm:"autoUpdateTime"`
	PaidAt        *time.Time
}

func (shopOrderMigrationModel) TableName() string { return "shop_orders" }

type checkinRecordMigrationModel struct {
	ID             uint   `gorm:"primaryKey"`
	EmbyUserID     string `gorm:"uniqueIndex:idx_checkin_user_date;size:128"`
	EmbyUserName   string `gorm:"size:128"`
	CheckinDate    string `gorm:"uniqueIndex:idx_checkin_user_date;index;size:10"`
	RewardGranules int64
	Streak         int
	CreatedAt      time.Time `gorm:"autoCreateTime"`
}

func (checkinRecordMigrationModel) TableName() string { return "checkin_records" }

type walletTopupOrderMigrationModel struct {
	OrderID         string `gorm:"primaryKey;size:64"`
	EmbyUserID      string `gorm:"index;size:128"`
	EmbyUserName    string `gorm:"size:128"`
	Granules        int64
	AmountCents     int
	PayType         string    `gorm:"size:32"`
	Provider        string    `gorm:"size:32"`
	ProviderOrderID string    `gorm:"size:128"`
	Status          string    `gorm:"index;size:32"`
	PayURL          string    `gorm:"type:text"`
	QRCode          string    `gorm:"type:text"`
	NotifyRaw       string    `gorm:"type:text"`
	LastError       string    `gorm:"type:text"`
	CreatedAt       time.Time `gorm:"autoCreateTime"`
	UpdatedAt       time.Time `gorm:"autoUpdateTime"`
	PaidAt          *time.Time
	ExpiresAt       time.Time `gorm:"index"`
}

func (walletTopupOrderMigrationModel) TableName() string { return "wallet_topup_orders" }

type economySettingMigrationModel struct {
	Key       string    `gorm:"primaryKey;size:64"`
	Value     string    `gorm:"type:text"`
	UpdatedAt time.Time `gorm:"autoUpdateTime"`
}

func (economySettingMigrationModel) TableName() string { return "economy_settings" }

func v48AddEconomy() []migration.Migration {
	return []migration.Migration{
		{
			Version: 48,
			Name:    "add_economy",
			Up: func(db *gorm.DB) error {
				return autoMigrateModels(
					db,
					&economyEmbyUserAccountMigrationModel{},
					&economyEmbyInviteMigrationModel{},
					&walletTransactionMigrationModel{},
					&shopProductMigrationModel{},
					&shopOrderMigrationModel{},
					&checkinRecordMigrationModel{},
					&walletTopupOrderMigrationModel{},
					&economySettingMigrationModel{},
				)
			},
		},
	}
}
