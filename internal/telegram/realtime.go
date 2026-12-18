package telegram

import (
	"context"
	"errors"

	gotdTelegram "github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

// ErrNotAuthorized 表示當前 Telegram Session 尚未完成授權登入。
var ErrNotAuthorized = errors.New("telegram: 帳號尚未授權登入")

// ListenChannelMedia 維持輕量 MTProto 更新連線，每當收到包含媒體的頻道新訊息
// （UpdateNewChannelMessage）時呼叫 onChannelID(channelID)。
// 此封裝維持「internal/telegram 為唯一允許 import gotd/td 的套件」之架構邊界。
func (m *Manager) ListenChannelMedia(ctx context.Context, onChannelID func(channelID int64)) error {
	dispatcher := tg.NewUpdateDispatcher()
	dispatcher.OnNewChannelMessage(func(_ context.Context, _ tg.Entities, u *tg.UpdateNewChannelMessage) error {
		msg, ok := u.Message.(*tg.Message)
		if !ok || msg.Media == nil {
			return nil
		}
		if peer, ok := msg.GetPeerID().(*tg.PeerChannel); ok && onChannelID != nil {
			onChannelID(peer.ChannelID)
		}
		return nil
	})
	return m.RunWithUpdates(ctx, dispatcher, func(rctx context.Context, client *gotdTelegram.Client, api *tg.Client) error {
		st, err := client.Auth().Status(rctx)
		if err != nil {
			return err
		}
		if !st.Authorized {
			return ErrNotAuthorized
		}
		// 呼叫 UpdatesGetState 激活 Telegram 伺服器推送頻道更新流
		if _, err := api.UpdatesGetState(rctx); err != nil {
			return err
		}
		<-rctx.Done()
		return rctx.Err()
	})
}
