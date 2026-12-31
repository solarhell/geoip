module github.com/solarhell/geoip

go 1.27

tool (
	connectrpc.com/connect/v2/cmd/protoc-gen-connect-go
	google.golang.org/protobuf/cmd/protoc-gen-go
)

require (
	connectrpc.com/connect/v2 v2.2.0
	github.com/BurntSushi/toml v1.6.0
	github.com/aliyun/alibabacloud-oss-go-sdk-v2 v1.6.2
	github.com/klauspost/compress v1.21.0
	github.com/lionsoul2014/ip2region/binding/golang v0.0.0-20261231051331-f1e134e2ca0e
	github.com/oschwald/maxminddb-golang v1.13.1
	golang.org/x/net v0.65.0
	google.golang.org/protobuf v1.36.12
)

require (
	github.com/coder/websocket v1.8.15 // indirect
	github.com/stretchr/testify v1.12.1 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	golang.org/x/time v0.4.0 // indirect
)
