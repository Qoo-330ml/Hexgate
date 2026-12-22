package payment

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

type DailyReconcileRow struct {
	Date              string `json:"date"`
	CreatedOrders     int64  `json:"created_orders"`
	PaidOrders        int64  `json:"paid_orders"`
	FulfilledOrders   int64  `json:"fulfilled_orders"`
	FailedGrantOrders int64  `json:"failed_grant_orders"`
	LatePaymentOrders int64  `json:"late_payment_orders"`
	PaidByNotify      int64  `json:"paid_by_notify"`
	PaidByQuery       int64  `json:"paid_by_query"`
	GMVCents          int64  `json:"gmv_cents"`
	RefundedCents     int64  `json:"refunded_cents"`
	NetCents          int64  `json:"net_cents"`
}

type ReconcileTotals struct {
	CreatedOrders     int64 `json:"created_orders"`
	PaidOrders        int64 `json:"paid_orders"`
	FulfilledOrders   int64 `json:"fulfilled_orders"`
	FailedGrantOrders int64 `json:"failed_grant_orders"`
	LatePaymentOrders int64 `json:"late_payment_orders"`
	PaidByNotify      int64 `json:"paid_by_notify"`
	PaidByQuery       int64 `json:"paid_by_query"`
	GMVCents          int64 `json:"gmv_cents"`
	RefundedCents     int64 `json:"refunded_cents"`
	NetCents          int64 `json:"net_cents"`
}

type AnomalyOrderItem struct {
	OrderID         string     `json:"order_id"`
	ProviderOrderID string     `json:"provider_order_id"`
	ProductName     string     `json:"product_name"`
	ProductType     string     `json:"product_type"`
	EmbyUserName    string     `json:"emby_user_name"`
	AmountCents     int64      `json:"amount_cents"`
	PayStatus       string     `json:"pay_status"`
	GrantStatus     string     `json:"grant_status"`
	GrantAttempts   int        `json:"grant_attempts"`
	LastError       string     `json:"last_error"`
	LatePayment     bool       `json:"late_payment"`
	VerifySource    string     `json:"verify_source"`
	CreatedAt       time.Time  `json:"created_at"`
	PaidAt          *time.Time `json:"paid_at,omitempty"`
	UpdatedAt       time.Time  `json:"updated_at"`
	IssueCode       string     `json:"issue_code"`
	IssueLabel      string     `json:"issue_label"`
}

type StockDriftItem struct {
	ProductID        string `json:"product_id"`
	ProductName      string `json:"product_name"`
	Stock            int    `json:"stock"`
	RecordedReserved int    `json:"recorded_reserved"`
	ActualReserved   int    `json:"actual_reserved"`
	Sold             int    `json:"sold"`
}

type ReconcileAnomalies struct {
	TotalCount   int                      `json:"total_count"`
	FailedGrants []AnomalyOrderItem       `json:"failed_grants"`
	StuckGrants  []AnomalyOrderItem       `json:"stuck_grants"`
	LatePayments []AnomalyOrderItem       `json:"late_payments"`
	RefundIssues []database.PaymentRefund `json:"refund_issues"`
	StockDrifts  []StockDriftItem         `json:"stock_drifts"`
}

type ReconciliationReport struct {
	Days              int                 `json:"days"`
	GeneratedAt       time.Time           `json:"generated_at"`
	LastPaidAt        *time.Time          `json:"last_paid_at,omitempty"`
	DaysSinceLastPaid int                 `json:"days_since_last_paid"`
	Totals            ReconcileTotals     `json:"totals"`
	Daily             []DailyReconcileRow `json:"daily"`
	Anomalies         ReconcileAnomalies  `json:"anomalies"`
}

func startOfLocalDay(t time.Time) time.Time {
	lt := t.In(time.Local)
	return time.Date(lt.Year(), lt.Month(), lt.Day(), 0, 0, 0, 0, time.Local)
}

func toAnomalyItem(ord database.PaymentOrder, code, label string) AnomalyOrderItem {
	return AnomalyOrderItem{
		OrderID:         ord.OrderID,
		ProviderOrderID: ord.ProviderOrderID,
		ProductName:     ord.ProductName,
		ProductType:     ord.ProductType,
		EmbyUserName:    ord.EmbyUserName,
		AmountCents:     ord.AmountCents,
		PayStatus:       ord.PayStatus,
		GrantStatus:     ord.GrantStatus,
		GrantAttempts:   ord.GrantAttempts,
		LastError:       ord.LastError,
		LatePayment:     ord.LatePayment,
		VerifySource:    ord.VerifySource,
		CreatedAt:       ord.CreatedAt,
		PaidAt:          ord.PaidAt,
		UpdatedAt:       ord.UpdatedAt,
		IssueCode:       code,
		IssueLabel:      label,
	}
}

func isPaidLike(payStatus string) bool {
	return payStatus == PayStatusPaid || payStatus == PayStatusPartialRefunded || payStatus == PayStatusRefunded
}

// BuildReconciliationReport builds a daily ledger and current anomaly snapshot.
func (s *Store) BuildReconciliationReport(ctx context.Context, days int, now time.Time) (*ReconciliationReport, error) {
	if days <= 0 {
		days = 14
	}
	if days > 90 {
		days = 90
	}
	if now.IsZero() {
		now = time.Now()
	}

	todayStart := startOfLocalDay(now)
	windowStart := todayStart.AddDate(0, 0, -(days - 1))

	rows := make([]DailyReconcileRow, days)
	rowIndex := make(map[string]int, days)
	for i := 0; i < days; i++ {
		d := todayStart.AddDate(0, 0, -i).Format("2006-01-02")
		rows[i] = DailyReconcileRow{Date: d}
		rowIndex[d] = i
	}

	// Load orders created or paid within the window.
	var orders []database.PaymentOrder
	if err := s.db.WithContext(ctx).
		Where("created_at >= ? OR (paid_at IS NOT NULL AND paid_at >= ?)", windowStart, windowStart).
		Find(&orders).Error; err != nil {
		return nil, err
	}

	var totals ReconcileTotals
	for _, ord := range orders {
		cDate := ord.CreatedAt.In(time.Local).Format("2006-01-02")
		if idx, ok := rowIndex[cDate]; ok {
			rows[idx].CreatedOrders++
			totals.CreatedOrders++
		}
		if isPaidLike(ord.PayStatus) {
			paidRef := ord.CreatedAt
			if ord.PaidAt != nil && !ord.PaidAt.IsZero() {
				paidRef = *ord.PaidAt
			}
			pDate := paidRef.In(time.Local).Format("2006-01-02")
			if idx, ok := rowIndex[pDate]; ok {
				rows[idx].PaidOrders++
				rows[idx].GMVCents += ord.AmountCents
				totals.PaidOrders++
				totals.GMVCents += ord.AmountCents
				if ord.GrantStatus == GrantStatusDone {
					rows[idx].FulfilledOrders++
					totals.FulfilledOrders++
				}
				if ord.GrantStatus == GrantStatusFailed {
					rows[idx].FailedGrantOrders++
					totals.FailedGrantOrders++
				}
				if ord.LatePayment {
					rows[idx].LatePaymentOrders++
					totals.LatePaymentOrders++
				}
				switch ord.VerifySource {
				case "notify":
					rows[idx].PaidByNotify++
					totals.PaidByNotify++
				case "query":
					rows[idx].PaidByQuery++
					totals.PaidByQuery++
				}
			}
		}
	}

	// Load successful refunds within the window (attributed by refund UpdatedAt/CreatedAt date).
	var refunds []database.PaymentRefund
	if err := s.db.WithContext(ctx).
		Where("status = ? AND updated_at >= ?", RefundStatusSuccess, windowStart).
		Find(&refunds).Error; err != nil {
		return nil, err
	}
	for _, rf := range refunds {
		rDate := rf.UpdatedAt.In(time.Local).Format("2006-01-02")
		if idx, ok := rowIndex[rDate]; ok {
			rows[idx].RefundedCents += rf.AmountCents
			totals.RefundedCents += rf.AmountCents
		}
	}

	for i := range rows {
		rows[i].NetCents = rows[i].GMVCents - rows[i].RefundedCents
	}
	totals.NetCents = totals.GMVCents - totals.RefundedCents

	// Last paid order timestamp overall (for XorPay 30-day inactivity check).
	var lastPaid database.PaymentOrder
	var lastPaidAt *time.Time
	daysSinceLastPaid := -1
	if err := s.db.WithContext(ctx).
		Where("pay_status IN ? AND paid_at IS NOT NULL", []string{PayStatusPaid, PayStatusPartialRefunded, PayStatusRefunded}).
		Order("paid_at DESC").First(&lastPaid).Error; err == nil && lastPaid.PaidAt != nil {
		t := *lastPaid.PaidAt
		lastPaidAt = &t
		diff := int(now.Sub(t).Hours() / 24)
		if diff < 0 {
			diff = 0
		}
		daysSinceLastPaid = diff
	}

	anomalies, err := s.InspectAnomalies(ctx, now)
	if err != nil {
		return nil, err
	}

	return &ReconciliationReport{
		Days:              days,
		GeneratedAt:       now,
		LastPaidAt:        lastPaidAt,
		DaysSinceLastPaid: daysSinceLastPaid,
		Totals:            totals,
		Daily:             rows,
		Anomalies:         anomalies,
	}, nil
}

// InspectAnomalies finds operational discrepancies requiring admin visibility or action.
func (s *Store) InspectAnomalies(ctx context.Context, now time.Time) (ReconcileAnomalies, error) {
	if now.IsZero() {
		now = time.Now()
	}
	res := ReconcileAnomalies{
		FailedGrants: make([]AnomalyOrderItem, 0),
		StuckGrants:  make([]AnomalyOrderItem, 0),
		LatePayments: make([]AnomalyOrderItem, 0),
		RefundIssues: make([]database.PaymentRefund, 0),
		StockDrifts:  make([]StockDriftItem, 0),
	}

	// 1. Paid orders with failed grants.
	var failedOrds []database.PaymentOrder
	if err := s.db.WithContext(ctx).
		Where("pay_status = ? AND grant_status = ?", PayStatusPaid, GrantStatusFailed).
		Order("updated_at DESC").Limit(50).Find(&failedOrds).Error; err != nil {
		return res, err
	}
	for _, ord := range failedOrds {
		label := "权益发放失败"
		code := "grant_failed"
		if ord.GrantAttempts >= MaxAutoGrantAttempts {
			label = fmt.Sprintf("自动重试已耗尽（%d/%d），需人工处理", ord.GrantAttempts, MaxAutoGrantAttempts)
			code = "grant_exhausted"
		}
		res.FailedGrants = append(res.FailedGrants, toAnomalyItem(ord, code, label))
	}

	// 2. Paid orders stuck in none/pending grant for > 5 minutes.
	stuckCutoff := now.Add(-5 * time.Minute)
	var stuckOrds []database.PaymentOrder
	if err := s.db.WithContext(ctx).
		Where("pay_status = ? AND grant_status IN ? AND updated_at <= ?",
			PayStatusPaid, []string{GrantStatusNone, GrantStatusPending}, stuckCutoff).
		Order("updated_at ASC").Limit(50).Find(&stuckOrds).Error; err != nil {
		return res, err
	}
	for _, ord := range stuckOrds {
		res.StuckGrants = append(res.StuckGrants, toAnomalyItem(ord, "grant_stuck", "已支付超过 5 分钟仍未完成发放"))
	}

	// 3. Late payments in the last 30 days.
	lateSince := now.AddDate(0, 0, -30)
	var lateOrds []database.PaymentOrder
	if err := s.db.WithContext(ctx).
		Where("late_payment = ? AND updated_at >= ?", true, lateSince).
		Order("updated_at DESC").Limit(30).Find(&lateOrds).Error; err != nil {
		return res, err
	}
	for _, ord := range lateOrds {
		res.LatePayments = append(res.LatePayments, toAnomalyItem(ord, "late_payment", "订单过期后到账并自动补发"))
	}

	// 4. Refunds stuck in pending or failed in the last 30 days.
	refundIssues := make([]database.PaymentRefund, 0)
	if err := s.db.WithContext(ctx).
		Where("status IN ? AND created_at >= ?", []string{RefundStatusPending, RefundStatusFailed}, lateSince).
		Order("created_at DESC").Limit(30).Find(&refundIssues).Error; err != nil {
		return res, err
	}
	if refundIssues != nil {
		res.RefundIssues = refundIssues
	}

	// 5. Stock reservation drift check.
	drifts, err := s.detectStockDrifts(ctx)
	if err != nil {
		return res, err
	}
	if drifts != nil {
		res.StockDrifts = drifts
	}

	res.TotalCount = len(res.FailedGrants) + len(res.StuckGrants) + len(res.RefundIssues) + len(res.StockDrifts)
	return res, nil
}

func (s *Store) detectStockDrifts(ctx context.Context) ([]StockDriftItem, error) {
	var prods []database.PaymentProduct
	if err := s.db.WithContext(ctx).Where("deleted_at IS NULL AND (stock > 0 OR reserved != 0)").Find(&prods).Error; err != nil {
		return nil, err
	}
	if len(prods) == 0 {
		return make([]StockDriftItem, 0), nil
	}

	type reservedCountRow struct {
		ProductID string
		Cnt       int
	}
	var countRows []reservedCountRow
	if err := s.db.WithContext(ctx).
		Model(&database.PaymentOrder{}).
		Select("product_id, COUNT(*) AS cnt").
		Where("pay_status = ? AND stock_reserved = ?", PayStatusUnpaid, true).
		Group("product_id").
		Scan(&countRows).Error; err != nil {
		return nil, err
	}
	actualMap := make(map[string]int, len(countRows))
	for _, r := range countRows {
		actualMap[r.ProductID] = r.Cnt
	}

	drifts := make([]StockDriftItem, 0)
	for _, p := range prods {
		actual := actualMap[p.ID]
		if p.Reserved != actual || p.Reserved < 0 {
			drifts = append(drifts, StockDriftItem{
				ProductID:        p.ID,
				ProductName:      p.Name,
				Stock:            p.Stock,
				RecordedReserved: p.Reserved,
				ActualReserved:   actual,
				Sold:             p.Sold,
			})
		}
	}
	return drifts, nil
}

// RepairStockReservations recalculates product.reserved from active unpaid orders with stock_reserved=true.
func (s *Store) RepairStockReservations(ctx context.Context) ([]StockDriftItem, error) {
	repaired := make([]StockDriftItem, 0)
	err := s.runTx(ctx, func(tx *gorm.DB) error {
		drifts, err := (&Store{db: tx}).detectStockDrifts(ctx)
		if err != nil {
			return err
		}
		now := time.Now()
		for _, d := range drifts {
			if err := tx.Model(&database.PaymentProduct{}).
				Where("id = ?", d.ProductID).
				Updates(map[string]any{"reserved": d.ActualReserved, "updated_at": now}).Error; err != nil {
				return err
			}
			repaired = append(repaired, d)
		}
		return nil
	})
	return repaired, err
}

// ListOrdersForReconcileExport returns paid/refunded orders within the window for CSV accounting export.
func (s *Store) ListOrdersForReconcileExport(ctx context.Context, days int, now time.Time) ([]database.PaymentOrder, error) {
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		days = 365
	}
	if now.IsZero() {
		now = time.Now()
	}
	windowStart := startOfLocalDay(now).AddDate(0, 0, -(days - 1))
	var out []database.PaymentOrder
	err := s.db.WithContext(ctx).
		Where("pay_status IN ? AND (paid_at >= ? OR (paid_at IS NULL AND created_at >= ?))",
			[]string{PayStatusPaid, PayStatusPartialRefunded, PayStatusRefunded}, windowStart, windowStart).
		Order("paid_at DESC, created_at DESC").
		Limit(10000).
		Find(&out).Error
	return out, err
}

func csvSafeCell(v string) string {
	s := strings.TrimSpace(v)
	if s == "" {
		return ""
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

// FormatReconcileCSV renders paid/refunded orders into a UTF-8 BOM CSV compatible with Excel / Numbers.
func FormatReconcileCSV(orders []database.PaymentOrder) ([]byte, error) {
	var buf bytes.Buffer
	buf.Write([]byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM
	w := csv.NewWriter(&buf)
	headers := []string{
		"订单号", "通道单号", "创建时间", "支付时间", "套餐ID", "套餐名称", "类型",
		"Emby用户名", "原价(元)", "积分抵扣(元)", "实付(元)", "已退(元)", "净额(元)",
		"支付状态", "发放状态", "确认来源", "过期后补付",
	}
	if err := w.Write(headers); err != nil {
		return nil, err
	}
	for _, o := range orders {
		paidAt := ""
		if o.PaidAt != nil && !o.PaidAt.IsZero() {
			paidAt = o.PaidAt.In(time.Local).Format("2006-01-02 15:04:05")
		}
		lateText := "否"
		if o.LatePayment {
			lateText = "是"
		}
		row := []string{
			o.OrderID,
			csvSafeCell(o.ProviderOrderID),
			o.CreatedAt.In(time.Local).Format("2006-01-02 15:04:05"),
			paidAt,
			csvSafeCell(o.ProductID),
			csvSafeCell(o.ProductName),
			o.ProductType,
			csvSafeCell(o.EmbyUserName),
			CentsToYuan(o.OriginalAmountCents),
			CentsToYuan(o.PointsDiscountCents),
			CentsToYuan(o.AmountCents),
			CentsToYuan(o.RefundedCents),
			CentsToYuan(o.AmountCents - o.RefundedCents),
			o.PayStatus,
			o.GrantStatus,
			o.VerifySource,
			lateText,
		}
		if err := w.Write(row); err != nil {
			return nil, err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// InspectNotifyURL classifies a callback URL for go-live readiness: "pass" | "warn" | "fail".
func InspectNotifyURL(rawURL string) (string, string) {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return "fail", "未配置回调公网地址（notify_base_url 或系统公网地址），支付平台无法回调"
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "fail", "回调地址格式无效: " + s
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".lan") {
		return "fail", "回调地址指向本机/局域网域名（" + host + "），外网支付平台无法访问"
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			return "fail", "回调地址指向内网/回环 IP（" + host + "），外网支付平台无法访问"
		}
	}
	if u.Scheme == "http" {
		return "warn", "回调地址使用明文 HTTP（" + s + "），建议升级为 HTTPS 以保障回调传输安全"
	}
	return "pass", "回调地址已就绪（公网 HTTPS）：" + s
}
