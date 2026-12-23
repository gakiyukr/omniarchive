package cli

import (
	"reflect"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/telegram"
)

func TestLinkCommandRegisteredAndFlags(t *testing.T) {
	root := NewRootCmd()
	linkCmd, _, err := root.Find([]string{"link"})
	if err != nil || linkCmd == nil || linkCmd.Name() != "link" {
		t.Fatalf("應註冊 link 子命令 (err=%v)", err)
	}

	infoCmd, _, err := root.Find([]string{"link", "info"})
	if err != nil || infoCmd == nil || infoCmd.Name() != "info" {
		t.Fatalf("應註冊 link info 子命令 (err=%v)", err)
	}
	if f := infoCmd.Flags().Lookup("inspect-forward"); f == nil || f.DefValue != "false" {
		t.Errorf("link info --inspect-forward 旗標異常：%v", f)
	}
	if f := infoCmd.Flags().Lookup("media-types"); f == nil || f.DefValue != "photo,video,animation" {
		t.Errorf("link info --media-types 預設異常：%v", f)
	}

	getCmd, _, err := root.Find([]string{"link", "get"})
	if err != nil || getCmd == nil || getCmd.Name() != "get" {
		t.Fatalf("應註冊 link get 子命令 (err=%v)", err)
	}
	if f := getCmd.Flags().Lookup("album"); f == nil || f.DefValue != "true" {
		t.Errorf("link get --album 預設應為 true：%v", f)
	}
	if f := getCmd.Flags().Lookup("media-types"); f == nil || f.DefValue != "photo,video,animation" {
		t.Errorf("link get --media-types 預設異常：%v", f)
	}
	for _, name := range []string{"comments", "comments-only", "original", "extract", "password-ids", "folder", "remote", "keep-local", "no-run"} {
		if getCmd.Flags().Lookup(name) == nil {
			t.Errorf("link get 缺少 --%s 旗標", name)
		}
	}
}

func TestDefaultFolderFromLinkTarget(t *testing.T) {
	cases := []struct {
		link string
		want string
	}{
		{"https://t.me/example_channel/8123", "example_channel-8123"},
		{"https://t.me/c/1988001/456", "chat-1988001-456"},
		{"https://t.me/example_channel/8123?comment=999", "example_channel-8123-評論"},
		{"https://t.me/c/1988001/12/456", "chat-1988001-456"},
	}
	for _, tc := range cases {
		target, err := telegram.ParseTMeLink(tc.link)
		if err != nil {
			t.Fatalf("ParseTMeLink(%q) 失敗: %v", tc.link, err)
		}
		if got := defaultFolderFromLinkTarget(target); got != tc.want {
			t.Errorf("link=%q -> %q，預期 %q", tc.link, got, tc.want)
		}
	}
}

func TestSelectAlbumIDs(t *testing.T) {
	if got := selectAlbumIDs(10, []int64{9, 10, 11}, true); !reflect.DeepEqual(got, []int64{9, 10, 11}) {
		t.Errorf("wholeAlbum=true 得 %v，預期 [9 10 11]", got)
	}
	if got := selectAlbumIDs(10, []int64{9, 10, 11}, false); !reflect.DeepEqual(got, []int64{10}) {
		t.Errorf("wholeAlbum=false 得 %v，預期 [10]", got)
	}
	if got := selectAlbumIDs(10, nil, true); !reflect.DeepEqual(got, []int64{10}) {
		t.Errorf("非相冊得 %v，預期 [10]", got)
	}
}

func TestParsePasswordIDs(t *testing.T) {
	got, err := parsePasswordIDs("1, 3,5")
	if err != nil || !reflect.DeepEqual(got, []int64{1, 3, 5}) {
		t.Fatalf("parsePasswordIDs 失敗: got=%v err=%v", got, err)
	}
	if _, err := parsePasswordIDs("1,abc"); err == nil {
		t.Error("非數字密碼 ID 應報錯")
	}
	if _, err := parsePasswordIDs("0"); err == nil {
		t.Error("0 不應為合法密碼 ID")
	}
}

func TestLinkGetConflictingFlagsRejected(t *testing.T) {
	root := NewRootCmd()
	root.SetArgs([]string{"link", "get", "https://t.me/foo/1", "--extract", "--comments"})
	if err := root.Execute(); err == nil {
		t.Error("--extract 與 --comments 同時啟用應被拒絕")
	}

	root = NewRootCmd()
	root.SetArgs([]string{"link", "get", "https://t.me/foo/1", "--comments", "--comments-only"})
	if err := root.Execute(); err == nil {
		t.Error("--comments 與 --comments-only 同時啟用應被拒絕")
	}
}
