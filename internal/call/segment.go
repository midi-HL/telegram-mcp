package call

// 入向语音分段的能量门限：拒绝对端保活/静音帧（约 3 字节 Opus silence）
// 触发 ASR，避免 ASR 幻听成字幕句后自动回复形成回声环。
const (
	// silenceMaxPayload 及以下的 Opus 包视为静音/保活帧。
	silenceMaxPayload = 4
	// minValidPackets 有效语音包（payload 超过 silenceMaxPayload）下限。
	minValidPackets = 10
	// minValidByteRatio 有效字节占全部 payload 字节的比例下限。
	minValidByteRatio = 0.35
)

// segStat 是分段能量统计结果。
type segStat struct {
	Packets    int // 总包数
	Valid      int // 有效语音包数（payload > silenceMaxPayload）
	ValidBytes int // 有效语音 payload 字节数
	TotalBytes int // 全部 payload 字节数
}

// ratio 返回有效字节占比（0~1）；无字节时为 0。
func (s segStat) ratio() float64 {
	if s.TotalBytes == 0 {
		return 0
	}
	return float64(s.ValidBytes) / float64(s.TotalBytes)
}

// speech 判断该分段是否值得送 ASR：有效包数足够且有效字节占比不过低。
func (s segStat) speech() bool {
	return s.Packets > 0 && s.Valid >= minValidPackets && s.ratio() >= minValidByteRatio
}

// analyzeSegment 统计各包 payload 长度，剔除 <=silenceMaxPayload 的静音包。
func analyzeSegment(packets [][]byte) segStat {
	var s segStat
	for _, p := range packets {
		n := len(p)
		s.Packets++
		s.TotalBytes += n
		if n > silenceMaxPayload {
			s.Valid++
			s.ValidBytes += n
		}
	}
	return s
}
