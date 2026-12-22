package payment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
)

// EmbyClient defines the minimal Emby API subset used by payment pre-checks,
// provisioning, fulfillment, and refund revocation. *emby.Client satisfies it.
type EmbyClient interface {
	AuthenticateByName(ctx context.Context, username, password string) (*emby.AuthenticatedUser, error)
	Users(ctx context.Context) ([]emby.User, error)
	CreateUser(ctx context.Context, username, password string) (*emby.User, error)
	SetUserLibraryPolicy(ctx context.Context, userID string, enableAllFolders bool, enabledFolderIDs []string) error
	SetUserDisabled(ctx context.Context, userID string, disabled bool) error
	DeleteUser(ctx context.Context, userID string) error
}

// CheckUsernameOptions configures duplicate-username checks before creating a new Emby user.
type CheckUsernameOptions struct {
	Username       string
	ExcludeOrderID string
	ReservedNames  []string
}

// CheckUsernameAvailable verifies that username does not collide (case-insensitively) with:
//  1. reserved names (e.g. Hexgate admin username),
//  2. any known record in Hexgate's local emby_user_accounts table,
//  3. any active unpaid or in-flight granting plan_new payment order (excluding ExcludeOrderID),
//  4. any existing user currently on the Emby server.
func CheckUsernameAvailable(ctx context.Context, client EmbyClient, db *gorm.DB, opts CheckUsernameOptions) error {
	username := strings.TrimSpace(opts.Username)
	if username == "" {
		return ErrUsernameInvalid
	}
	for _, reserved := range opts.ReservedNames {
		if r := strings.TrimSpace(reserved); r != "" && strings.EqualFold(r, username) {
			return ErrUsernameAlreadyExists
		}
	}
	if db != nil {
		if db.Migrator().HasTable(&database.EmbyUserAccount{}) {
			var acctCount int64
			if err := db.WithContext(ctx).Model(&database.EmbyUserAccount{}).
				Where("LOWER(TRIM(emby_user_name)) = LOWER(?)", username).
				Count(&acctCount).Error; err != nil {
				return fmt.Errorf("检查本地账户记录失败: %w", err)
			}
			if acctCount > 0 {
				return ErrUsernameAlreadyExists
			}
		}

		if db.Migrator().HasTable(&database.PaymentOrder{}) {
			now := time.Now()
			orderQ := db.WithContext(ctx).Model(&database.PaymentOrder{}).
				Where(
					"product_type = ? AND LOWER(TRIM(emby_user_name)) = LOWER(?) AND ((pay_status = ? AND expires_at > ?) OR (pay_status = ? AND grant_status IN ?))",
					ProductTypePlanNew,
					username,
					PayStatusUnpaid,
					now,
					PayStatusPaid,
					[]string{GrantStatusNone, GrantStatusPending},
				)
			if exID := strings.TrimSpace(opts.ExcludeOrderID); exID != "" {
				orderQ = orderQ.Where("order_id <> ?", exID)
			}
			var pendingCount int64
			if err := orderQ.Count(&pendingCount).Error; err != nil {
				return fmt.Errorf("检查在途开号订单失败: %w", err)
			}
			if pendingCount > 0 {
				return ErrUsernameAlreadyExists
			}
		}
	}
	if client == nil {
		return errors.New("Emby 客户端未初始化")
	}
	users, err := client.Users(ctx)
	if err != nil {
		return fmt.Errorf("检查 Emby 用户名可用性失败: %w", err)
	}
	for _, u := range users {
		if strings.EqualFold(strings.TrimSpace(u.Name), username) {
			return ErrUsernameAlreadyExists
		}
	}
	return nil
}

// ProvisionUserOptions describes a new Emby user to create with library policy,
// local account metadata, expiry, and optional group membership.
type ProvisionUserOptions struct {
	Username          string
	Password          string
	Email             string
	LibraryScope      string // all | selected
	AllowedLibraryIDs []string
	GroupID           string
	ValidDays         int
	FixedExpiry       *time.Time
	NeverExpires      bool
	InviterEmbyUserID string
	ExcludeOrderID    string
	ReservedNames     []string
	OnUserProvisioned func(ctx context.Context, userID, userName, password string)
	OnPoolReload      func()
}

// ProvisionUserResult contains the created user identity and effective expiry.
type ProvisionUserResult struct {
	UserID       string     `json:"emby_user_id"`
	Username     string     `json:"emby_user_name"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	NeverExpires bool       `json:"never_expires"`
	LibraryScope string     `json:"library_scope"`
	GroupID      string     `json:"group_id,omitempty"`
}

// ProvisionEmbyUser creates an Emby user and applies library policy, local account record,
// expiry, and optional group assignment. If setting library policy fails, the newly created
// Emby user is deleted so partial/unrestricted accounts are never left behind.
func ProvisionEmbyUser(
	ctx context.Context,
	client EmbyClient,
	db *gorm.DB,
	accountStore *database.EmbyUserAccountStore,
	groupStore *database.EmbyUserGroupStore,
	opts ProvisionUserOptions,
) (*ProvisionUserResult, error) {
	if client == nil {
		return nil, errors.New("Emby 客户端未初始化")
	}
	if err := CheckUsernameAvailable(ctx, client, db, CheckUsernameOptions{
		Username:       opts.Username,
		ExcludeOrderID: opts.ExcludeOrderID,
		ReservedNames:  opts.ReservedNames,
	}); err != nil {
		return nil, err
	}
	createdUser, err := client.CreateUser(ctx, opts.Username, opts.Password)
	if err != nil {
		return nil, fmt.Errorf("创建 Emby 账号失败: %w", err)
	}

	scope := strings.ToLower(strings.TrimSpace(opts.LibraryScope))
	if scope != "selected" {
		scope = "all"
	}
	enableAllFolders := scope != "selected"
	if err := client.SetUserLibraryPolicy(ctx, createdUser.ID, enableAllFolders, opts.AllowedLibraryIDs); err != nil {
		_ = client.DeleteUser(ctx, createdUser.ID)
		return nil, fmt.Errorf("写入媒体库权限失败，已安全回滚: %w", err)
	}

	var effectiveExpiry *time.Time
	if !opts.NeverExpires {
		if opts.FixedExpiry != nil && !opts.FixedExpiry.IsZero() {
			t := *opts.FixedExpiry
			effectiveExpiry = &t
		} else if opts.ValidDays > 0 {
			t := time.Now().AddDate(0, 0, opts.ValidDays)
			effectiveExpiry = &t
		}
	}

	if db != nil && accountStore != nil {
		if _, err := accountStore.UpsertLogin(db, createdUser.ID, createdUser.Name); err == nil {
			if email := strings.TrimSpace(opts.Email); email != "" {
				_ = db.Model(&database.EmbyUserAccount{}).
					Where("emby_user_id = ?", createdUser.ID).
					Update("email", email).Error
			}
			if inviterID := strings.TrimSpace(opts.InviterEmbyUserID); inviterID != "" && inviterID != createdUser.ID {
				_ = db.Model(&database.EmbyUserAccount{}).
					Where("emby_user_id = ? AND inviter_emby_user_id = ''", createdUser.ID).
					Update("inviter_emby_user_id", inviterID).Error
			}
			if opts.NeverExpires {
				_ = accountStore.SetExpiry(db, createdUser.ID, nil, true)
			} else if effectiveExpiry != nil {
				_ = accountStore.SetExpiry(db, createdUser.ID, effectiveExpiry, false)
			}
			if opts.OnUserProvisioned != nil && strings.TrimSpace(opts.Password) != "" {
				opts.OnUserProvisioned(ctx, createdUser.ID, createdUser.Name, opts.Password)
			}
		}
	}

	groupID := strings.TrimSpace(opts.GroupID)
	if groupID != "" && db != nil && groupStore != nil {
		if err := groupStore.AddMember(db, groupID, createdUser.ID); err == nil && opts.OnPoolReload != nil {
			go opts.OnPoolReload()
		}
	}

	return &ProvisionUserResult{
		UserID:       createdUser.ID,
		Username:     createdUser.Name,
		ExpiresAt:    effectiveExpiry,
		NeverExpires: opts.NeverExpires,
		LibraryScope: scope,
		GroupID:      groupID,
	}, nil
}

// GrantResult is the non-sensitive fulfillment summary stored in payment_orders.grant_result_json.
// Passwords are NEVER stored here.
type GrantResult struct {
	ProductType      string     `json:"product_type"`
	EmbyUserID       string     `json:"emby_user_id,omitempty"`
	EmbyUserName     string     `json:"emby_user_name,omitempty"`
	DurationDays     int        `json:"duration_days,omitempty"`
	PrevExpiresAt    *time.Time `json:"prev_expires_at,omitempty"`
	PrevNeverExpires bool       `json:"prev_never_expires,omitempty"`
	NewExpiresAt     *time.Time `json:"new_expires_at,omitempty"`
	NeverExpires     bool       `json:"never_expires,omitempty"`
	GroupID          string     `json:"group_id,omitempty"`
	Summary          string     `json:"summary"`
}

// RevokeResult records what entitlement changes were undone during refund.
type RevokeResult struct {
	Action           string     `json:"action"`
	RestoredExpiry   *time.Time `json:"restored_expiry,omitempty"`
	NeverExpires     bool       `json:"never_expires"`
	RemovedFromGroup string     `json:"removed_from_group,omitempty"`
	UserDisabled     bool       `json:"user_disabled,omitempty"`
	Note             string     `json:"note,omitempty"`
}

type GrantServiceDeps struct {
	Store             *Store
	AccountStore      *database.EmbyUserAccountStore
	GroupStore        *database.EmbyUserGroupStore
	EmbyClientFn      func() EmbyClient
	ProvisionKey      []byte
	Economy           EconomyHooks
	ReservedNamesFn   func() []string
	OnUserProvisioned func(ctx context.Context, userID, userName, password string)
	OnPoolReload      func()
	OnAlert           func(action, title, detail string)
}

// GrantService executes idempotent entitlement fulfillment and refund revocation.
type GrantService struct {
	deps GrantServiceDeps
}

func NewGrantService(deps GrantServiceDeps) *GrantService {
	if deps.AccountStore == nil {
		deps.AccountStore = database.NewEmbyUserAccountStore()
	}
	if deps.GroupStore == nil {
		deps.GroupStore = database.NewEmbyUserGroupStore()
	}
	return &GrantService{deps: deps}
}

// Fulfill claims the order via CAS lock and grants the purchased entitlement.
// Safe to call concurrently or repeatedly: only one execution can acquire the lock.
func (g *GrantService) Fulfill(ctx context.Context, orderID string) error {
	ord, acquired, err := g.deps.Store.AcquireGrantLockCAS(ctx, orderID)
	if err != nil {
		return err
	}
	if !acquired {
		return nil
	}

	var snap EntitlementSnapshot
	if strings.TrimSpace(ord.EntitlementSnapshotJSON) != "" {
		if err := json.Unmarshal([]byte(ord.EntitlementSnapshotJSON), &snap); err != nil {
			return g.failGrant(ctx, ord, fmt.Sprintf("解析商品权益快照失败: %v", err))
		}
	}
	if snap.ProductType == "" {
		snap.ProductType = ord.ProductType
	}

	var res *GrantResult
	var newUserID string

	switch snap.ProductType {
	case ProductTypePlanNew:
		res, newUserID, err = g.fulfillPlanNew(ctx, ord, snap)
	case ProductTypePlanRenew:
		res, err = g.fulfillPlanRenew(ctx, ord, snap)
	case ProductTypePermanent:
		res, err = g.fulfillPermanent(ctx, ord)
	case ProductTypeWhitelist:
		res, err = g.fulfillWhitelist(ctx, ord, snap)
	default:
		err = fmt.Errorf("不支持的商品类型: %s", snap.ProductType)
	}

	if err != nil {
		return g.failGrant(ctx, ord, err.Error())
	}

	resultJSON := MarshalJSONString(res)
	if err := g.deps.Store.CompleteGrantCAS(ctx, ord.OrderID, newUserID, resultJSON, time.Now()); err != nil {
		return err
	}

	// Trigger Phase 2 economy hooks (grace reset, auto-unban, cashback, inviter 10% first-pay rebate).
	if g.deps.Economy != nil {
		if latest, lErr := g.deps.Store.GetOrder(ctx, ord.OrderID); lErr == nil && latest != nil {
			cashback, inviteRebate, autoUnbanned, _ := g.deps.Economy.OnOrderFulfilled(ctx, latest)
			if cashback > 0 || inviteRebate > 0 || autoUnbanned {
				_ = g.deps.Store.RecordEvent(ctx, latest.OrderID, "economy_settled", "system",
					fmt.Sprintf("积分联动结算完成（返积分 +%d，邀请首单返利 +%d，自动解封=%v）", cashback, inviteRebate, autoUnbanned), "")
			}
		}
	}
	return nil
}

func (g *GrantService) failGrant(ctx context.Context, ord *database.PaymentOrder, errMsg string) error {
	_ = g.deps.Store.FailGrantCAS(ctx, ord.OrderID, errMsg)
	if g.deps.OnAlert != nil {
		g.deps.OnAlert(
			"payment.grant_failed",
			fmt.Sprintf("订单 %s 权益发放失败", ord.OrderID),
			fmt.Sprintf("用户 %s 购买「%s」(¥%s) 已支付但发放失败：%s",
				ord.EmbyUserName, ord.ProductName, CentsToYuan(ord.AmountCents), errMsg),
		)
	}
	return errors.New(errMsg)
}

func (g *GrantService) embyClient() EmbyClient {
	if g.deps.EmbyClientFn == nil {
		return nil
	}
	return g.deps.EmbyClientFn()
}

func (g *GrantService) fulfillPlanNew(ctx context.Context, ord *database.PaymentOrder, snap EntitlementSnapshot) (*GrantResult, string, error) {
	client := g.embyClient()
	if client == nil {
		return nil, "", errors.New("Emby 服务未配置，无法创建账号")
	}
	payload, err := DecryptProvisioningPayload(g.deps.ProvisionKey, ord.ProvisioningPayloadEnc)
	if err != nil {
		return nil, "", fmt.Errorf("解密开号信息失败: %w", err)
	}
	days := snap.DurationDays
	if days <= 0 {
		days = 30
	}
	var reserved []string
	if g.deps.ReservedNamesFn != nil {
		reserved = g.deps.ReservedNamesFn()
	}
	prov, err := ProvisionEmbyUser(ctx, client, g.deps.Store.DB(), g.deps.AccountStore, g.deps.GroupStore, ProvisionUserOptions{
		Username:          payload.Username,
		Password:          payload.Password,
		Email:             payload.Email,
		LibraryScope:      snap.LibraryScope,
		AllowedLibraryIDs: snap.AllowedLibraryIDs,
		GroupID:           snap.GroupID,
		ValidDays:         days,
		ExcludeOrderID:    ord.OrderID,
		ReservedNames:     reserved,
		OnUserProvisioned: g.deps.OnUserProvisioned,
		OnPoolReload:      g.deps.OnPoolReload,
	})
	if err != nil {
		return nil, "", err
	}
	return &GrantResult{
		ProductType:  ProductTypePlanNew,
		EmbyUserID:   prov.UserID,
		EmbyUserName: prov.Username,
		DurationDays: days,
		NewExpiresAt: prov.ExpiresAt,
		GroupID:      prov.GroupID,
		Summary:      fmt.Sprintf("已创建 Emby 账号 %s，有效期 +%d 天", prov.Username, days),
	}, prov.UserID, nil
}

func (g *GrantService) fulfillPlanRenew(ctx context.Context, ord *database.PaymentOrder, snap EntitlementSnapshot) (*GrantResult, error) {
	userID := strings.TrimSpace(ord.EmbyUserID)
	if userID == "" {
		return nil, errors.New("订单缺少目标 Emby 用户 ID")
	}
	days := snap.DurationDays
	if days <= 0 {
		return nil, fmt.Errorf("续费天数无效: %d", days)
	}

	db := g.deps.Store.DB()
	acct, err := g.deps.AccountStore.GetByEmbyUserID(db, userID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		acct, err = g.deps.AccountStore.UpsertLogin(db, userID, ord.EmbyUserName)
	}
	if err != nil {
		return nil, fmt.Errorf("读取用户账号失败: %w", err)
	}

	var prevExp *time.Time
	if acct.ExpiresAt != nil {
		t := *acct.ExpiresAt
		prevExp = &t
	}
	prevNever := acct.NeverExpires

	now := time.Now()
	base := now
	if prevExp != nil && prevExp.After(now) {
		base = *prevExp
	}
	newExp := base.AddDate(0, 0, days)

	if err := g.deps.AccountStore.SetExpiry(db, userID, &newExp, false); err != nil {
		return nil, fmt.Errorf("更新账号有效期失败: %w", err)
	}
	// Best-effort re-enable in Emby if the account was disabled on expiry.
	if client := g.embyClient(); client != nil {
		_ = client.SetUserDisabled(ctx, userID, false)
	}

	return &GrantResult{
		ProductType:      ProductTypePlanRenew,
		EmbyUserID:       userID,
		EmbyUserName:     ord.EmbyUserName,
		DurationDays:     days,
		PrevExpiresAt:    prevExp,
		PrevNeverExpires: prevNever,
		NewExpiresAt:     &newExp,
		Summary:          fmt.Sprintf("账号 %s 有效期延长 %d 天，新到期日 %s", ord.EmbyUserName, days, newExp.Format("2006-01-02")),
	}, nil
}

func (g *GrantService) fulfillPermanent(ctx context.Context, ord *database.PaymentOrder) (*GrantResult, error) {
	userID := strings.TrimSpace(ord.EmbyUserID)
	if userID == "" {
		return nil, errors.New("订单缺少目标 Emby 用户 ID")
	}
	db := g.deps.Store.DB()
	acct, err := g.deps.AccountStore.GetByEmbyUserID(db, userID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		acct, err = g.deps.AccountStore.UpsertLogin(db, userID, ord.EmbyUserName)
	}
	if err != nil {
		return nil, fmt.Errorf("读取用户账号失败: %w", err)
	}
	var prevExp *time.Time
	if acct.ExpiresAt != nil {
		t := *acct.ExpiresAt
		prevExp = &t
	}
	prevNever := acct.NeverExpires

	if err := g.deps.AccountStore.SetExpiry(db, userID, nil, true); err != nil {
		return nil, fmt.Errorf("设置永久有效失败: %w", err)
	}
	if client := g.embyClient(); client != nil {
		_ = client.SetUserDisabled(ctx, userID, false)
	}
	return &GrantResult{
		ProductType:      ProductTypePermanent,
		EmbyUserID:       userID,
		EmbyUserName:     ord.EmbyUserName,
		PrevExpiresAt:    prevExp,
		PrevNeverExpires: prevNever,
		NeverExpires:     true,
		Summary:          fmt.Sprintf("账号 %s 已升级为永久有效", ord.EmbyUserName),
	}, nil
}

func (g *GrantService) fulfillWhitelist(ctx context.Context, ord *database.PaymentOrder, snap EntitlementSnapshot) (*GrantResult, error) {
	userID := strings.TrimSpace(ord.EmbyUserID)
	if userID == "" {
		return nil, errors.New("订单缺少目标 Emby 用户 ID")
	}
	db := g.deps.Store.DB()
	acct, err := g.deps.AccountStore.GetByEmbyUserID(db, userID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		acct, err = g.deps.AccountStore.UpsertLogin(db, userID, ord.EmbyUserName)
	}
	if err != nil {
		return nil, fmt.Errorf("读取用户账号失败: %w", err)
	}
	var prevExp *time.Time
	if acct.ExpiresAt != nil {
		t := *acct.ExpiresAt
		prevExp = &t
	}
	prevNever := acct.NeverExpires

	if err := g.deps.AccountStore.SetExpiry(db, userID, nil, true); err != nil {
		return nil, fmt.Errorf("设置白名单永久有效失败: %w", err)
	}
	groupID := strings.TrimSpace(snap.GroupID)
	if groupID != "" {
		if err := g.deps.GroupStore.AddMember(db, groupID, userID); err != nil {
			return nil, fmt.Errorf("加入白名单分组失败: %w", err)
		}
		if g.deps.OnPoolReload != nil {
			go g.deps.OnPoolReload()
		}
	}
	if client := g.embyClient(); client != nil {
		_ = client.SetUserDisabled(ctx, userID, false)
	}
	return &GrantResult{
		ProductType:      ProductTypeWhitelist,
		EmbyUserID:       userID,
		EmbyUserName:     ord.EmbyUserName,
		PrevExpiresAt:    prevExp,
		PrevNeverExpires: prevNever,
		NeverExpires:     true,
		GroupID:          groupID,
		Summary:          fmt.Sprintf("账号 %s 已开通白名单永久权益", ord.EmbyUserName),
	}, nil
}

// Revoke rolls back the entitlement previously granted for an order when refunding.
func (g *GrantService) Revoke(ctx context.Context, ord *database.PaymentOrder) (*RevokeResult, error) {
	if ord == nil || ord.GrantStatus != GrantStatusDone {
		return &RevokeResult{Action: "noop", Note: "订单尚未发放权益，无需回收"}, nil
	}
	userID := strings.TrimSpace(ord.EmbyUserID)
	if userID == "" {
		return &RevokeResult{Action: "noop", Note: "订单未关联 Emby 用户 ID"}, nil
	}

	var prevGrant GrantResult
	if strings.TrimSpace(ord.GrantResultJSON) != "" {
		_ = json.Unmarshal([]byte(ord.GrantResultJSON), &prevGrant)
	}
	var snap EntitlementSnapshot
	if strings.TrimSpace(ord.EntitlementSnapshotJSON) != "" {
		_ = json.Unmarshal([]byte(ord.EntitlementSnapshotJSON), &snap)
	}

	db := g.deps.Store.DB()
	now := time.Now()

	switch ord.ProductType {
	case ProductTypePlanRenew:
		acct, err := g.deps.AccountStore.GetByEmbyUserID(db, userID)
		if err != nil {
			return nil, fmt.Errorf("读取账号失败: %w", err)
		}
		days := snap.DurationDays
		if days <= 0 {
			days = prevGrant.DurationDays
		}
		var targetExp time.Time
		if acct.ExpiresAt != nil && days > 0 {
			targetExp = acct.ExpiresAt.AddDate(0, 0, -days)
		} else if prevGrant.PrevExpiresAt != nil {
			targetExp = *prevGrant.PrevExpiresAt
		} else {
			targetExp = now
		}
		if err := g.deps.AccountStore.SetExpiry(db, userID, &targetExp, false); err != nil {
			return nil, fmt.Errorf("回退到期时间失败: %w", err)
		}
		return &RevokeResult{
			Action:         "rollback_days",
			RestoredExpiry: &targetExp,
			Note:           fmt.Sprintf("已回退 %d 天，当前到期日 %s", days, targetExp.Format("2006-01-02")),
		}, nil

	case ProductTypePermanent:
		restoreExp := prevGrant.PrevExpiresAt
		if restoreExp == nil {
			t := now
			restoreExp = &t
		}
		if err := g.deps.AccountStore.SetExpiry(db, userID, restoreExp, prevGrant.PrevNeverExpires); err != nil {
			return nil, fmt.Errorf("撤销永久标记失败: %w", err)
		}
		return &RevokeResult{
			Action:         "revoke_permanent",
			RestoredExpiry: restoreExp,
			NeverExpires:   prevGrant.PrevNeverExpires,
			Note:           "已撤销永久有效标记",
		}, nil

	case ProductTypeWhitelist:
		groupID := strings.TrimSpace(snap.GroupID)
		if groupID == "" {
			groupID = strings.TrimSpace(prevGrant.GroupID)
		}
		if groupID != "" {
			_ = g.deps.GroupStore.RemoveMember(db, groupID, userID)
			if g.deps.OnPoolReload != nil {
				go g.deps.OnPoolReload()
			}
		}
		restoreExp := prevGrant.PrevExpiresAt
		if restoreExp == nil {
			t := now
			restoreExp = &t
		}
		if err := g.deps.AccountStore.SetExpiry(db, userID, restoreExp, prevGrant.PrevNeverExpires); err != nil {
			return nil, fmt.Errorf("撤销白名单永久标记失败: %w", err)
		}
		return &RevokeResult{
			Action:           "revoke_whitelist",
			RestoredExpiry:   restoreExp,
			NeverExpires:     prevGrant.PrevNeverExpires,
			RemovedFromGroup: groupID,
			Note:             "已移出白名单分组并撤销永久有效标记",
		}, nil

	case ProductTypePlanNew:
		t := now
		_ = g.deps.AccountStore.SetExpiry(db, userID, &t, false)
		disabled := false
		if client := g.embyClient(); client != nil {
			if err := client.SetUserDisabled(ctx, userID, true); err == nil {
				disabled = true
			}
		}
		return &RevokeResult{
			Action:         "disable_new_account",
			RestoredExpiry: &t,
			UserDisabled:   disabled,
			Note:           "已将该新开账号到期日置为立即过期并尝试禁用 Emby 登录",
		}, nil

	default:
		return &RevokeResult{Action: "noop", Note: "未知商品类型"}, nil
	}
}
