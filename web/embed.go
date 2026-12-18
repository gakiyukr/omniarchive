// Package web 嵌入前端構建產物（vite build 輸出至 web/dist）。
//
// 使用 all:dist 讓以 "." 開頭的 dist/.gitkeep 也被嵌入：倉庫保留該佔位檔，
// 全新 clone 即使尚未執行 npm run build，go build 仍能匹配到檔案而通過；
// 此時 server.handleStatic 會回傳「前端尚未構建」提示頁。
package web

import "embed"

//go:embed all:dist
var DistFS embed.FS
