package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/version"
)

// versionShort 回傳根命令 --version 旗標使用的短版本字串。
func versionShort() string {
	return version.Version + " (" + version.Commit + ")"
}

// newVersionCmd 顯示完整版本資訊。
func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "顯示版本資訊",
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Println(version.String())
			return nil
		},
	}
}
