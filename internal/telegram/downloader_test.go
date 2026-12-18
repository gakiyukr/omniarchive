package telegram

import (
	"os"
	"path/filepath"
	"testing"
)

// memWriterAt 為測試用 WriterAt：高位移寫入也會擴張檔案大小（模擬 os.File）。
type memWriterAt struct {
	data []byte
}

func (m *memWriterAt) WriteAt(p []byte, off int64) (int, error) {
	end := int(off) + len(p)
	if end > len(m.data) {
		grown := make([]byte, end)
		copy(grown, m.data)
		m.data = grown
	}
	copy(m.data[off:], p)
	return len(p), nil
}

// TestPartTrackerOutOfOrderWrites 驗證多執行緒亂序寫入時，連續前綴只會
// 在缺口補上後才前進；st.Size()（memWriterAt.data 長度）可能超前，不可信。
func TestPartTrackerOutOfOrderWrites(t *testing.T) {
	w := &memWriterAt{}
	tr := newPartTracker(w, 0)

	if n, err := tr.WriteAt([]byte("efgh"), 4); err != nil || n != 4 {
		t.Fatalf("高位移寫入失敗: n=%d err=%v", n, err)
	}
	if got := tr.Contiguous(); got != 0 {
		t.Fatalf("缺口未補時連續前綴應為 0，得 %d", got)
	}
	if len(w.data) != 8 {
		t.Fatalf("底層檔案大小應已被高位移寫入擴張為 8，得 %d", len(w.data))
	}

	// 重疊區間補上缺口 [0,6)：應直接合併到 pending [4,8) → 8
	if _, err := tr.WriteAt([]byte("abcdef"), 0); err != nil {
		t.Fatal(err)
	}
	if got := tr.Contiguous(); got != 8 {
		t.Fatalf("缺口補上後連續前綴應為 8，得 %d", got)
	}

	if _, err := tr.WriteAt([]byte("ijkl"), 8); err != nil {
		t.Fatal(err)
	}
	if got := tr.Contiguous(); got != 12 {
		t.Fatalf("連續延伸後應為 12，得 %d", got)
	}
	if string(w.data) != "abcdefghijkl" {
		t.Fatalf("檔案內容不符：%q", w.data)
	}
}

// TestPartTrackerStartsFromResumeOffset 驗證續傳起點大於 0 時，前綴只從
// 該起點開始累計；亂序寫入的更早區間不會被誤計。
func TestPartTrackerStartsFromResumeOffset(t *testing.T) {
	w := &memWriterAt{data: make([]byte, 1024)}
	tr := newPartTracker(w, 1024)
	if got := tr.Contiguous(); got != 1024 {
		t.Fatalf("初始連續前綴應為 1024，得 %d", got)
	}
	if _, err := tr.WriteAt([]byte("tail"), 1024); err != nil {
		t.Fatal(err)
	}
	if got := tr.Contiguous(); got != 1028 {
		t.Fatalf("續傳寫入後應為 1028，得 %d", got)
	}
}

// TestPartCheckpointRoundTrip 驗證檢查點的寫入／讀取與壞值判定。
func TestPartCheckpointRoundTrip(t *testing.T) {
	part := filepath.Join(t.TempDir(), "1.part")
	if _, ok := LoadPartCheckpoint(part); ok {
		t.Fatal("不存在的檢查點應回 ok=false")
	}
	if err := writePartCheckpoint(part, 1234); err != nil {
		t.Fatalf("寫入檢查點失敗: %v", err)
	}
	if got, ok := LoadPartCheckpoint(part); !ok || got != 1234 {
		t.Fatalf("檢查點讀回 = %d/%v，預期 1234/true", got, ok)
	}
	// 損毀內容不可被信任（呼叫方應從頭下載）
	if err := os.WriteFile(partCheckpointPath(part), []byte("12x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := LoadPartCheckpoint(part); ok {
		t.Fatal("損毀檢查點應回 ok=false")
	}
}
