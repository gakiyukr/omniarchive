package upload

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// 限制原始配置檔大小（512 KiB），防止誤貼超大內容造成記憶體或磁碟壓力。
const MaxConfigFileBytes = 512 * 1024

// ErrEncryptedConfig 表示目標 rclone.conf 啟用了 rclone 原生密碼加密，
// 編輯器不應直接解析或覆寫，避免損毀使用者的加密配置。
var ErrEncryptedConfig = errors.New("upload: rclone 配置檔已啟用原生加密（RCLONE_ENCRYPT_V0），無法直接可視化編輯")

// ErrRemoteNotFound 表示指定的 Remote 不存在於配置檔中。
var ErrRemoteNotFound = errors.New("upload: 找不到指定的 Remote")

// ErrRemoteExists 表示同名 Remote 已存在。
var ErrRemoteExists = errors.New("upload: 同名 Remote 已存在")

// remoteNamePattern 遵循 rclone 官方命名限制：
// 首字元不可為 '-' 或空白（防命令列旗標注入與解析歧義），禁止 ':' '[' ']' '/' '\' 等字元。
var remoteNamePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_. -]{0,63}$`)

// configKeyPattern 限制 INI 鍵名為合法識別碼，防止注入異常格式。
var configKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// ValidateRemoteName 校驗 Remote 名稱是否合法。
func ValidateRemoteName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed != name {
		return errors.New("Remote 名稱不可為空或包含前後空白")
	}
	if !remoteNamePattern.MatchString(name) {
		return fmt.Errorf("無效的 Remote 名稱 %q（僅允許英數、底線、連字號、點與中間空格，且不可用 '-' 開頭）", name)
	}
	return nil
}

// ValidateConfigKey 校驗 INI 鍵名是否合法。
func ValidateConfigKey(key string) error {
	if !configKeyPattern.MatchString(key) {
		return fmt.Errorf("無效的配置鍵名 %q（僅允許英數、底線、點與連字號）", key)
	}
	return nil
}

// ValidateConfigValue 校驗 INI 欄位值不可含換行或 NUL 字元（防 INI 注入新鍵或新區段）。
func ValidateConfigValue(key, val string) error {
	if strings.ContainsAny(val, "\r\n\x00") {
		return fmt.Errorf("配置項 %q 的值不可包含換行或控制字元", key)
	}
	return nil
}

// IsSensitiveKey 判斷 rclone 配置鍵是否屬敏感憑證（列表與編輯回傳時一律脫敏）。
func IsSensitiveKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	switch k {
	case "pass", "password", "pass2", "secret_access_key", "access_key_id",
		"client_secret", "token", "refresh_token", "key", "key_pem",
		"service_account_credentials", "bearer_token", "session_token",
		"sas_url", "crypt_password", "crypt_password2", "api_key", "auth_token":
		return true
	}
	for _, sub := range []string{"secret", "password", "token", "passwd", "private_key"} {
		if strings.Contains(k, sub) {
			return true
		}
	}
	return false
}

// IsObscureKey 判斷 rclone 是否要求該鍵以 `rclone obscure` 混淆保存。
func IsObscureKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	switch k {
	case "pass", "password", "pass2", "crypt_password", "crypt_password2":
		return true
	default:
		return false
	}
}

// ConfigField 為單個 Remote 內的鍵值對。
type ConfigField struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// FieldView 為回傳給前端的安全欄位視圖（敏感欄位不回傳明文）。
type FieldView struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	Sensitive bool   `json:"sensitive"`
	Obscure   bool   `json:"obscure"`
	HasValue  bool   `json:"has_value"`
}

// RemoteView 為回傳給前端的單個 Remote 摘要與脫敏欄位集合。
type RemoteView struct {
	Name   string      `json:"name"`
	Type   string      `json:"type"`
	Fields []FieldView `json:"fields"`
}

// iniLine 保留原始檔案中的註解、空行與鍵值行，使修改單一 Remote 時不破壞其餘內容。
type iniLine struct {
	raw   string
	isKV  bool
	key   string
	value string
}

// iniSection 表示一個 `[remote]` 區段。
type iniSection struct {
	name  string
	lines []iniLine
}

// ConfigDocument 表示已解析的 rclone.conf 文件。
type ConfigDocument struct {
	preamble []string
	sections []*iniSection
}

// ParseConfigINI 解析 rclone.conf 純文字 INI 內容。
func ParseConfigINI(raw string) (*ConfigDocument, error) {
	if len(raw) > MaxConfigFileBytes {
		return nil, fmt.Errorf("upload: 配置內容超過上限（最大 %d KiB）", MaxConfigFileBytes/1024)
	}
	if strings.Contains(raw, "RCLONE_ENCRYPT_V0:") {
		return nil, ErrEncryptedConfig
	}
	if strings.ContainsRune(raw, '\x00') {
		return nil, errors.New("upload: 配置內容不可包含 NUL 控制字元")
	}

	doc := &ConfigDocument{}
	seen := make(map[string]bool)
	var cur *iniSection

	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	// 去除末尾因最後一行換行產生的多餘空元素，避免重複累積空行
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	for idx, line := range lines {
		lineNo := idx + 1
		trimmed := strings.TrimSpace(line)

		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			if cur == nil {
				doc.preamble = append(doc.preamble, line)
			} else {
				cur.lines = append(cur.lines, iniLine{raw: line})
			}
			continue
		}

		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			name := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if err := ValidateRemoteName(name); err != nil {
				return nil, fmt.Errorf("第 %d 行：%w", lineNo, err)
			}
			if seen[name] {
				return nil, fmt.Errorf("第 %d 行：重複定義 Remote %q", lineNo, name)
			}
			seen[name] = true
			cur = &iniSection{name: name}
			doc.sections = append(doc.sections, cur)
			continue
		}

		if cur == nil {
			return nil, fmt.Errorf("第 %d 行：在任何 [remote] 區段之前出現非註解內容", lineNo)
		}

		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("第 %d 行：無效的鍵值語法（缺少 '='）", lineNo)
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if err := ValidateConfigKey(key); err != nil {
			return nil, fmt.Errorf("第 %d 行：%w", lineNo, err)
		}
		cur.lines = append(cur.lines, iniLine{
			raw:   line,
			isKV:  true,
			key:   key,
			value: val,
		})
	}
	return doc, nil
}

// ListViews 回傳全部 Remote 的脫敏視圖（敏感欄位僅標記 has_value，不回傳明文）。
func (d *ConfigDocument) ListViews() []RemoteView {
	out := make([]RemoteView, 0, len(d.sections))
	for _, sec := range d.sections {
		out = append(out, sectionToView(sec))
	}
	return out
}

// GetView 查詢單個 Remote 的脫敏視圖。
func (d *ConfigDocument) GetView(name string) (RemoteView, bool) {
	sec := d.findSection(name)
	if sec == nil {
		return RemoteView{}, false
	}
	return sectionToView(sec), true
}

func sectionToView(sec *iniSection) RemoteView {
	view := RemoteView{
		Name:   sec.name,
		Fields: make([]FieldView, 0, len(sec.lines)),
	}
	for _, ln := range sec.lines {
		if !ln.isKV {
			continue
		}
		if ln.key == "type" {
			view.Type = ln.value
			continue
		}
		sens := IsSensitiveKey(ln.key)
		fv := FieldView{
			Key:       ln.key,
			Sensitive: sens,
			Obscure:   IsObscureKey(ln.key),
			HasValue:  ln.value != "",
		}
		if !sens {
			fv.Value = ln.value
		}
		view.Fields = append(view.Fields, fv)
	}
	return view
}

func (d *ConfigDocument) findSection(name string) *iniSection {
	for _, s := range d.sections {
		if s.name == name {
			return s
		}
	}
	return nil
}

// UpsertRemote 新增或更新單個 Remote。
//   - oldName 為空表示新增；非空表示更新既有 Remote（若 name != oldName 則順帶改名）。
//   - keepSecrets 中的鍵若新值為空，將自動沿用既有配置中的原值，避免編輯非敏感欄位時遺失密鑰。
func (d *ConfigDocument) UpsertRemote(oldName, name, remoteType string, fields []ConfigField, keepSecrets map[string]bool) error {
	if err := ValidateRemoteName(name); err != nil {
		return err
	}
	remoteType = strings.TrimSpace(remoteType)
	if err := ValidateConfigKey(remoteType); err != nil {
		return fmt.Errorf("無效的後端類型 %q", remoteType)
	}

	var existing *iniSection
	if oldName != "" {
		existing = d.findSection(oldName)
		if existing == nil {
			return ErrRemoteNotFound
		}
		if name != oldName && d.findSection(name) != nil {
			return ErrRemoteExists
		}
	} else {
		if d.findSection(name) != nil {
			return ErrRemoteExists
		}
	}

	// 讀取既有敏感值以便留空保留
	prevValues := make(map[string]string)
	if existing != nil {
		for _, ln := range existing.lines {
			if ln.isKV {
				prevValues[ln.key] = ln.value
			}
		}
	}

	seenKeys := map[string]bool{"type": true}
	newLines := make([]iniLine, 0, len(fields)+1)
	newLines = append(newLines, iniLine{isKV: true, key: "type", value: remoteType})

	for _, f := range fields {
		key := strings.TrimSpace(f.Key)
		if key == "" || key == "type" {
			continue
		}
		if err := ValidateConfigKey(key); err != nil {
			return err
		}
		if seenKeys[key] {
			return fmt.Errorf("重複的配置項 %q", key)
		}
		seenKeys[key] = true

		val := strings.TrimSpace(f.Value)
		if val == "" && keepSecrets[key] {
			if prev, ok := prevValues[key]; ok && prev != "" {
				val = prev
			}
		}
		if val == "" {
			// 空值欄位直接略過，保持 rclone.conf 乾淨
			continue
		}
		if err := ValidateConfigValue(key, val); err != nil {
			return err
		}
		newLines = append(newLines, iniLine{isKV: true, key: key, value: val})
	}

	if existing != nil {
		existing.name = name
		existing.lines = newLines
	} else {
		d.sections = append(d.sections, &iniSection{
			name:  name,
			lines: newLines,
		})
	}
	return nil
}

// DeleteRemote 刪除指定 Remote；找不到回傳 ErrRemoteNotFound。
func (d *ConfigDocument) DeleteRemote(name string) error {
	for i, s := range d.sections {
		if s.name == name {
			d.sections = append(d.sections[:i], d.sections[i+1:]...)
			return nil
		}
	}
	return ErrRemoteNotFound
}

// Render 將配置序列化回標準 rclone.conf INI 純文字（LF 換行）。
func (d *ConfigDocument) Render() string {
	var b strings.Builder
	for _, line := range d.preamble {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if len(d.preamble) > 0 && len(d.sections) > 0 && strings.TrimSpace(d.preamble[len(d.preamble)-1]) != "" {
		b.WriteByte('\n')
	}
	for i, sec := range d.sections {
		if i > 0 {
			// 確保區段間至少有一個空行以維持可讀性
			prev := d.sections[i-1]
			needBlank := true
			if len(prev.lines) > 0 && !prev.lines[len(prev.lines)-1].isKV && strings.TrimSpace(prev.lines[len(prev.lines)-1].raw) == "" {
				needBlank = false
			}
			if needBlank {
				b.WriteByte('\n')
			}
		}
		b.WriteByte('[')
		b.WriteString(sec.name)
		b.WriteString("]\n")
		for _, ln := range sec.lines {
			if ln.isKV {
				b.WriteString(ln.key)
				b.WriteString(" = ")
				b.WriteString(ln.value)
				b.WriteByte('\n')
			} else {
				b.WriteString(ln.raw)
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

// RemoteNameOf 從 rclone 目標字串（例如 "pikpak:archive/foo" 或 "R2:"）取出純 Remote 名稱。
func RemoteNameOf(spec string) string {
	s := strings.TrimSpace(spec)
	if s == "" {
		return ""
	}
	if idx := strings.IndexByte(s, ':'); idx >= 0 {
		return strings.TrimSpace(s[:idx])
	}
	return s
}

// ExtractSectionsINI 僅擷取指定 Remote（以及其可能透過 remote/upstreams 引用的上游 Remote）
// 的最小 INI 片段，專供中控下發單一任務執行工單給子節點，避免整份 rclone.conf 外洩。
func (d *ConfigDocument) ExtractSectionsINI(names ...string) string {
	if d == nil || len(names) == 0 {
		return ""
	}
	byName := make(map[string]*iniSection, len(d.sections))
	for _, sec := range d.sections {
		byName[sec.name] = sec
	}

	included := make(map[string]bool)
	queue := make([]string, 0, len(names))
	for _, raw := range names {
		n := RemoteNameOf(raw)
		if n != "" && !included[n] {
			if _, ok := byName[n]; ok {
				included[n] = true
				queue = append(queue, n)
			}
		}
	}

	// 遞歸納入包裝型 Remote（crypt / alias / compress / union / chunker）所引用的上游 Remote。
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		sec := byName[cur]
		if sec == nil {
			continue
		}
		for _, ln := range sec.lines {
			if !ln.isKV {
				continue
			}
			k := strings.ToLower(strings.TrimSpace(ln.key))
			if k != "remote" && k != "upstreams" && k != "remotes" {
				continue
			}
			for _, part := range splitUpstreamTokens(ln.value) {
				// 支援 combine 的 alias=remote:path 語法與引號包裹之含空格 Remote 名稱
				tok := strings.Trim(part, `"'`)
				if eq := strings.IndexByte(tok, '='); eq > 0 {
					colon := strings.IndexByte(tok, ':')
					if colon < 0 || eq < colon {
						tok = strings.TrimSpace(tok[eq+1:])
					}
				}
				if !strings.Contains(tok, ":") {
					continue
				}
				up := RemoteNameOf(tok)
				if up != "" && !included[up] {
					if _, ok := byName[up]; ok {
						included[up] = true
						queue = append(queue, up)
					}
				}
			}
		}
	}

	if len(included) == 0 {
		return ""
	}
	sub := &ConfigDocument{}
	for _, sec := range d.sections {
		if included[sec.name] {
			sub.sections = append(sub.sections, sec)
		}
	}
	return sub.Render()
}

// splitUpstreamTokens 切分 rclone remote/upstreams 欄位，保留雙引號或單引號內含空白的 Remote 名稱。
func splitUpstreamTokens(raw string) []string {
	var (
		out   []string
		cur   strings.Builder
		quote byte
	)
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				cur.WriteByte(ch)
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			flush()
			continue
		}
		cur.WriteByte(ch)
	}
	flush()
	return out
}

// LoadConfigFile 讀取指定路徑的 rclone.conf；檔案不存在時回傳空文字與 exists=false。
func LoadConfigFile(path string) (raw string, exists bool, err error) {
	if strings.TrimSpace(path) == "" {
		return "", false, errors.New("upload: rclone 配置檔路徑不可為空")
	}
	st, statErr := os.Stat(path)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("upload: 檢查 rclone 配置檔失敗: %w", statErr)
	}
	if st.IsDir() {
		return "", false, fmt.Errorf("upload: 配置路徑 %q 為目錄而非檔案", path)
	}
	if st.Size() > MaxConfigFileBytes {
		return "", true, fmt.Errorf("upload: rclone 配置檔大小 %d 超過上限 %d", st.Size(), MaxConfigFileBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", true, fmt.Errorf("upload: 讀取 rclone 配置檔失敗: %w", err)
	}
	return string(data), true, nil
}

// SaveConfigFile 以 0600 權限原子寫入 rclone.conf，並在覆蓋既有檔案前寫出 `.bak` 備份。
func SaveConfigFile(path, content string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("upload: rclone 配置檔路徑不可為空")
	}
	if _, err := ParseConfigINI(content); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("upload: 建立 rclone 配置目錄失敗: %w", err)
	}

	// 若原檔案存在，先保存一份備份供緊急還原。
	// 備份含完整憑證：即使舊 .bak 曾由舊版或手工建立為寬鬆權限，也必須在此收緊到 0600，
	// 否則「已刪除的 remote」其 secret 仍可被同機其他使用者讀取。
	if orig, err := os.ReadFile(path); err == nil {
		bakPath := path + ".bak"
		if f, ferr := os.OpenFile(bakPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); ferr == nil {
			_, werr := f.Write(orig)
			cerr := f.Close()
			if werr == nil && cerr == nil {
				_ = os.Chmod(bakPath, 0o600)
			}
		}
	}

	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := fmt.Sprintf("%s.tmp.%s", path, hex.EncodeToString(rnd[:]))

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("upload: 建立臨時配置檔失敗: %w", err)
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("upload: 寫入臨時配置檔失敗: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("upload: 同步臨時配置檔失敗: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("upload: 關閉臨時配置檔失敗: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("upload: 替換 rclone 配置檔失敗: %w", err)
	}
	_ = os.Chmod(path, 0o600)
	return nil
}
