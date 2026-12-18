package server

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 未知任務類型必須在建立前拒絕，否則會被當成 media_download 靜默執行。
func TestTaskCreateRejectsUnknownType(t *testing.T) {
	s := newSettingsTestServer(t)
	body := `{"type":"bogus_type","peer_ref":"channel:123","message_ids":[1],"config":{}}`
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	s.handleTaskCreate(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("未知類型應回 400，得 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "無效任務類型") {
		t.Errorf("錯誤訊息應說明類型無效，得 %s", rec.Body.String())
	}
}

// 自動上傳但未指定資料夾名時，必須在建立任務前拒絕；否則檔案會平鋪到
// 目標根目錄，不同任務的同名檔案（如「1 (1).mp4」）還會互相覆蓋。
// 下載後自動上傳的任務預設保留本機檔案；清理必須由使用者在「本地檔案」頁確認。
func TestTaskCreateKeepsLocalByDefault(t *testing.T) {
	s := newSettingsTestServer(t)
	// svc.Create 會從 messages 表複製訊息，先 seed 掃描結果。
	for _, mid := range []int{1, 2} {
		if _, err := s.db.ExecContext(context.Background(),
			`INSERT INTO messages (peer_type, peer_id, message_id, date, media_type,
			 file_name, file_size, mime_type, media_key, created_at)
			 VALUES ('channel', 123, ?, 1700000000, 'video', 'a.mp4', 100,
			 'video/mp4', ?, 1700000000)`, mid, fmt.Sprintf("doc:%d", mid),
		); err != nil {
			t.Fatal(err)
		}
	}
	// Config.KeepLocal 有 omitempty：false 不會出現在序列化結果中。
	cases := []struct {
		name, msgIDs, extra, want string
		wantAbsent                bool
	}{
		{"default", "1", "", `"keep_local":true`, false},
		{"explicit opt-out", "2", `,"keep_local":false`, `"keep_local":true`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"type":"media_download","peer_ref":"channel:123","message_ids":[` +
				tc.msgIDs +
				`],"config":{"target_remote":"cloud:archive/media","auto_upload":true,"dest_name":"資料夾A"` +
				tc.extra + `}}`
			req := httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewBufferString(body))
			rec := httptest.NewRecorder()
			s.handleTaskCreate(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("狀態 %d，預期 200：%s", rec.Code, rec.Body.String())
			}
			var cfg string
			if err := s.db.QueryRow("SELECT config FROM tasks ORDER BY id DESC LIMIT 1").Scan(&cfg); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(cfg, tc.want); got == tc.wantAbsent {
				if tc.wantAbsent {
					t.Errorf("明確 keep_local:false 時 config 不應含 %s，得 %s", tc.want, cfg)
				} else {
					t.Errorf("config 應含 %s，得 %s", tc.want, cfg)
				}
			}
			if !strings.Contains(cfg, `"dest_name":"資料夾A"`) {
				t.Errorf("config 應保留資料夾名，得 %s", cfg)
			}
		})
	}
}

func TestTaskCreateRejectsAutoUploadWithoutFolder(t *testing.T) {
	s := newSettingsTestServer(t)

	cases := []struct {
		name, body string
		wantCode   int
		wantReject bool
	}{
		{
			name:       "explicit auto upload without dest_name",
			body:       `{"type":"media_download","peer_ref":"channel:1","message_ids":[1],"config":{"target_remote":"cloud:archive/media","auto_upload":true}}`,
			wantCode:   http.StatusBadRequest,
			wantReject: true,
		},
		{
			name:       "default target implies auto upload without dest_name",
			body:       `{"type":"media_download","peer_ref":"channel:1","message_ids":[1],"config":{}}`,
			wantCode:   http.StatusBadRequest,
			wantReject: true,
		},
	}
	putSettings(t, s, map[string]any{
		settingDefaultRemote:     "cloud",
		settingDefaultRemotePath: "archive/media",
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewBufferString(tc.body))
			rec := httptest.NewRecorder()
			s.handleTaskCreate(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("狀態 %d，預期 %d：%s", rec.Code, tc.wantCode, rec.Body.String())
			}
			if tc.wantReject && !strings.Contains(rec.Body.String(), "保存資料夾名") {
				t.Errorf("錯誤訊息應提示填寫資料夾名，得 %s", rec.Body.String())
			}
		})
	}
}

// seedTaskMessages 為任務建立測試預置消息（channel 型、video）。
func seedTaskMessages(t *testing.T, s *Server, peerID int64, msgIDs []int64) {
	t.Helper()
	for _, mid := range msgIDs {
		if _, err := s.db.ExecContext(context.Background(),
			`INSERT INTO messages (peer_type, peer_id, message_id, date, media_type,
			 file_name, file_size, mime_type, media_key, created_at)
			 VALUES ('channel', ?, ?, 1700000000, 'video', 'a.mp4', 100,
			 'video/mp4', ?, 1700000000)`, peerID, mid, fmt.Sprintf("doc:%d", mid),
		); err != nil {
			t.Fatal(err)
		}
	}
}

// groups 混合 peer 建單一任務：「訊息 + 評論區」一次提交，items 各自落
// 自己的 peer_type/peer_id（Worker 依 item 的 peer 取媒體）。
func TestTaskCreateGroupsMixedPeers(t *testing.T) {
	s := newSettingsTestServer(t)
	seedTaskMessages(t, s, 123, []int64{1})
	seedTaskMessages(t, s, 456, []int64{10, 11})

	body := `{"type":"media_download","peer_ref":"channel:123","groups":[
		{"peer_ref":"channel:123","message_ids":[1]},
		{"peer_ref":"channel:456","message_ids":[10,11]}],
		"config":{"dest_name":"資料夾A"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	s.handleTaskCreate(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("狀態 %d，預期 200：%s", rec.Code, rec.Body.String())
	}

	var taskID int64
	if err := s.db.QueryRow("SELECT id FROM tasks ORDER BY id DESC LIMIT 1").Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	type peerMsg struct {
		peerID, msgID int64
	}
	var got []peerMsg
	rset, err := s.db.Query(
		"SELECT peer_id, message_id FROM task_items WHERE task_id = ? ORDER BY peer_id, message_id", taskID)
	if err != nil {
		t.Fatal(err)
	}
	defer rset.Close()
	for rset.Next() {
		var pm peerMsg
		if err := rset.Scan(&pm.peerID, &pm.msgID); err != nil {
			t.Fatal(err)
		}
		got = append(got, pm)
	}
	want := []peerMsg{{123, 1}, {456, 10}, {456, 11}}
	if len(got) != len(want) {
		t.Fatalf("items 數 %d，預期 %d（%v）", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("items[%d] = %v，預期 %v", i, got[i], want[i])
		}
	}
}

// 明確 auto_upload:false 表示不上傳：即使 settings 有預設目標，
// 也不得隱含啟用自動上傳或殘留 target_remote。
func TestTaskCreateExplicitNoUploadIgnoresDefaultTarget(t *testing.T) {
	s := newSettingsTestServer(t)
	seedTaskMessages(t, s, 123, []int64{1})
	putSettings(t, s, map[string]any{
		settingDefaultRemote:     "cloud",
		settingDefaultRemotePath: "archive/media",
	})

	body := `{"type":"media_download","peer_ref":"channel:123","message_ids":[1],
		"config":{"auto_upload":false,"dest_name":"資料夾B"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	s.handleTaskCreate(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("狀態 %d，預期 200：%s", rec.Code, rec.Body.String())
	}

	var cfg string
	if err := s.db.QueryRow("SELECT config FROM tasks ORDER BY id DESC LIMIT 1").Scan(&cfg); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cfg, "target_remote") {
		t.Errorf("明確不上傳時 config 不應含 target_remote，得 %s", cfg)
	}
	if !strings.Contains(cfg, `"dest_name":"資料夾B"`) {
		t.Errorf("config 應保留資料夾名，得 %s", cfg)
	}
}
