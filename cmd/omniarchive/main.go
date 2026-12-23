// omniarchive 進入點：執行 CLI 並以非零結束碼回報錯誤。
package main

import (
	"os"

	"github.com/gakiyukr/omniarchive/internal/cli"
)

func main() {
	if err := cli.Execute(); err != nil {
		os.Exit(1)
	}
}
