module github.com/Qoo-330ml/Hexgate/drivers/115

go 1.26.0

require (
	github.com/Qoo-330ml/Hexgate/pkg/vfsplugin v0.0.0
	github.com/aead/ecdh v0.2.0
	github.com/aliyun/aliyun-oss-go-sdk v3.0.2+incompatible
	github.com/andreburgaud/crypt2go v1.1.0
	github.com/go-resty/resty/v2 v2.14.0
	github.com/pierrec/lz4/v4 v4.1.17
	github.com/pkg/errors v0.9.1
	github.com/rs/xid v1.6.0
	github.com/skip2/go-qrcode v0.0.0-20200617195104-da1b6568686e
	go.uber.org/zap v1.28.0
	golang.org/x/sync v0.24.0
	golang.org/x/time v0.16.0
)

require (
	github.com/kr/pretty v0.3.1 // indirect
	github.com/rogpeppe/go-internal v1.14.1 // indirect
	github.com/stretchr/testify v1.11.1 // indirect
	go.uber.org/multierr v1.11.0 // indirect
	golang.org/x/crypto v0.58.0 // indirect
	golang.org/x/net v0.62.0 // indirect
	gopkg.in/check.v1 v1.0.0-20201130134442-10cb98267c6c // indirect
)

replace github.com/Qoo-330ml/Hexgate/pkg/vfsplugin => ../../pkg/vfsplugin
