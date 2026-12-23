package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/oidc"
)

// newOIDCCmd 建立 OIDC SSO 維運命令群組。
//
// Web 設定頁已有「測試連線」按鈕；本命令提供 config.yaml / 環境變數
// 這個配置入口的等價測試手段（同時會套用 Web 保存的 settings 覆蓋）。
func newOIDCCmd(f *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "oidc",
		Short: "OIDC SSO 維運（測試目前生效設定）",
	}
	cmd.AddCommand(newOIDCTestCmd(f))
	return cmd
}

// newOIDCTestCmd 以目前生效的設定（settings > config.yaml > env）執行連線測試：
// discovery、issuer 相符、JWKS 可取得、client 憑證可用。
// 完整登入流程仍需以瀏覽器實際登入一次。
func newOIDCTestCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "test",
		Short: "測試目前生效的 OIDC 設定（settings > config.yaml > env）",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			cfg := oidc.LoadSettingsConfig(cmd.Context(), app.DB, app.Key, oidcConfigFromConfig(app.Cfg))
			if !cfg.Enabled {
				return fmt.Errorf("OIDC 未啟用；可在 config.yaml（auth.oidc）、OMNIARCHIVE_OIDC_* 環境變數或 Web「設定 → 帳戶安全」啟用")
			}
			fmt.Printf("測試 OIDC 設定：%s\n", cfg.Issuer)
			res, err := oidc.TestConnection(cmd.Context(), cfg, nil)
			if err != nil {
				return err
			}
			fmt.Printf("  discovery / issuer：%s\n", res.Issuer)
			fmt.Printf("  授權端點：%s\n", res.AuthEndpoint)
			fmt.Printf("  Token 端點：%s\n", res.TokenEndpoint)
			fmt.Printf("  JWKS 金鑰：%d 把\n", res.JWKSKeys)
			fmt.Printf("  Client 認證：%s\n", boolLabel(res.ClientCredentials))
			if res.Note != "" {
				fmt.Printf("  %s\n", res.Note)
			}
			fmt.Println("連線測試通過。")
			return nil
		},
	}
}

// oidcConfigFromConfig 將 config.yaml / env 的 OIDC 設定轉為 oidc.Config。
func oidcConfigFromConfig(c *config.Config) oidc.Config {
	base := c.Auth.OIDC
	return oidc.Config{
		Enabled:       base.Enabled,
		Issuer:        base.Issuer,
		ClientID:      base.ClientID,
		ClientSecret:  base.ClientSecret,
		RedirectURL:   base.RedirectURL,
		Scopes:        base.Scopes,
		UsernameClaim: base.UsernameClaim,
		AllowedEmails: base.AllowedEmails,
	}
}

// boolLabel 回傳繁體中文的布林標籤。
func boolLabel(v bool) string {
	if v {
		return "通過"
	}
	return "失敗"
}
