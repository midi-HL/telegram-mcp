package call

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/midi-HL/telegram-mcp/internal/config"
	tgclient "github.com/midi-HL/telegram-mcp/internal/telegram"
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

func TestTTSTemplate(t *testing.T) {
	value := "你好 ' \" {out} $HOME\n第二行"
	for _, template := range []string{`printf %s {text} > {out}`, `printf %s "{text}" > '{out}'`, `printf %s '{text}' > "{out}"`} {
		manager := New(config.Call{TTSCommand: template}, config.ASR{}, filepath.Join(t.TempDir(), "it's here"), nil, nil)
		path, err := manager.tts(t.Context(), value)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != value {
			t.Fatalf("template %q: %q %v", template, got, err)
		}
	}
}

func TestTTSFailureCleanup(t *testing.T) {
	dir := t.TempDir()
	manager := New(config.Call{TTSCommand: `printf %s {text} > {out}; exit 1`}, config.ASR{}, dir, nil, nil)
	if _, err := manager.tts(t.Context(), "test"); err == nil {
		t.Fatal("expected failure")
	}
	entries, err := os.ReadDir(filepath.Join(dir, "call-tts"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("leftover files: %v, %v", entries, err)
	}
}

func TestIncomingLifecycle(t *testing.T) {
	manager := New(config.Call{}, config.ASR{}, t.TempDir(), nil, nil)
	owner := &tgclient.Account{Name: "main"}
	manager.Activate(t.Context(), owner)
	sess := manager.lookup(owner.Name, owner)
	deliver := func(update tg.PhoneCallClass) {
		t.Helper()
		if err := manager.handleUpdate(t.Context(), sess, &tg.UpdatePhoneCall{PhoneCall: update}); err != nil {
			t.Fatal(err)
		}
	}
	deliver(&tg.PhoneCallRequested{ID: 1, AdminID: 42})
	first := sess.current
	deliver(&tg.PhoneCallRequested{ID: 2, AdminID: 43})
	deliver(&tg.PhoneCallDiscarded{ID: 2})
	snapshot := manager.Status(owner.Name)
	if snapshot.State != StateRinging || snapshot.PeerID != 42 {
		t.Fatal(snapshot)
	}
	*snapshot.StartedAt = time.Time{}
	if manager.Status(owner.Name).StartedAt.IsZero() {
		t.Fatal("shared snapshot")
	}
	deliver(&tg.PhoneCallDiscarded{ID: 1})
	if first.ctx.Err() == nil || manager.Status(owner.Name).State != StateDeclined {
		t.Fatal("not declined")
	}
	deliver(&tg.PhoneCallRequested{ID: 3, AdminID: 44})
	manager.disconnected(sess, first)
	if status := manager.Status(owner.Name); status.State != StateRinging || status.PeerID != 44 || status.ConnectedAt != nil {
		t.Fatal(status)
	}
	manager.Activate(t.Context(), &tgclient.Account{Name: "main"})
	if manager.lookup("main", owner) != nil || manager.Status("main").State != StateIdle {
		t.Fatal("stale account")
	}
}

func TestOggMetadataAndTruncation(t *testing.T) {
	data := buildOggOpus([][]byte{bytes.Repeat([]byte{1}, 255)})
	pos := bytes.Index(data, []byte("OpusTags")) + 8
	if binary.LittleEndian.Uint32(data[pos:]) != 5 {
		t.Fatal("wrong vendor length")
	}
	for _, invalid := range [][]byte{nil, data[:47], data[:len(data)-1], append(bytes.Clone(data), 1)} {
		if _, err := parseOggOpusPackets(invalid); err == nil {
			t.Fatal("expected incomplete stream error")
		}
	}
}

func TestFallbackNotify(t *testing.T) {
	received := make(chan [2]string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received <- [2]string{r.Header.Get("Priority"), string(body)}
	}))
	defer srv.Close()
	m := New(config.Call{NtfyURL: srv.URL, NtfyTopic: "t"}, config.ASR{}, t.TempDir(), nil, nil)
	m.notify(t.Context(), "@someone", StateTimeout)
	var gotPriority, gotBody string
	select {
	case got := <-received:
		gotPriority, gotBody = got[0], got[1]
	default:
		t.Fatal("missing notification")
	}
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
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono", "-t", "1", wav)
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
	decode := exec.Command("ffmpeg", "-v", "error", "-i", "pipe:0", "-f", "null", "-")
	decode.Stdin = bytes.NewReader(ogg)
	if output, err := decode.CombinedOutput(); err != nil {
		t.Fatalf("decode: %v %s", err, output)
	}
}
