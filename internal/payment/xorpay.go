package payment

import (
	"context"
	"crypto/md5"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const defaultXorPayAPIBase = "https://xorpay.com"

type XorPayConfig struct {
	AID       string
	AppSecret string
	PayType   string // default: alipay
	APIBase   string // default: https://xorpay.com
}

type XorPayProvider struct {
	cfg    XorPayConfig
	client *http.Client
}

func NewXorPayProvider(cfg XorPayConfig, httpClient *http.Client) *XorPayProvider {
	cfg.AID = strings.TrimSpace(cfg.AID)
	cfg.AppSecret = strings.TrimSpace(cfg.AppSecret)
	cfg.PayType = strings.TrimSpace(cfg.PayType)
	if cfg.PayType == "" {
		cfg.PayType = "alipay"
	}
	cfg.APIBase = strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if cfg.APIBase == "" {
		cfg.APIBase = defaultXorPayAPIBase
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 12 * time.Second}
	}
	return &XorPayProvider{cfg: cfg, client: httpClient}
}

func (p *XorPayProvider) Name() string { return "xorpay" }

func md5LowerHex(parts ...string) string {
	var b strings.Builder
	for _, s := range parts {
		b.WriteString(s)
	}
	sum := md5.Sum([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// SignCreate computes XorPay create-order signature:
// md5(name + pay_type + price + order_id + notify_url + app_secret)
func (p *XorPayProvider) SignCreate(name, payType, price, orderID, notifyURL string) string {
	return md5LowerHex(name, payType, price, orderID, notifyURL, p.cfg.AppSecret)
}

// SignNotify computes XorPay notify callback signature:
// md5(aoid + order_id + pay_price + pay_time + app_secret)
func (p *XorPayProvider) SignNotify(aoid, orderID, payPrice, payTime string) string {
	return md5LowerHex(aoid, orderID, payPrice, payTime, p.cfg.AppSecret)
}

// SignQuery computes XorPay query2 signature:
// md5(order_id + app_secret)
func (p *XorPayProvider) SignQuery(orderID string) string {
	return md5LowerHex(orderID, p.cfg.AppSecret)
}

// SignRefund computes XorPay refund signature:
// md5(price + app_secret)
func (p *XorPayProvider) SignRefund(price string) string {
	return md5LowerHex(price, p.cfg.AppSecret)
}

func (p *XorPayProvider) CreateOrder(ctx context.Context, req CreatePayRequest) (*CreatePayResponse, error) {
	if p.cfg.AID == "" || p.cfg.AppSecret == "" {
		return nil, fmt.Errorf("XorPay 未配置 aid 或 app_secret")
	}
	if req.AmountCents <= 0 {
		return nil, fmt.Errorf("订单金额必须大于 0")
	}
	payType := strings.TrimSpace(req.PayType)
	if payType == "" {
		payType = p.cfg.PayType
	}
	price := CentsToYuan(req.AmountCents)
	sign := p.SignCreate(req.Name, payType, price, req.OrderID, req.NotifyURL)

	form := url.Values{}
	form.Set("name", req.Name)
	form.Set("pay_type", payType)
	form.Set("price", price)
	form.Set("order_id", req.OrderID)
	form.Set("notify_url", req.NotifyURL)
	if strings.TrimSpace(req.OrderUID) != "" {
		form.Set("order_uid", strings.TrimSpace(req.OrderUID))
	}
	if strings.TrimSpace(req.More) != "" {
		form.Set("more", strings.TrimSpace(req.More))
	}
	if req.ExpireSeconds > 0 {
		form.Set("expire", strconv.Itoa(req.ExpireSeconds))
	}
	form.Set("sign", sign)

	endpoint := fmt.Sprintf("%s/api/pay/%s", p.cfg.APIBase, url.PathEscape(p.cfg.AID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("调用 XorPay 下单失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return nil, fmt.Errorf("读取 XorPay 响应失败: %w", err)
	}
	rawStr := string(body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("XorPay HTTP %d: %s", resp.StatusCode, strings.TrimSpace(rawStr))
	}

	var parsed struct {
		Status   string `json:"status"`
		AOID     string `json:"aoid"`
		ExpireIn int    `json:"expire_in"`
		Info     struct {
			QR string `json:"qr"`
		} `json:"info"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("解析 XorPay 下单响应失败: %w (body=%s)", err, strings.TrimSpace(rawStr))
	}

	switch strings.ToLower(strings.TrimSpace(parsed.Status)) {
	case "ok":
		qr := strings.TrimSpace(parsed.Info.QR)
		payURL := ""
		if payType == "alipay" && qr != "" {
			payURL = AlipayDeeplink(qr)
		}
		return &CreatePayResponse{
			ProviderOrderID: strings.TrimSpace(parsed.AOID),
			QRCode:          qr,
			PayURL:          payURL,
			ExpireIn:        parsed.ExpireIn,
			Raw:             rawStr,
		}, nil
	case "fee_error":
		return nil, ErrProviderFeeInsufficient
	case "sign_error":
		return nil, ErrProviderSignInvalid
	case "order_exist":
		return nil, ErrProviderOrderExists
	case "app_off":
		return nil, ErrProviderAppOff
	default:
		msg := strings.TrimSpace(parsed.Message)
		if msg == "" {
			msg = strings.TrimSpace(parsed.Status)
		}
		return nil, fmt.Errorf("XorPay 下单拒绝: %s", msg)
	}
}

func (p *XorPayProvider) QueryOrder(ctx context.Context, orderID string) (*QueryPayResponse, error) {
	if p.cfg.AID == "" || p.cfg.AppSecret == "" {
		return nil, fmt.Errorf("XorPay 未配置 aid 或 app_secret")
	}
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		return nil, fmt.Errorf("order_id 不能为空")
	}
	sign := p.SignQuery(orderID)
	q := url.Values{}
	q.Set("order_id", orderID)
	q.Set("sign", sign)
	endpoint := fmt.Sprintf("%s/api/query2/%s?%s", p.cfg.APIBase, url.PathEscape(p.cfg.AID), q.Encode())

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("调用 XorPay 查询失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return nil, fmt.Errorf("读取 XorPay 查询响应失败: %w", err)
	}
	rawStr := string(body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("XorPay 查询 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(rawStr))
	}

	var parsed struct {
		Status string `json:"status"`
		AOID   string `json:"aoid"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("解析 XorPay 查询响应失败: %w", err)
	}

	rawStatus := strings.ToLower(strings.TrimSpace(parsed.Status))
	out := &QueryPayResponse{
		RawStatus:       rawStatus,
		ProviderOrderID: strings.TrimSpace(parsed.AOID),
		Raw:             rawStr,
	}
	switch rawStatus {
	case "payed", "success":
		out.Status = RemoteStatusPaid
	case "new":
		out.Status = RemoteStatusPending
	case "expire":
		out.Status = RemoteStatusExpired
	case "fee_error":
		out.Status = RemoteStatusFeeError
	case "not_exist":
		out.Status = RemoteStatusNotExist
	case "sign_error":
		return nil, ErrProviderSignInvalid
	default:
		return nil, fmt.Errorf("XorPay 返回未知订单状态: %s", rawStatus)
	}
	return out, nil
}

func (p *XorPayProvider) VerifyNotify(form url.Values) (*NotifyPayload, error) {
	if p.cfg.AppSecret == "" {
		return nil, fmt.Errorf("XorPay 未配置 app_secret")
	}
	aoid := strings.TrimSpace(form.Get("aoid"))
	orderID := strings.TrimSpace(form.Get("order_id"))
	payPriceRaw := strings.TrimSpace(form.Get("pay_price"))
	payTimeRaw := strings.TrimSpace(form.Get("pay_time"))
	gotSign := strings.ToLower(strings.TrimSpace(form.Get("sign")))

	if aoid == "" || orderID == "" || payPriceRaw == "" || payTimeRaw == "" || gotSign == "" {
		return nil, ErrNotifySignatureInvalid
	}

	expected := p.SignNotify(aoid, orderID, payPriceRaw, payTimeRaw)
	if subtle.ConstantTimeCompare([]byte(gotSign), []byte(expected)) != 1 {
		return nil, ErrNotifySignatureInvalid
	}

	cents, err := YuanToCents(payPriceRaw)
	if err != nil {
		return nil, fmt.Errorf("回调金额无效: %w", err)
	}

	payTime := parseXorPayTime(payTimeRaw)
	return &NotifyPayload{
		ProviderOrderID: aoid,
		OrderID:         orderID,
		PayPriceCents:   cents,
		PayPriceRaw:     payPriceRaw,
		PayTime:         payTime,
		PayTimeRaw:      payTimeRaw,
		More:            form.Get("more"),
		Detail:          form.Get("detail"),
		Raw:             form.Encode(),
	}, nil
}

func (p *XorPayProvider) Refund(ctx context.Context, providerOrderID string, amountCents int64) (*RefundResponse, error) {
	if p.cfg.AppSecret == "" {
		return nil, fmt.Errorf("XorPay 未配置 app_secret")
	}
	providerOrderID = strings.TrimSpace(providerOrderID)
	if providerOrderID == "" {
		return nil, fmt.Errorf("缺少渠道订单号 aoid")
	}
	if amountCents <= 0 {
		return nil, fmt.Errorf("退款金额必须大于 0")
	}
	price := CentsToYuan(amountCents)
	sign := p.SignRefund(price)

	form := url.Values{}
	form.Set("price", price)
	form.Set("sign", sign)

	endpoint := fmt.Sprintf("%s/api/refund/%s", p.cfg.APIBase, url.PathEscape(providerOrderID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("调用 XorPay 退款失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return nil, fmt.Errorf("读取 XorPay 退款响应失败: %w", err)
	}
	rawStr := string(body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("XorPay 退款 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(rawStr))
	}

	var parsed struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Info    string `json:"info"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("解析 XorPay 退款响应失败: %w", err)
	}

	status := strings.ToLower(strings.TrimSpace(parsed.Status))
	msg := strings.TrimSpace(parsed.Message)
	if msg == "" {
		msg = strings.TrimSpace(parsed.Info)
	}
	if status == "ok" || status == "success" {
		return &RefundResponse{Success: true, Message: msg, Raw: rawStr}, nil
	}
	if status == "sign_error" {
		return &RefundResponse{Success: false, Message: "sign_error", Raw: rawStr}, ErrProviderSignInvalid
	}
	if msg == "" {
		msg = status
	}
	return &RefundResponse{Success: false, Message: msg, Raw: rawStr}, fmt.Errorf("XorPay 退款失败: %s", msg)
}

func parseXorPayTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	layouts := []string{
		"2006-01-02 15:04:05",
		time.RFC3339,
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, raw, time.Local); err == nil {
			return t
		}
	}
	return time.Now()
}
