// Package plugins 實作基於純 Go（goja，零 CGO）的 JavaScript 解析器插件引擎，
// 相容 SaveAny-Bot ABI v1：`registerParser({ metadata, canHandle(url), parse(url) })`。
// 內建 15 秒執行逾時中斷與 SSRF 防護 HTTP 客戶端（ghttp）。
package plugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/dop251/goja"

	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/external"
)

const SupportedAPIVersion = "1"

// PluginRow 為持久化於 parser_plugins 表的 JS 解析器插件。
type PluginRow struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
	Author      string `json:"author"`
	Enabled     bool   `json:"enabled"`
	Script      string `json:"script"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

// Metadata 為 JS 腳本透過 registerParser 宣告的元資料。
type Metadata struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	APIVersion  string `json:"apiVersion"`
	Description string `json:"description"`
	Author      string `json:"author"`
}

// Resource 為解析出的單個可下載媒體資源。
type Resource struct {
	URL      string            `json:"url"`
	FileName string            `json:"filename"`
	MimeType string            `json:"mime_type,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
}

// ParseResult 為插件 parse(url) 回傳的標準化結構。
type ParseResult struct {
	Plugin    string     `json:"plugin"`
	Site      string     `json:"site"`
	URL       string     `json:"url"`
	Title     string     `json:"title"`
	Resources []Resource `json:"resources"`
}

// Engine 負責在隔離的 goja VM 沙盒中驗證與執行 JS 插件。
type Engine struct {
	Log           *slog.Logger
	HTTPClient    *http.Client
	Timeout       time.Duration
	AllowPrivate  bool // 測試環境允許存取 httptest.Server
	ProxyProvider func(ctx context.Context) string
	// disableSandbox 僅供測試關閉子進程隔離（測試執行檔不是可重入的 CLI）。
	disableSandbox bool
}

func (e *Engine) timeout() time.Duration {
	if e.Timeout > 0 {
		return e.Timeout
	}
	return 15 * time.Second
}

type proxyOverrideKey struct{}

// WithProxyOverride 於單次插件解析請求中明確覆寫代理位址（空字串代表本次強制直連）。
func WithProxyOverride(ctx context.Context, proxyURL string) context.Context {
	return context.WithValue(ctx, proxyOverrideKey{}, strings.TrimSpace(proxyURL))
}

func (e *Engine) httpClient(ctx context.Context) *http.Client {
	if e.HTTPClient != nil {
		return e.HTTPClient
	}
	if ov, ok := ctx.Value(proxyOverrideKey{}).(string); ok {
		if ov != "" {
			if c, err := external.NewSafeHTTPClientWithProxy(e.timeout(), e.AllowPrivate, ov, false, true); err == nil {
				return c
			}
		}
		// 明確要求直連（ov == ""）時強制不走代理
		if c, err := external.NewSafeHTTPClientWithProxy(e.timeout(), e.AllowPrivate, "", true, true); err == nil {
			return c
		}
	}
	if e.ProxyProvider != nil {
		if proxyURL := strings.TrimSpace(e.ProxyProvider(ctx)); proxyURL != "" {
			if c, err := external.NewSafeHTTPClientWithProxy(e.timeout(), e.AllowPrivate, proxyURL, false, true); err == nil {
				return c
			}
		}
	}
	return external.NewSafeHTTPClient(e.timeout(), e.AllowPrivate)
}

type loadedPlugin struct {
	vm        *goja.Runtime
	meta      Metadata
	canHandle goja.Callable
	parseFn   goja.Callable
	close     func()
}

func (e *Engine) load(ctx context.Context, script string) (*loadedPlugin, error) {
	if strings.TrimSpace(script) == "" {
		return nil, errors.New("plugins: 腳本內容不可為空")
	}
	// goja 不提供硬性記憶體上限，15 秒逾時也擋不住「瞬間配置數 GB」的腳本。
	// 限制腳本源碼大小與 ghttp 回應上限（8 MiB）之外，再限制單次推導可用的
	// VM 執行時間與物件配置面，降低 OOM 風險；真正的記憶體隔離需子進程，
	// 屬後續增強項。
	if len(script) > maxPluginScriptBytes {
		return nil, fmt.Errorf("plugins: 腳本過大（%d 位元組，上限 %d）", len(script), maxPluginScriptBytes)
	}
	runCtx, cancel := context.WithTimeout(ctx, e.timeout())
	vm := goja.New()
	// 使用 context.AfterFunc 綁定中斷，避免額外 goroutine 永久持有 VM 造成洩漏
	stop := context.AfterFunc(runCtx, func() {
		vm.Interrupt("plugin execution timeout or cancelled")
	})
	cleanup := func() {
		stop()
		cancel()
	}
	ok := false
	defer func() {
		if !ok {
			cleanup()
		}
	}()

	var registered *goja.Object
	_ = vm.Set("registerParser", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			panic(vm.NewTypeError("registerParser requires an object argument"))
		}
		obj := call.Arguments[0].ToObject(vm)
		registered = obj
		return goja.Undefined()
	})

	// console 綁定至 slog
	consoleObj := vm.NewObject()
	logFn := func(level string) func(goja.FunctionCall) goja.Value {
		return func(call goja.FunctionCall) goja.Value {
			if e.Log != nil {
				parts := make([]string, len(call.Arguments))
				for i, a := range call.Arguments {
					parts[i] = a.String()
				}
				e.Log.Info("plugin console", "level", level, "msg", strings.Join(parts, " "))
			}
			return goja.Undefined()
		}
	}
	_ = consoleObj.Set("log", logFn("info"))
	_ = consoleObj.Set("warn", logFn("warn"))
	_ = consoleObj.Set("error", logFn("error"))
	_ = vm.Set("console", consoleObj)

	// ghttp：內建安全 HTTP 客戶端（get / getJSON / head，附 SSRF 防護、302 檢查與 8MiB 回應限制）
	e.installGHTTP(runCtx, vm)

	if _, err := vm.RunString(script); err != nil {
		return nil, fmt.Errorf("plugins: 執行腳本失敗: %w", err)
	}
	if registered == nil {
		return nil, errors.New("plugins: 腳本未呼叫 registerParser(...)")
	}

	metaVal := registered.Get("metadata")
	if metaVal == nil || goja.IsUndefined(metaVal) || goja.IsNull(metaVal) {
		return nil, errors.New("plugins: 缺少 metadata 物件")
	}
	rawMeta, err := json.Marshal(metaVal.Export())
	if err != nil {
		return nil, fmt.Errorf("plugins: metadata 序列化失敗: %w", err)
	}
	var meta Metadata
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		return nil, fmt.Errorf("plugins: metadata 格式錯誤: %w", err)
	}
	if strings.TrimSpace(meta.Name) == "" {
		return nil, errors.New("plugins: metadata.name 不可為空")
	}
	if meta.APIVersion != SupportedAPIVersion {
		return nil, fmt.Errorf("plugins: 不支援的 apiVersion %q（目前僅支援 %q）", meta.APIVersion, SupportedAPIVersion)
	}
	if meta.Version == "" {
		meta.Version = "1.0.0"
	}

	canHandle, hasCan := goja.AssertFunction(registered.Get("canHandle"))
	if !hasCan {
		return nil, errors.New("plugins: 缺少 canHandle(url) 函式")
	}
	parseFn, hasParse := goja.AssertFunction(registered.Get("parse"))
	if !hasParse {
		return nil, errors.New("plugins: 缺少 parse(url) 函式")
	}

	ok = true
	return &loadedPlugin{
		vm:        vm,
		meta:      meta,
		canHandle: canHandle,
		parseFn:   parseFn,
		close:     cleanup,
	}, nil
}

func (e *Engine) installGHTTP(ctx context.Context, vm *goja.Runtime) {
	doHTTP := func(method string, call goja.FunctionCall, decodeJSON bool) goja.Value {
		if len(call.Arguments) == 0 {
			panic(vm.NewTypeError("ghttp requires url"))
		}
		targetURL := strings.TrimSpace(call.Arguments[0].String())
		if !e.AllowPrivate {
			if err := external.CheckSafePublicURL(targetURL); err != nil {
				panic(vm.NewGoError(err))
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		req.Header.Set("User-Agent", "omniarchive-plugin/1.0")
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
			if opts, ok := call.Arguments[1].Export().(map[string]any); ok {
				if hdrs, ok := opts["headers"].(map[string]any); ok {
					for k, v := range hdrs {
						req.Header.Set(k, fmt.Sprint(v))
					}
				}
			}
		}
		resp, err := e.httpClient(ctx).Do(req)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		defer resp.Body.Close()
		bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			panic(vm.NewGoError(err))
		}
		if decodeJSON {
			var parsed any
			if err := json.Unmarshal(bodyBytes, &parsed); err != nil {
				panic(vm.NewGoError(fmt.Errorf("ghttp.getJSON 解析失敗: %w", err)))
			}
			return vm.ToValue(parsed)
		}
		hdrMap := make(map[string]string, len(resp.Header))
		for k := range resp.Header {
			hdrMap[strings.ToLower(k)] = resp.Header.Get(k)
		}
		return vm.ToValue(map[string]any{
			"status":  resp.StatusCode,
			"body":    string(bodyBytes),
			"headers": hdrMap,
		})
	}

	ghttp := vm.NewObject()
	_ = ghttp.Set("get", func(c goja.FunctionCall) goja.Value { return doHTTP(http.MethodGet, c, false) })
	_ = ghttp.Set("getJSON", func(c goja.FunctionCall) goja.Value { return doHTTP(http.MethodGet, c, true) })
	_ = ghttp.Set("head", func(c goja.FunctionCall) goja.Value { return doHTTP(http.MethodHead, c, false) })
	_ = vm.Set("ghttp", ghttp)
}

// ValidateScript 載入並校驗腳本語法與 metadata（不發起外部解析）。
func (e *Engine) ValidateScript(ctx context.Context, script string) (Metadata, error) {
	lp, err := e.load(ctx, script)
	if err != nil {
		return Metadata{}, err
	}
	defer lp.close()
	return lp.meta, nil
}

// Execute 測試並執行單個插件對目標 URL 的匹配與解析。
// Linux 上改以獨立子進程執行（見 executeInSandbox）：goja 沒有記憶體上限，
// 只有在另一個進程裡跑並由核心設限，才能保證失控腳本不會拖垮主控進程。
func (e *Engine) Execute(ctx context.Context, script, targetURL string) (*ParseResult, bool, error) {
	if sandboxSupported() && !e.disableSandbox {
		return e.executeInSandbox(ctx, script, targetURL, e.timeout())
	}
	return e.executeInProcess(ctx, script, targetURL)
}

// ExecuteInProcess 直接在本進程執行插件，僅供沙盒子進程自身使用。
func (e *Engine) ExecuteInProcess(ctx context.Context, script, targetURL string) (*ParseResult, bool, error) {
	return e.executeInProcess(ctx, script, targetURL)
}

func (e *Engine) executeInProcess(ctx context.Context, script, targetURL string) (*ParseResult, bool, error) {
	lp, err := e.load(ctx, script)
	if err != nil {
		return nil, false, err
	}
	defer lp.close()

	canVal, err := lp.canHandle(goja.Undefined(), lp.vm.ToValue(targetURL))
	if err != nil {
		return nil, false, fmt.Errorf("plugins: canHandle 執行失敗: %w", err)
	}
	if !canVal.ToBoolean() {
		return nil, false, nil
	}
	resVal, err := lp.parseFn(goja.Undefined(), lp.vm.ToValue(targetURL))
	if err != nil {
		return nil, true, fmt.Errorf("plugins: parse 執行失敗: %w", err)
	}
	if resVal == nil || goja.IsUndefined(resVal) || goja.IsNull(resVal) {
		return nil, true, errors.New("plugins: parse 回傳空值（必須為物件）")
	}
	exported := resVal.Export()
	if _, ok := exported.(map[string]any); !ok {
		return nil, true, errors.New("plugins: parse 回傳值必須為物件")
	}
	raw, err := json.Marshal(exported)
	if err != nil {
		return nil, true, fmt.Errorf("plugins: parse 回傳結果無法序列化: %w", err)
	}
	var out ParseResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, true, fmt.Errorf("plugins: parse 回傳格式不符: %w", err)
	}
	out.Plugin = lp.meta.Name
	if out.URL == "" {
		out.URL = targetURL
	}
	return &out, true, nil
}

// Service 管理 parser_plugins 資料表並提供統一 URL 解析入口。
type Service struct {
	db     *database.DB
	engine *Engine
}

func NewService(db *database.DB, log *slog.Logger) *Service {
	svc := &Service{
		db:     db,
		engine: &Engine{Log: log},
	}
	svc.engine.ProxyProvider = svc.readExternalProxy
	return svc
}

func (s *Service) readExternalProxy(ctx context.Context) string {
	if s.db == nil {
		return ""
	}
	var rawList string
	_ = s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='external.proxies'").Scan(&rawList)
	var legacy string
	for _, key := range []string{"external.proxy", "mediafire.proxy"} {
		var raw string
		if err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", key).Scan(&raw); err != nil {
			continue
		}
		var v string
		if json.Unmarshal([]byte(raw), &v) == nil {
			if t := strings.TrimSpace(v); t != "" {
				legacy = t
				break
			}
			continue
		}
		if t := strings.TrimSpace(strings.Trim(raw, `"`)); t != "" {
			legacy = t
			break
		}
	}
	if entry, ok := external.ResolveProxyEntry(external.ParseProxyListJSON(rawList, legacy), ""); ok {
		return entry.URL
	}
	return ""
}

func (s *Service) Engine() *Engine { return s.engine }

func (s *Service) List(ctx context.Context) ([]PluginRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, name, version, description, author, enabled, script, created_at, updated_at
		FROM parser_plugins ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PluginRow{}
	for rows.Next() {
		var p PluginRow
		var en int
		if err := rows.Scan(&p.ID, &p.Name, &p.Version, &p.Description, &p.Author, &en, &p.Script, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		p.Enabled = en != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Service) Save(ctx context.Context, script string, enabled bool) (PluginRow, error) {
	meta, err := s.engine.ValidateScript(ctx, script)
	if err != nil {
		return PluginRow{}, err
	}
	now := time.Now().UnixMilli()
	en := 0
	if enabled {
		en = 1
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO parser_plugins
		(name, version, description, author, enabled, script, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			version=excluded.version, description=excluded.description, author=excluded.author,
			enabled=excluded.enabled, script=excluded.script, updated_at=excluded.updated_at`,
		meta.Name, meta.Version, meta.Description, meta.Author, en, script, now, now)
	if err != nil {
		return PluginRow{}, err
	}
	var p PluginRow
	var enInt int
	if err := s.db.QueryRowContext(ctx, `SELECT id, name, version, description, author, enabled, script, created_at, updated_at
		FROM parser_plugins WHERE name=?`, meta.Name).
		Scan(&p.ID, &p.Name, &p.Version, &p.Description, &p.Author, &enInt, &p.Script, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return PluginRow{}, err
	}
	p.Enabled = enInt != 0
	return p, nil
}

func (s *Service) Toggle(ctx context.Context, id int64, enabled bool) error {
	en := 0
	if enabled {
		en = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE parser_plugins SET enabled=?, updated_at=? WHERE id=?`,
		en, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Service) Delete(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM parser_plugins WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ResolveURL 依序嘗試全部已啟用的 JS 插件，回傳首個匹配並解析成功的結果。
func (s *Service) ResolveURL(ctx context.Context, targetURL string) (*ParseResult, error) {
	list, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range list {
		if !p.Enabled {
			continue
		}
		res, handled, err := s.engine.Execute(ctx, p.Script, targetURL)
		if !handled {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("插件 %q 解析失敗: %w", p.Name, err)
		}
		return res, nil
	}
	return nil, errors.New("plugins: 沒有啟用的解析器插件可處理此連結")
}

// ExampleFXTwitterScript 提供開箱即用的 FxTwitter（X/Twitter 公開推文媒體）解析器範例。
const ExampleFXTwitterScript = `registerParser({
  metadata: {
    name: 'fxtwitter',
    version: '1.0.0',
    apiVersion: '1',
    description: '透過 FxTwitter API 解析 X / Twitter 推文圖片與影片',
    author: 'omniarchive',
  },
  canHandle(url) {
    return /^https?:\/\/(www\.)?(x\.com|twitter\.com)\/[^/]+\/status\/\d+/i.test(url);
  },
  parse(url) {
    const m = url.match(/(?:x\.com|twitter\.com)\/([^/]+)\/status\/(\d+)/i);
    const apiUrl = 'https://api.fxtwitter.com/' + m[1] + '/status/' + m[2];
    const data = ghttp.getJSON(apiUrl);
    const tweet = data && data.tweet ? data.tweet : {};
    const media = (tweet.media && tweet.media.all) ? tweet.media.all : [];
    const resources = media.map((item, idx) => {
      const ext = item.type === 'video' ? '.mp4' : '.jpg';
      return {
        url: item.url,
        filename: String(idx + 1).padStart(2, '0') + '-' + m[1] + '-' + m[2] + ext,
        mime_type: item.type === 'video' ? 'video/mp4' : 'image/jpeg',
      };
    });
    return {
      site: 'twitter',
      url: url,
      title: (tweet.author && tweet.author.screen_name ? tweet.author.screen_name : m[1]) + '-' + m[2],
      resources: resources,
    };
  },
});
`

// maxPluginScriptBytes 為單一插件腳本的來源上限（1 MiB）。
// 正常解析器腳本僅數 KB；此上限阻擋以巨大字面值一次佔用大量記憶體的腳本。
const maxPluginScriptBytes = 1 << 20
