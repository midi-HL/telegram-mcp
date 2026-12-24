package call

import "testing"

func TestAnalyzeSegmentAllSilence(t *testing.T) {
	packets := make([][]byte, 50)
	for i := range packets {
		packets[i] = silenceOpusPayload() // 3 字节静音帧
	}
	stat := analyzeSegment(packets)
	if stat.Packets != 50 || stat.Valid != 0 || stat.ValidBytes != 0 {
		t.Fatalf("全静音统计错误: %+v", stat)
	}
	if stat.speech() {
		t.Fatal("全静音分段不应送 ASR")
	}
}

func TestAnalyzeSegmentNormalSpeech(t *testing.T) {
	packets := make([][]byte, 20)
	for i := range packets {
		packets[i] = make([]byte, 120) // 正常语音包
	}
	stat := analyzeSegment(packets)
	if stat.Valid != 20 {
		t.Fatalf("有效包数应 20，得到 %d", stat.Valid)
	}
	if !stat.speech() {
		t.Fatalf("正常语音分段应送 ASR: %+v ratio=%v", stat, stat.ratio())
	}
}

func TestAnalyzeSegmentMixed(t *testing.T) {
	// 5 个静音帧 + 15 个语音包：有效 15，占比高，应通过。
	var packets [][]byte
	for i := 0; i < 5; i++ {
		packets = append(packets, silenceOpusPayload())
	}
	for i := 0; i < 15; i++ {
		packets = append(packets, make([]byte, 80))
	}
	stat := analyzeSegment(packets)
	if stat.Packets != 20 || stat.Valid != 15 {
		t.Fatalf("混合统计错误: %+v", stat)
	}
	if !stat.speech() {
		t.Fatalf("含足够语音的混合分段应送 ASR: %+v ratio=%v", stat, stat.ratio())
	}

	// 有效包不足 10 的混合（2 语音 + 30 静音）应跳过。
	var few [][]byte
	for i := 0; i < 2; i++ {
		few = append(few, make([]byte, 80))
	}
	for i := 0; i < 30; i++ {
		few = append(few, silenceOpusPayload())
	}
	if fs := analyzeSegment(few); fs.speech() {
		t.Fatalf("语音包不足应跳过 ASR: %+v", fs)
	}

	// 有效包数达标但都是极小包（近静音），占比过低应跳过。
	var tiny [][]byte
	for i := 0; i < 12; i++ {
		tiny = append(tiny, make([]byte, 5))
	}
	for i := 0; i < 60; i++ {
		tiny = append(tiny, silenceOpusPayload())
	}
	if ts := analyzeSegment(tiny); ts.speech() {
		t.Fatalf("有效字节占比过低应跳过 ASR: %+v ratio=%v", ts, ts.ratio())
	}
}
