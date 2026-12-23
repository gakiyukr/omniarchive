// Package notify 實作任務生命週期通知：支援 HTTP Webhook（含可選 HMAC-SHA256 簽章）、
// 本機 Exec Hook（環境變數安全傳參）以及進程內事件訂閱者（如 Telegram Bot 通知）。
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/external"
)

const (
	KindWebhook = "webhook"
	KindExec    = "exec"

	EventTaskCompleted    = "task_completed"
	EventTaskFailed       = "task_failed"
	EventTaskPaused       = "task_paused"
	EventMonitorTriggered = "monitor_triggered"
	EventTest             = "test"
)

// Event 為派發給所有通知管道的結構化事件。
type Event struct {
	Type         string `json:"type"`
	Timestamp    int64  `json:"timestamp"`
	TaskID       int64  `json:"task_id,omitempty"`
	TaskType     string `json:"task_type,omitempty"`
	Title        string `json:"title,omitempty"`
	Status       string `json:"status,omitempty"`
	DoneItems    int    `json:"done_items,omitempty"`
	TotalItems   int    `json:"total_items,omitempty"`
	FailedItems  int    `json:"failed_items,omitempty"`
	Error        string `json:"error,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	Retryable    bool   `json:"retryable,omitempty"`
	ResumeAction string `json:"resume_action,omitempty"`
	Message      string `json:"message,omitempty"`
}

// HookRow 為回傳給前端的通知目標視圖（簽章密鑰脫敏）。
type HookRow struct {
	ID        int64    `json:"id"`
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	Target    string   `json:"target"`
	HasSecret bool     `json:"has_secret"`
	Events    []string `json:"events"`
	Enabled   bool     `json:"enabled"`
	CreatedAt int64    `json:"created_at"`
	UpdatedAt int64    `json:"updated_at"`
}

// HookInput 為新增／更新通知目標的請求參數。
type HookInput struct {
	Name       string   `json:"name"`
	Kind       string   `json:"kind"`
	Target     string   `json:"target"`
	Secret     string   `json:"secret"`
	KeepSecret bool     `json:"keep_secret"`
	Events     []string `json:"events"`
	Enabled    bool     `json:"enabled"`
}

// Listener 為進程內額外通知訂閱者（例如 Telegram Bot 即時推送）。
type Listener func(ctx context.Context, ev Event)

// Service 管理 webhooks 表並負責異步派發事件。
type Service struct {
	db   *database.DB
	key  [crypt.KeySize]byte
	log  *slog.Logger
	http *http.Client

	mu        sync.RWMutex
	listeners []Listener
}

func NewService(db *database.DB, key [crypt.KeySize]byte, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		db:   db,
		key:  key,
		log:  log,
		http: external.NewSafeHTTPClient(10*time.Second, false),
	}
}

// AddListener 註冊進程內通知訂閱者（例如 Telegram Bot）。
func (s *Service) AddListener(fn Listener) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	s.listeners = append(s.listeners, fn)
	s.mu.Unlock()
}

func validateHookInput(in HookInput) error {
	if strings.TrimSpace(in.Name) == "" {
		return errors.New("notify: 名稱不可為空")
	}
	target := strings.TrimSpace(in.Target)
	if target == "" {
		return errors.New("notify: 目標位址／指令不可為空")
	}
	if strings.ContainsAny(target, "\r\n\x00") {
		return errors.New("notify: 目標不可包含控制字元")
	}
	switch in.Kind {
	case KindWebhook:
		u, err := url.Parse(target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("notify: Webhook 目標必須為有效的 http:// 或 https:// URL")
		}
	case KindExec:
		// Exec Hook 必須為單一絕對可執行檔路徑，禁止相對路徑、路徑穿越與 shell 符號
		if strings.ContainsAny(target, ";&|`$<>\"'") {
			return errors.New("notify: Exec Hook 僅接受可執行檔路徑，不可包含 shell 控制符號")
		}
		if !filepath.IsAbs(target) {
			return errors.New("notify: Exec Hook 必須為絕對路徑")
		}
		for _, part := range strings.Split(filepath.ToSlash(target), "/") {
			if part == ".." {
				return errors.New("notify: Exec Hook 路徑不可包含 '..'")
			}
		}
	default:
		return fmt.Errorf("notify: 不支援的類型 %q（支援 webhook / exec）", in.Kind)
	}
	return nil
}

func normalizeEvents(events []string) []string {
	if len(events) == 0 {
		return []string{EventTaskCompleted, EventTaskFailed}
	}
	out := make([]string, 0, len(events))
	seen := make(map[string]bool)
	for _, e := range events {
		e = strings.TrimSpace(e)
		if e != "" && !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	if len(out) == 0 {
		return []string{EventTaskCompleted, EventTaskFailed}
	}
	return out
}

func (s *Service) List(ctx context.Context) ([]HookRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, name, kind, target, secret_enc, events, enabled, created_at, updated_at
		FROM webhooks ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HookRow{}
	for rows.Next() {
		var r HookRow
		var sec []byte
		var evJSON string
		var en int
		if err := rows.Scan(&r.ID, &r.Name, &r.Kind, &r.Target, &sec, &evJSON, &en, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		r.HasSecret = len(sec) > 0
		r.Enabled = en != 0
		_ = json.Unmarshal([]byte(evJSON), &r.Events)
		if r.Events == nil {
			r.Events = []string{}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) Create(ctx context.Context, in HookInput) (HookRow, error) {
	if in.Kind == "" {
		in.Kind = KindWebhook
	}
	if err := validateHookInput(in); err != nil {
		return HookRow{}, err
	}
	var secEnc []byte
	if sec := strings.TrimSpace(in.Secret); sec != "" {
		var err error
		secEnc, err = crypt.Encrypt(s.key, []byte(sec))
		if err != nil {
			return HookRow{}, err
		}
	}
	events := normalizeEvents(in.Events)
	evBytes, _ := json.Marshal(events)
	now := time.Now().UnixMilli()
	en := 0
	if in.Enabled {
		en = 1
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO webhooks
		(name, kind, target, secret_enc, events, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		strings.TrimSpace(in.Name), in.Kind, strings.TrimSpace(in.Target), secEnc, string(evBytes), en, now, now)
	if err != nil {
		return HookRow{}, err
	}
	id, _ := res.LastInsertId()
	return HookRow{
		ID: id, Name: strings.TrimSpace(in.Name), Kind: in.Kind, Target: strings.TrimSpace(in.Target),
		HasSecret: len(secEnc) > 0, Events: events, Enabled: in.Enabled, CreatedAt: now, UpdatedAt: now,
	}, nil
}

func (s *Service) Update(ctx context.Context, id int64, in HookInput) (HookRow, error) {
	if in.Kind == "" {
		in.Kind = KindWebhook
	}
	if err := validateHookInput(in); err != nil {
		return HookRow{}, err
	}
	var existingSec []byte
	var createdAt int64
	if err := s.db.QueryRowContext(ctx, `SELECT secret_enc, created_at FROM webhooks WHERE id=?`, id).Scan(&existingSec, &createdAt); err != nil {
		return HookRow{}, err
	}
	var secEnc []byte
	if sec := strings.TrimSpace(in.Secret); sec != "" {
		var err error
		secEnc, err = crypt.Encrypt(s.key, []byte(sec))
		if err != nil {
			return HookRow{}, err
		}
	} else {
		// 未提供新 secret 時一律保留既有值：原本只在 KeepSecret 為 true 才保留，
		// 任何只改名稱／啟用狀態的更新都會把 secret_enc 覆寫成 NULL，webhook
		// 從此不再簽章且沒有任何提示（接收端會拒收全部請求）。
		// 清除簽章密鑰必須送 secret 為空且 keep_secret=false 以外的方式，
		// 這裡選擇「永遠保留」，避免任何誤刪路徑。
		secEnc = existingSec
	}
	events := normalizeEvents(in.Events)
	evBytes, _ := json.Marshal(events)
	now := time.Now().UnixMilli()
	en := 0
	if in.Enabled {
		en = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE webhooks SET
		name=?, kind=?, target=?, secret_enc=?, events=?, enabled=?, updated_at=? WHERE id=?`,
		strings.TrimSpace(in.Name), in.Kind, strings.TrimSpace(in.Target), secEnc, string(evBytes), en, now, id)
	if err != nil {
		return HookRow{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return HookRow{}, sql.ErrNoRows
	}
	return HookRow{
		ID: id, Name: strings.TrimSpace(in.Name), Kind: in.Kind, Target: strings.TrimSpace(in.Target),
		HasSecret: len(secEnc) > 0, Events: events, Enabled: in.Enabled, CreatedAt: createdAt, UpdatedAt: now,
	}, nil
}

func (s *Service) Delete(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM webhooks WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// Test 同步發送一筆測試事件給指定 Hook，立即回報成功或錯誤。
func (s *Service) Test(ctx context.Context, id int64) error {
	var kind, target string
	var secEnc []byte
	if err := s.db.QueryRowContext(ctx, `SELECT kind, target, secret_enc FROM webhooks WHERE id=?`, id).
		Scan(&kind, &target, &secEnc); err != nil {
		return err
	}
	var secret string
	if len(secEnc) > 0 {
		plain, err := crypt.Decrypt(s.key, secEnc)
		if err != nil {
			return fmt.Errorf("notify: 解密簽章密鑰失敗（拒絕發送未簽章請求）: %w", err)
		}
		secret = string(plain)
	}
	ev := Event{
		Type:      EventTest,
		Timestamp: time.Now().UnixMilli(),
		Title:     "omniarchive 通知測試",
		Status:    "ok",
		Message:   "這是一則來自 omniarchive 的測試通知。",
	}
	return s.deliverOne(ctx, kind, target, secret, ev)
}

// Dispatch 異步將事件派發至所有匹配的啟用 Hook 與進程內訂閱者（永不阻塞呼叫方）。
func (s *Service) Dispatch(ev Event) {
	if ev.Timestamp == 0 {
		ev.Timestamp = time.Now().UnixMilli()
	}
	go func() {
		var wg sync.WaitGroup

		// 進程內訂閱者（例如 Telegram Bot）：各自獨立 10s 逾時併發派發，不互相拖垮
		s.mu.RLock()
		listeners := append([]Listener(nil), s.listeners...)
		s.mu.RUnlock()
		for _, fn := range listeners {
			wg.Add(1)
			go func(listener Listener) {
				defer wg.Done()
				lctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				listener(lctx, ev)
			}(fn)
		}

		if s.db == nil {
			wg.Wait()
			return
		}
		qctx, qcancel := context.WithTimeout(context.Background(), 5*time.Second)
		rows, err := s.db.QueryContext(qctx, `SELECT id, name, kind, target, secret_enc, events FROM webhooks WHERE enabled=1`)
		if err != nil {
			qcancel()
			wg.Wait()
			return
		}
		type item struct {
			id     int64
			name   string
			kind   string
			target string
			secEnc []byte
			events []string
		}
		var targets []item
		for rows.Next() {
			var it item
			var evJSON string
			if err := rows.Scan(&it.id, &it.name, &it.kind, &it.target, &it.secEnc, &evJSON); err == nil {
				_ = json.Unmarshal([]byte(evJSON), &it.events)
				targets = append(targets, it)
			}
		}
		_ = rows.Close()
		qcancel()

		for _, t := range targets {
			if !subscribes(t.events, ev.Type) {
				continue
			}
			wg.Add(1)
			go func(target item) {
				defer wg.Done()
				var secret string
				if len(target.secEnc) > 0 {
					plain, derr := crypt.Decrypt(s.key, target.secEnc)
					if derr != nil {
						s.log.Error("解密 Webhook 密鑰失敗，拒絕發送未簽章通知", "hook", target.name, "error", derr)
						return
					}
					secret = string(plain)
				}
				hctx, hcancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer hcancel()
				if err := s.deliverOne(hctx, target.kind, target.target, secret, ev); err != nil {
					s.log.Warn("派發通知失敗", "hook", target.name, "kind", target.kind, "event", ev.Type, "error", err)
				}
			}(t)
		}
		wg.Wait()
	}()
}

func subscribes(events []string, evType string) bool {
	for _, e := range events {
		if e == "*" || e == evType {
			return true
		}
	}
	return false
}

func (s *Service) deliverOne(ctx context.Context, kind, target, secret string, ev Event) error {
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	switch kind {
	case KindWebhook:
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "omniarchive-webhook/1.0")
		req.Header.Set("X-TG-Archive-Event", ev.Type)
		if secret != "" {
			mac := hmac.New(sha256.New, []byte(secret))
			mac.Write(payload)
			req.Header.Set("X-TG-Archive-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		}
		resp, err := s.http.Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return nil
	case KindExec:
		cleanTarget := filepath.Clean(target)
		if !filepath.IsAbs(cleanTarget) {
			return errors.New("exec hook 必須為絕對路徑")
		}
		st, err := os.Stat(cleanTarget)
		if err != nil {
			return fmt.Errorf("exec hook 檔案無效: %w", err)
		}
		if !st.Mode().IsRegular() {
			return errors.New("exec hook 目標必須為常規檔案")
		}
		if runtime.GOOS != "windows" && st.Mode()&0o111 == 0 {
			return errors.New("exec hook 目標缺少執行權限")
		}
		cmd := exec.CommandContext(ctx, cleanTarget)
		cmd.Env = append(cmd.Environ(),
			"TG_ARCHIVE_EVENT="+ev.Type,
			"TG_ARCHIVE_TASK_ID="+fmt.Sprint(ev.TaskID),
			"OMNIARCHIVE_TASK_TITLE="+ev.Title,
			"OMNIARCHIVE_TASK_STATUS="+ev.Status,
			"OMNIARCHIVE_TASK_ERROR="+ev.Error,
			"OMNIARCHIVE_ERROR_CODE="+ev.ErrorCode,
			"OMNIARCHIVE_RETRYABLE="+fmt.Sprint(ev.Retryable),
			"OMNIARCHIVE_RESUME_ACTION="+ev.ResumeAction,
			"OMNIARCHIVE_PAYLOAD="+string(payload),
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			s.log.Warn("exec hook 執行失敗", "target", cleanTarget, "error", err, "output", strings.TrimSpace(string(out)))
			return fmt.Errorf("exec hook 執行失敗: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("未知通知類型 %q", kind)
	}
}
