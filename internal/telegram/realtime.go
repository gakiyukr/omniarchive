package telegram

import (
	"context"

	gotdTelegram "github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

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
	return m.RunWithUpdates(ctx, dispatcher, func(rctx context.Context, _ *gotdTelegram.Client, _ *tg.Client) error {
		<-rctx.Done()
		return rctx.Err()
	})
}
