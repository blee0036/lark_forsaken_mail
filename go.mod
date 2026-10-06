module lark-forsaken-mail

go 1.25.0

require github.com/hashicorp/golang-lru/v2 v2.0.7

require (
	github.com/emersion/go-message v0.18.1
	github.com/emersion/go-smtp v0.21.3
	github.com/larksuite/oapi-sdk-go/v3 v3.9.9
	modernc.org/sqlite v1.34.4
)

require (
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/emersion/go-sasl v0.0.0-20200509203442-7bfe0ed36a21 // indirect
	github.com/gogo/protobuf v1.3.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/gorilla/websocket v1.5.0 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v0.1.9 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/sys v0.43.0 // indirect
	modernc.org/gc/v3 v3.0.0-20240107210532-573471604cb6 // indirect
	modernc.org/libc v1.55.3 // indirect
	modernc.org/mathutil v1.6.0 // indirect
	modernc.org/memory v1.8.0 // indirect
	modernc.org/strutil v1.2.0 // indirect
	modernc.org/token v1.1.0 // indirect
)

require (
	github.com/dustinkirkland/golang-petname v0.0.0-20260215035315-f0c533e9ce9b
	golang.org/x/net v0.53.0
	golang.org/x/text v0.36.0
)

// property-based testing（测试专用）：全部属性测试统一使用
// gopter.DefaultTestParameters() 并设置 MinSuccessfulTests = 100。
require github.com/leanovate/gopter v0.2.11
