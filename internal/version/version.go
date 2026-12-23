// Package version 集中管理構建版本資訊。
package version

import "runtime"

// Version 為語意化版本號；正式發布時以 -ldflags "-X ...version.Version=vX.Y.Z" 覆寫。
var Version = "0.1.0-dev"

// Commit 為構建時的 git commit 短雜湊，同樣以 -ldflags 注入；本地構建為 unknown。
var Commit = "unknown"

// String 回傳完整版本描述字串（用於 version 命令與日誌首行）。
func String() string {
	return "omniarchive " + Version + " (" + Commit + ", " + runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH + ")"
}
