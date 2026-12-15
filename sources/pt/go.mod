module github.com/Qoo-330ml/Hexgate/sources/pt

go 1.26.0

require (
	github.com/Qoo-330ml/Hexgate/pkg/ptadapter v0.0.0
	github.com/Qoo-330ml/Hexgate/pkg/vfsplugin v0.0.0
	golang.org/x/net v0.65.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/andybalholm/cascadia v1.3.5 // indirect
	github.com/dlclark/regexp2/v2 v2.11.0 // indirect
	github.com/dop251/goja v0.0.0-20261213222414-9017140e7b25 // indirect
	github.com/go-sourcemap/sourcemap v2.1.3+incompatible // indirect
	github.com/google/pprof v0.0.0-20230207041349-798e818bf904 // indirect
	golang.org/x/text v0.45.0 // indirect
)

replace (
	github.com/Qoo-330ml/Hexgate/pkg/ptadapter => ../../pkg/ptadapter
	github.com/Qoo-330ml/Hexgate/pkg/vfsplugin => ../../pkg/vfsplugin
)
