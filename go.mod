module campus-protocol

go 1.26.1

require github.com/gorilla/websocket v1.5.4-0.20240701034025-d67f41855da4

require (
	github.com/gen2brain/vpx v0.4.1
	github.com/kbinani/screenshot v0.0.0-20250624051815-089614a94018
	github.com/lxn/win v0.0.0-20210218163916-a377121e959e
	github.com/shibukawa/hwcamera v0.1.0
	github.com/skrashevich/go-opus v0.1.1
	golang.org/x/sys v0.51.0
)

require (
	github.com/ebitengine/purego v0.11.2 // indirect
	github.com/gen2brain/shm v0.1.0 // indirect
	github.com/godbus/dbus/v5 v5.1.0 // indirect
	github.com/jezek/xgb v1.1.1 // indirect
	golang.org/x/net v0.65.0 // indirect
)

replace github.com/skrashevich/go-opus => ./third_party/go-opus
