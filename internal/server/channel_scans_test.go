package server

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// fakeChannelRunner 以可控延遲回傳結果，用於測試背景掃描狀態機。
type fakeChannelRunner struct {
	outcome *service.ChannelScanOutcome
	err     error
	gate    chan struct{} // 非 nil 時，Scan 會等到 channel 關閉或 ctx 取消
}

func (f *fakeChannelRunner) Scan(ctx context.Context, req service.ChannelScanRequest,
	onProgress func(scanned, collected int)) (*service.ChannelScanOutcome, error) {
	if onProgress != nil {
		onProgress(1, 1)
	}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.outcome, nil
}

func waitScanStatus(t *testing.T, m *channelScanManager, id, want string) *channelScanRecord {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok := m.get(id); ok && rec.Status == want {
			return rec
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec, _ := m.get(id)
	t.Fatalf("掃描未在時限內進入狀態 %q，得 %+v", want, rec)
	return nil
}

// 掃描成功後狀態為 completed，結果（ID 與統計）可供建立任務。
func TestChannelScanManagerCompletes(t *testing.T) {
	m := newChannelScanManager()
	runner := &fakeChannelRunner{outcome: &service.ChannelScanOutcome{
		Peer:       telegram.PeerRef{Type: telegram.PeerChannel, ID: 5, HasAccessHash: true},
		Title:      "Demo Channel",
		MessageIDs: []int64{10, 11, 12},
		Scanned:    30,
		Truncated:  false,
	}}
	id, err := m.start(runner, service.ChannelScanRequest{PeerInput: "@demo", All: true})
	if err != nil {
		t.Fatal(err)
	}
	rec := waitScanStatus(t, m, id, channelScanCompleted)
	if len(rec.MessageIDs) != 3 || rec.MessageIDs[0] != 10 {
		t.Fatalf("結果 ID 不符: %v", rec.MessageIDs)
	}
	if rec.PeerTitle != "Demo Channel" || rec.Scanned != 30 {
		t.Fatalf("統計不符: %+v", rec)
	}
	view := rec.view()
	if view.Collected != 3 || view.Status != channelScanCompleted {
		t.Fatalf("視圖不符: %+v", view)
	}
}

// 同時只允許一個掃描，第二個回 ErrChannelScanBusy。
func TestChannelScanManagerSingleFlight(t *testing.T) {
	m := newChannelScanManager()
	gate := make(chan struct{})
	runner := &fakeChannelRunner{gate: gate, outcome: &service.ChannelScanOutcome{}}
	id, err := m.start(runner, service.ChannelScanRequest{PeerInput: "@a", All: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.start(runner, service.ChannelScanRequest{PeerInput: "@b", All: true}); !errors.Is(err, ErrChannelScanBusy) {
		t.Fatalf("第二個掃描應回 ErrChannelScanBusy，得 %v", err)
	}
	close(gate)
	waitScanStatus(t, m, id, channelScanCompleted)
	// 完成後可以再啟動
	if _, err := m.start(runner, service.ChannelScanRequest{PeerInput: "@c", All: true}); err != nil {
		t.Fatalf("完成後應可再啟動，得 %v", err)
	}
}

// 取消進行中的掃描 → cancelled。
func TestChannelScanManagerCancel(t *testing.T) {
	m := newChannelScanManager()
	gate := make(chan struct{})
	defer close(gate)
	runner := &fakeChannelRunner{gate: gate, outcome: &service.ChannelScanOutcome{}}
	id, err := m.start(runner, service.ChannelScanRequest{PeerInput: "@a", All: true})
	if err != nil {
		t.Fatal(err)
	}
	if !m.cancel(id) {
		t.Fatal("取消應成功")
	}
	rec := waitScanStatus(t, m, id, channelScanCancelled)
	if rec.Error == "" {
		t.Fatal("取消應帶錯誤說明")
	}
	if m.cancel(id) {
		t.Fatal("已取消的掃描不應能再次取消")
	}
}

// 掃描失敗 → failed 並保留錯誤訊息。
func TestChannelScanManagerFailure(t *testing.T) {
	m := newChannelScanManager()
	runner := &fakeChannelRunner{err: errors.New("telegram: 掃描頻道歷史失敗: FLOOD_WAIT_42")}
	id, err := m.start(runner, service.ChannelScanRequest{PeerInput: "@a", All: true})
	if err != nil {
		t.Fatal(err)
	}
	rec := waitScanStatus(t, m, id, channelScanFailed)
	if rec.Error == "" {
		t.Fatal("失敗應保留錯誤訊息")
	}
}

// 完成後超過保留期的記錄會被清除。
func TestChannelScanManagerExpiry(t *testing.T) {
	m := newChannelScanManager()
	gate := make(chan struct{})
	runner := &fakeChannelRunner{gate: gate, outcome: &service.ChannelScanOutcome{}}
	id, err := m.start(runner, service.ChannelScanRequest{PeerInput: "@a", All: true})
	if err != nil {
		t.Fatal(err)
	}
	close(gate)
	waitScanStatus(t, m, id, channelScanCompleted)

	// 把完成時間往前推，模擬超過保留期
	m.mu.Lock()
	m.scans[id].FinishedAt = time.Now().Add(-channelScanRetention - time.Minute).UnixMilli()
	m.mu.Unlock()
	if _, ok := m.get(id); ok {
		t.Fatal("過期記錄應被清除")
	}
}

// 日期解析：YYYY-MM-DD 視為 UTC 當天 00:00；RFC3339 保留時區換算；其餘報錯。
func TestParseScanSince(t *testing.T) {
	got, err := parseScanSince("2026-03-01")
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("YYYY-MM-DD 應解析為 UTC 當天，得 %v", got)
	}

	got, err = parseScanSince("2026-03-01T12:00:00+08:00")
	if err != nil {
		t.Fatal(err)
	}
	if got.Hour() != 4 {
		t.Fatalf("RFC3339 應換算為 UTC（12:00+08:00 = 04:00Z），得 %v", got)
	}

	if _, err := parseScanSince("2026/03/01"); err == nil {
		t.Fatal("不支援的格式應報錯")
	}
	if got, err := parseScanSince("  "); err != nil || !got.IsZero() {
		t.Fatalf("空字串應回零值，得 %v / %v", got, err)
	}
}

// 併發取消與完成不應 panic 或留下 running 狀態。
func TestChannelScanManagerConcurrentCancelAndComplete(t *testing.T) {
	m := newChannelScanManager()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		gate := make(chan struct{})
		runner := &fakeChannelRunner{gate: gate, outcome: &service.ChannelScanOutcome{}}
		id, err := m.start(runner, service.ChannelScanRequest{PeerInput: "@a", All: true})
		if err != nil {
			close(gate)
			time.Sleep(5 * time.Millisecond)
			continue
		}
		wg.Add(1)
		go func(id string, gate chan struct{}) {
			defer wg.Done()
			_ = m.cancel(id)
			close(gate)
		}(id, gate)
		time.Sleep(2 * time.Millisecond)
	}
	wg.Wait()
	time.Sleep(50 * time.Millisecond)
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, rec := range m.scans {
		if rec.Status == channelScanRunning {
			t.Fatalf("掃描 %s 仍停在 running", id)
		}
	}
}
