package cli

import "testing"

// 清理命令必須內建「預設預覽、顯式 --confirm 才刪除」的安全開關。
func TestFilesCleanupConfirmFlag(t *testing.T) {
	cmd := newFilesCleanupCmd(&globalFlags{})
	flag := cmd.Flags().Lookup("confirm")
	if flag == nil {
		t.Fatal("files cleanup 應註冊 --confirm 旗標")
	}
	if flag.DefValue != "false" {
		t.Errorf("--confirm 預設必須為 false，得 %q", flag.DefValue)
	}
	if cmd.Flags().Lookup("folder") == nil {
		t.Error("files cleanup 應註冊 --folder 旗標")
	}
}

func TestFilesListFolderFlag(t *testing.T) {
	cmd := newFilesListCmd(&globalFlags{})
	if cmd.Flags().Lookup("folder") == nil {
		t.Error("files list 應註冊 --folder 旗標")
	}
}
