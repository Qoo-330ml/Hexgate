module github.com/Qoo-330ml/Hexgate/sources/pt

go 1.26.0

require (
	github.com/Qoo-330ml/Hexgate/pkg/vfsplugin v0.0.0
	golang.org/x/net v0.62.0
	gopkg.in/yaml.v3 v3.0.1
)

replace github.com/Qoo-330ml/Hexgate/pkg/vfsplugin => ../../pkg/vfsplugin
