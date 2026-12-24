package call

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/midi-HL/telegram-mcp/internal/config"
)

func TestOggRoundTrip(t *testing.T) {
	packets := [][]byte{bytes.Repeat([]byte{0x11}, 80), bytes.Repeat([]byte{0x22}, 300), {0x33}}
	ogg := buildOggOpus(packets)
	got, err := parseOggOpusPackets(ogg)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(packets) {
		t.Fatalf("包数 %d != %d", len(got), len(packets))
	}
	for i := range packets {
		if !bytes.Equal(got[i], packets[i]) {
			t.Fatalf("包 %d 不一致", i)
		}
	}
}

func TestManagerStatusIdleAndSpeakGuard(t *testing.T) {
	m := New(config.Call{}, config.ASR{Backend: "none"}, t.TempDir(), nil, nil)
	st := m.Status("main")
	if st.State != StateIdle {
		t.Fatalf("期望 idle，得到 %s", st.State)
	}
	if err := m.Speak(context.Background(), "main", "你好", ""); err == nil {
		t.Fatal("无通话时 speak 应报错")
	}
}

func TestFallbackNotify(t *testing.T) {
	var gotPriority, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPriority = r.Header.Get("Priority")
		b := make([]byte, 256)
		n, _ := r.Body.Read(b)
		gotBody = string(b[:n])
	}))
	defer srv.Close()
	m := New(config.Call{NtfyURL: srv.URL, NtfyTopic: "t"}, config.ASR{}, t.TempDir(), nil, nil)
	m.fallbackNotify("@someone", StateTimeout)
	if gotPriority != "5" || gotBody == "" {
		t.Fatalf("ntfy 降级推送异常 priority=%q body=%q", gotPriority, gotBody)
	}
}

func TestEncodeOpusWithFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("无 ffmpeg")
	}
	dir := t.TempDir()
	wav := filepath.Join(dir, "tone.wav")
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-ar", "48000", wav)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成测试音频失败: %v %s", err, out)
	}
	m := New(config.Call{}, config.ASR{}, dir, nil, nil)
	packets, err := m.encodeOpus(context.Background(), wav)
	if err != nil {
		t.Fatal(err)
	}
	// 1 秒 / 20ms ≈ 50 包
	if len(packets) < 40 || len(packets) > 60 {
		t.Fatalf("Opus 包数异常: %d", len(packets))
	}
	// 入向封装回 Ogg 后可再拆包
	ogg := buildOggOpus(packets)
	back, err := parseOggOpusPackets(ogg)
	if err != nil || len(back) != len(packets) {
		t.Fatalf("Ogg 往返失败 err=%v %d/%d", err, len(back), len(packets))
	}
	_ = os.WriteFile(filepath.Join(dir, "roundtrip.ogg"), ogg, 0o600)
	_ = time.Now
}
