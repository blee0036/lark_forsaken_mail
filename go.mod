module lark-forsaken-mail

go 1.26.0

require github.com/hashicorp/golang-lru/v2 v2.0.7

require (
	github.com/emersion/go-message v0.18.2
	github.com/emersion/go-smtp v0.26.0
	github.com/larksuite/oapi-sdk-go/v3 v3.14.0
	modernc.org/sqlite v1.64.0
)

require (
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/emersion/go-sasl v0.0.0-20241020182733-b788ff22d5a6 // indirect
	github.com/gogo/protobuf v1.3.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.2.1 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/sys v0.51.0 // indirect
	modernc.org/gc/v3 v3.2.1 // indirect
	modernc.org/libc v1.83.2 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.13.2 // indirect
)

require (
	github.com/dustinkirkland/golang-petname v0.0.0-20261016130456-fdd95a3d0543
	golang.org/x/net v0.65.0
	golang.org/x/text v0.45.0
)

// property-based testing（测试专用）：全部属性测试统一使用
// gopter.DefaultTestParameters() 并设置 MinSuccessfulTests = 100。
require github.com/leanovate/gopter v0.2.11
