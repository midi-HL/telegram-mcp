package call

import (
	"bytes"
	"testing"
)

func TestSilenceOpusFrame(t *testing.T) {
	frame := silenceOpusPayload()
	want := []byte{0xf8, 0xff, 0xfe}
	if !bytes.Equal(frame, want) {
		t.Fatalf("静音帧内容错误: %x", frame)
	}
	if frame[0] != 0xf8 {
		t.Fatalf("静音帧首字节应为 0xf8, 得到 0x%02x", frame[0])
	}
	// 返回拷贝，修改不应影响原始帧
	frame[0] = 0x00
	if opusSilenceFrame[0] != 0xf8 {
		t.Fatal("silenceOpusPayload 应返回独立拷贝")
	}
}

func TestNextRTPPacketSeqTimestamp(t *testing.T) {
	a := &attempt{seq: 100, timestamp: 5000}
	payload := silenceOpusPayload()

	p1 := a.nextRTPPacket(777, payload)
	if p1.SequenceNumber != 101 {
		t.Fatalf("seq 应递增到 101，得到 %d", p1.SequenceNumber)
	}
	if p1.Timestamp != 5960 {
		t.Fatalf("timestamp 应 +960 到 5960，得到 %d", p1.Timestamp)
	}
	if p1.Version != 2 || p1.PayloadType != 111 || p1.SSRC != 777 {
		t.Fatalf("RTP 头字段错误: v=%d pt=%d ssrc=%d", p1.Version, p1.PayloadType, p1.SSRC)
	}
	if !bytes.Equal(p1.Payload, []byte{0xf8, 0xff, 0xfe}) {
		t.Fatalf("载荷应透传静音帧: %x", p1.Payload)
	}

	p2 := a.nextRTPPacket(777, payload)
	if p2.SequenceNumber != 102 || p2.Timestamp != 6920 {
		t.Fatalf("第二帧应为 seq=102 ts=6920，得到 seq=%d ts=%d", p2.SequenceNumber, p2.Timestamp)
	}
}
