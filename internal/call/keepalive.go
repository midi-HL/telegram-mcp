package call

import (
	"strings"
	"time"

	"github.com/pion/rtp"
	"go.uber.org/zap"
)

// opusSilenceFrame 是一个合法的 Opus 静音帧（20ms，comfort noise）。
// 接通后未说话时向对端持续发送以保活媒体通道（应对对端/NAT 需我方先发包）。
var opusSilenceFrame = []byte{0xf8, 0xff, 0xfe}

// silenceOpusPayload 返回一份独立的 Opus 静音帧拷贝。
func silenceOpusPayload() []byte {
	return append([]byte(nil), opusSilenceFrame...)
}

// nextRTPPacket 递增 attempt 的 seq/timestamp 并构造 RTP 包。
// 每帧 20ms 对应 Opus 48kHz 的 960 采样。调用方需持有 speakMu。
func (a *attempt) nextRTPPacket(ssrc uint32, payload []byte) *rtp.Packet {
	a.seq++
	a.timestamp += 960
	return &rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			PayloadType:    111,
			SequenceNumber: a.seq,
			Timestamp:      a.timestamp,
			SSRC:           ssrc,
		},
		Payload: payload,
	}
}

// keepaliveRTP 接通后每 20ms 向对端音轨写一帧 Opus 静音，直到通话结束。
// 与 Speak 共用 speakMu，保证写包互斥且 seq/timestamp 连续。
func (m *Manager) keepaliveRTP(sess *session, active *attempt) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-active.ctx.Done():
			return
		case <-ticker.C:
		}
		active.speakMu.Lock()
		if active.ctx.Err() != nil {
			active.speakMu.Unlock()
			return
		}
		sess.mu.Lock()
		conn := active.conn
		sess.mu.Unlock()
		if conn == nil {
			active.speakMu.Unlock()
			return
		}
		track := conn.AudioTrack()
		if track == nil {
			active.speakMu.Unlock()
			continue
		}
		packet := active.nextRTPPacket(conn.AudioSSRC(), silenceOpusPayload())
		_ = track.WriteRTP(packet)
		active.speakMu.Unlock()
	}
}

// greeting 在配置 call.greeting_text 时，接通后自动 Speak 一次。
func (m *Manager) greeting(sess *session, active *attempt) {
	text := strings.TrimSpace(m.cfg.GreetingText)
	if text == "" || active.ctx.Err() != nil {
		return
	}
	if err := m.Speak(active.ctx, sess.account, text, ""); err != nil {
		m.logger.Warn("通话开场白播出失败", zap.Error(err))
	}
}
