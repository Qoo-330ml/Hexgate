package payment

import (
	"context"
	"errors"
	"net/url"
	"time"
)

var (
	ErrProviderFeeInsufficient = errors.New("支付通道手续费余额不足 (fee_error)")
	ErrProviderSignInvalid     = errors.New("支付通道签名错误 (sign_error)")
	ErrProviderOrderExists     = errors.New("支付通道订单号已存在 (order_exist)")
	ErrProviderAppOff          = errors.New("支付通道应用未启用 (app_off)")
	ErrNotifySignatureInvalid  = errors.New("回调签名校验失败")
)

type CreatePayRequest struct {
	OrderID       string
	Name          string
	PayType       string // alipay | native
	AmountCents   int64
	NotifyURL     string
	OrderUID      string
	More          string
	ExpireSeconds int
}

type CreatePayResponse struct {
	ProviderOrderID string // XorPay aoid
	QRCode          string // QR content / URL
	PayURL          string // Optional direct URL / deeplink
	ExpireIn        int    // Seconds
	Raw             string
}

// Normalized remote order status returned by Provider.QueryOrder.
const (
	RemoteStatusNotExist = "not_exist"
	RemoteStatusPending  = "pending"
	RemoteStatusPaid     = "paid"
	RemoteStatusExpired  = "expired"
	RemoteStatusFeeError = "fee_error"
)

type QueryPayResponse struct {
	Status          string // RemoteStatus*
	RawStatus       string
	ProviderOrderID string
	Raw             string
}

type NotifyPayload struct {
	ProviderOrderID string // aoid
	OrderID         string
	PayPriceCents   int64
	PayPriceRaw     string
	PayTime         time.Time
	PayTimeRaw      string
	More            string
	Detail          string
	Raw             string
}

type RefundResponse struct {
	Success bool
	Message string
	Raw     string
}

// Provider abstracts external payment gateways (XorPay Alipay/WeChat, etc.).
type Provider interface {
	Name() string
	CreateOrder(ctx context.Context, req CreatePayRequest) (*CreatePayResponse, error)
	QueryOrder(ctx context.Context, orderID string) (*QueryPayResponse, error)
	VerifyNotify(form url.Values) (*NotifyPayload, error)
	Refund(ctx context.Context, providerOrderID string, amountCents int64) (*RefundResponse, error)
}
