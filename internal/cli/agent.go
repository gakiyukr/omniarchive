package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/agent"
	"github.com/gakiyukr/omniarchive/internal/nodes"
	"github.com/gakiyukr/omniarchive/internal/version"
)

// newAgentCmd 建立分散式子節點（Worker Agent）子命令群組：`omniarchive agent enroll|run`。
func newAgentCmd() *cobra.Command {
	agentCmd := &cobra.Command{
		Use:   "agent",
		Short: "分散式子節點（Worker Agent）註冊與執行",
		Long: "在其他 VPS 上將本程式作為分散式子節點運行：\n" +
			"  1. omniarchive agent enroll --master https://... --token enroll_...\n" +
			"  2. omniarchive agent run --config /opt/tg-agent/agent.yaml\n" +
			"子節點無需開放任何公網埠，主動透過 HTTPS 向中控領取最小權限工單並在本機完成下載、解壓與上傳。",
	}
	agentCmd.AddCommand(
		newAgentEnrollCmd(),
		newAgentRunCmd(),
	)
	return agentCmd
}

func newAgentEnrollCmd() *cobra.Command {
	var (
		masterURL         string
		token             string
		name              string
		cfgPath           string
		dataDir           string
		filesDir          string
		allowInsecureHTTP bool
	)

	cmd := &cobra.Command{
		Use:   "enroll",
		Short: "使用一次性註冊權杖向中控註冊子節點並產生 agent.yaml",
		RunE: func(cmd *cobra.Command, args []string) error {
			if cfgPath == "" {
				cfgPath = "./agent.yaml"
			}
			if dataDir == "" {
				dataDir = filepath.Join(filepath.Dir(cfgPath), "data")
			}
			if filesDir == "" {
				filesDir = filepath.Join(filepath.Dir(cfgPath), "files")
			}
			tmpCfg := &agent.Config{
				MasterURL:         masterURL,
				DataDir:           dataDir,
				FilesDir:          filesDir,
				AllowInsecureHTTP: allowInsecureHTTP,
			}
			if err := tmpCfg.Validate(); err != nil {
				return err
			}

			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()

			caps, rcloneBin, sevenZipBin, ytdlpBin, chromeBin := agent.DetectTools(ctx, tmpCfg)
			client := agent.NewClient(tmpCfg.MasterURL, "", "")
			resp, err := client.Enroll(ctx, nodes.EnrollRequest{
				Token:        token,
				Name:         name,
				Version:      version.Version,
				OSArch:       runtime.GOOS + "/" + runtime.GOARCH,
				Capabilities: caps,
			})
			if err != nil {
				return fmt.Errorf("註冊子節點失敗: %w", err)
			}

			finalCfg := &agent.Config{
				MasterURL:         tmpCfg.MasterURL,
				NodeID:            resp.NodeID,
				NodeSecret:        resp.NodeSecret,
				Name:              resp.Name,
				DataDir:           dataDir,
				FilesDir:          filesDir,
				RclonePath:        rcloneBin,
				SevenZipPath:      sevenZipBin,
				YtdlpPath:         ytdlpBin,
				ChromePath:        chromeBin,
				MaxConcurrent:     resp.MaxConcurrent,
				HeartbeatSeconds:  5,
				PollSeconds:       3,
				AllowInsecureHTTP: allowInsecureHTTP,
			}
			if err := agent.SaveConfig(cfgPath, finalCfg); err != nil {
				return err
			}
			fmt.Printf("子節點註冊成功！\n  節點 ID: %s\n  名稱: %s\n  設定檔: %s (0600)\n  偵測能力: %v\n",
				resp.NodeID, resp.Name, cfgPath, caps)
			return nil
		},
	}

	cmd.Flags().StringVar(&masterURL, "master", "", "中控伺服器 HTTPS 網址（例如 https://omniarchive.example.com）")
	cmd.Flags().StringVar(&token, "token", "", "中控 Web 產生的一次性註冊權杖（enroll_...）")
	cmd.Flags().StringVar(&name, "name", "", "可選：覆寫節點顯示名稱")
	cmd.Flags().StringVar(&cfgPath, "config", "/opt/tg-agent/agent.yaml", "輸出子節點設定檔路徑")
	cmd.Flags().StringVar(&dataDir, "data-dir", "", "子節點資料與暫存目錄")
	cmd.Flags().StringVar(&filesDir, "files-dir", "", "子節點保留檔案目錄")
	cmd.Flags().BoolVar(&allowInsecureHTTP, "allow-insecure-http", false, "允許透過非加密 HTTP 連線中控（僅限內網通道）")
	_ = cmd.MarkFlagRequired("master")
	_ = cmd.MarkFlagRequired("token")
	return cmd
}

func newAgentRunCmd() *cobra.Command {
	var cfgPath string

	cmd := &cobra.Command{
		Use:   "run",
		Short: "以背景執行器模式啟動子節點 Agent",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := agent.LoadConfig(cfgPath)
			if err != nil {
				return err
			}
			log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
			runner := agent.NewRunner(cfg, log)

			sigCtx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			if err := runner.Run(sigCtx); err != nil {
				return err
			}
			if runner.RestartWanted() {
				// 遠端升級後以非零退出碼結束，交由 systemd Restart=on-failure 立即拉起新版二進位
				os.Exit(42)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&cfgPath, "config", "/opt/tg-agent/agent.yaml", "子節點設定檔路徑（agent.yaml）")
	return cmd
}
