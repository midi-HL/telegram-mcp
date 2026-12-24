// Package call 实现 Telegram 1:1 语音通话（基于 gotd/td telegram/calls，
// tgcalls v2 + pion/webrtc），供 MCP call 工具使用：发起/接听/挂断、
// TTS 注入、对方语音 ASR 转写、转写唤醒 Agent、未接听 ntfy 降级推送。
package call

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram/calls"
	"github.com/gotd/td/tg"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"go.uber.org/zap"

	"github.com/midi-HL/telegram-mcp/internal/asr"
	"github.com/midi-HL/telegram-mcp/internal/config"
	tgclient "github.com/midi-HL/telegram-mcp/internal/telegram"
	"github.com/midi-HL/telegram-mcp/internal/wake"
)

// State 是通话状态。
type State string

const (
	StateIdle      State = "idle"
	StateDialing   State = "dialing"
	StateRinging   State = "ringing" // 来电响铃待接听
	StateConnected State = "connected"
	StateEnded     State = "ended"
	StateDeclined  State = "declined"
	StateTimeout   State = "timeout"
	StateFailed    State = "failed"
)

// Transcript 是一段对方语音转写。
type Transcript struct {
	Time    time.Time `json:"time"`
	Text    string    `json:"text"`
	Backend string    `json:"backend,omitempty"`
	Error   string    `json:"error,omitempty"`
}

// Event 是一条通话事件日志。
type Event struct {
	Time   time.Time `json:"time"`
	Kind   string    `json:"kind"`
	Detail string    `json:"detail,omitempty"`
}

// Status 是通话状态快照。
type Status struct {
	Account     string       `json:"account"`
	State       State        `json:"state"`
	Peer        string       `json:"peer,omitempty"`
	PeerID      int64        `json:"peer_id,omitempty"`
	StartedAt   *time.Time   `json:"started_at,omitempty"`
	ConnectedAt *time.Time   `json:"connected_at,omitempty"`
	Transcripts []Transcript `json:"transcripts,omitempty"`
	Events      []Event      `json:"events,omitempty"`
}

// Manager 管理所有账号的通话（每账号同时一通）。
type Manager struct {
	cfg     config.Call
	asrCfg  config.ASR
	dataDir string
	logger  *zap.Logger
	wake    *wake.Engine
	http    *http.Client

	mu       sync.Mutex
	sessions map[string]*session
}

type session struct {
	account  string
	client   *calls.Client
	conn     *calls.Conn
	incoming *calls.IncomingCall

	mu          sync.Mutex
	state       State
	peer        string
	peerID      int64
	startedAt   *time.Time
	connectedAt *time.Time
	transcripts []Transcript
	events      []Event
	seq         uint16
	timestamp   uint32
	inPackets   [][]byte
	segStarted  time.Time
	speaking    bool
}

// New 创建通话管理器。wake 可为 nil。
func New(cfg config.Call, asrCfg config.ASR, dataDir string, logger *zap.Logger, wakeEngine *wake.Engine) *Manager {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Manager{
		cfg: cfg, asrCfg: asrCfg, dataDir: dataDir, logger: logger,
		wake: wakeEngine, http: &http.Client{Timeout: 10 * time.Second},
		sessions: make(map[string]*session),
	}
}

func (m *Manager) ringTimeout() time.Duration {
	if m.cfg.RingTimeoutSec > 0 {
		return time.Duration(m.cfg.RingTimeoutSec) * time.Second
	}
	return 60 * time.Second
}

func (m *Manager) segmentDur() time.Duration {
	if m.cfg.SegmentSec > 0 {
		return time.Duration(m.cfg.SegmentSec) * time.Second
	}
	return 8 * time.Second
}

// ensureSession 为账号创建 calls.Client 并注册到 dispatcher（每账号一次）。
func (m *Manager) ensureSession(acc *tgclient.Account, account string) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[account]; ok {
		return s
	}
	s := &session{account: account, state: StateIdle, seq: uint16(rand.Intn(60000)), timestamp: rand.Uint32()}
	cl := calls.NewClient(acc.API(), calls.Options{})
	s.client = cl
	cl.OnIncoming(func(in *calls.IncomingCall) {
		s.mu.Lock()
		s.incoming = in
		s.peerID = in.UserID()
		s.state = StateRinging
		now := time.Now()
		s.startedAt = &now
		s.addEventLocked("incoming", "收到来电")
		s.mu.Unlock()
		m.logger.Info("收到 Telegram 来电", zap.String("account", account))
		if m.cfg.AutoAnswer {
			go func() { _ = m.Answer(context.Background(), acc, account) }()
		}
	})
	cl.Register(*acc.Dispatcher())
	m.sessions[account] = s
	return s
}

func (s *session) addEventLocked(kind, detail string) {
	s.events = append(s.events, Event{Time: time.Now(), Kind: kind, Detail: detail})
	if len(s.events) > 100 {
		s.events = s.events[len(s.events)-100:]
	}
}

func (s *session) setState(st State, detail string) {
	s.mu.Lock()
	s.state = st
	s.addEventLocked(string(st), detail)
	s.mu.Unlock()
}

// Start 向 user 发起通话。peerLabel 仅用于状态展示。
func (m *Manager) Start(ctx context.Context, acc *tgclient.Account, account string, user tg.InputUserClass, peerLabel string, peerID int64) (*Status, error) {
	s := m.ensureSession(acc, account)
	s.mu.Lock()
	if s.state == StateDialing || s.state == StateConnected || s.state == StateRinging {
		st := s.state
		s.mu.Unlock()
		return nil, fmt.Errorf("账号 %s 已有通话进行中（%s），先 hangup", account, st)
	}
	now := time.Now()
	s.state = StateDialing
	s.peer = peerLabel
	s.peerID = peerID
	s.startedAt = &now
	s.connectedAt = nil
	s.transcripts = nil
	s.addEventLocked("dialing", peerLabel)
	s.mu.Unlock()

	// 异步拨号：MCP 调用立即返回 dialing，接通/超时经 status 查询，
	// 避免响铃等待超过 MCP 客户端超时。
	go func() {
		reqCtx, cancel := context.WithTimeout(context.Background(), m.ringTimeout())
		defer cancel()
		conn, err := s.client.Request(reqCtx, user)
		if err != nil {
			st := StateFailed
			if reqCtx.Err() == context.DeadlineExceeded {
				st = StateTimeout
			}
			s.setState(st, err.Error())
			m.fallbackNotify(peerLabel, st)
			return
		}
		m.attachConn(s, conn)
		s.setState(StateConnected, peerLabel)
	}()
	return m.Status(account), nil
}

// Answer 接听当前来电。
func (m *Manager) Answer(ctx context.Context, acc *tgclient.Account, account string) error {
	s := m.ensureSession(acc, account)
	s.mu.Lock()
	in := s.incoming
	s.mu.Unlock()
	if in == nil {
		return fmt.Errorf("账号 %s 当前没有待接听来电", account)
	}
	conn, err := in.Accept(ctx)
	if err != nil {
		s.setState(StateFailed, err.Error())
		return fmt.Errorf("接听失败: %w", err)
	}
	s.mu.Lock()
	s.incoming = nil
	s.mu.Unlock()
	m.attachConn(s, conn)
	s.setState(StateConnected, "已接听")
	return nil
}

// Hangup 挂断当前通话（或拒接来电）。
func (m *Manager) Hangup(ctx context.Context, acc *tgclient.Account, account string) error {
	s := m.ensureSession(acc, account)
	m.flushSegment(s, true)
	s.mu.Lock()
	had := s.conn != nil || s.incoming != nil || s.state == StateDialing || s.state == StateConnected || s.state == StateRinging
	s.conn = nil
	s.incoming = nil
	s.mu.Unlock()
	if !had {
		s.setState(StateIdle, "")
		return nil
	}
	err := s.client.Discard(ctx, calls.DiscardHangup)
	s.setState(StateEnded, "")
	return err
}

// Status 返回账号通话状态快照。
func (m *Manager) Status(account string) *Status {
	m.mu.Lock()
	s, ok := m.sessions[account]
	m.mu.Unlock()
	if !ok {
		return &Status{Account: account, State: StateIdle}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return &Status{
		Account: account, State: s.state, Peer: s.peer, PeerID: s.peerID,
		StartedAt: s.startedAt, ConnectedAt: s.connectedAt,
		Transcripts: append([]Transcript(nil), s.transcripts...),
		Events:      append([]Event(nil), s.events...),
	}
}

func (m *Manager) attachConn(s *session, conn *calls.Conn) {
	s.mu.Lock()
	s.conn = conn
	now := time.Now()
	s.connectedAt = &now
	s.inPackets = nil
	s.segStarted = now
	s.mu.Unlock()
	conn.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if track.Kind() != webrtc.RTPCodecTypeAudio {
			return
		}
		go m.readIncoming(s, track)
	})
	conn.OnDisconnected(func() {
		m.flushSegment(s, true)
		s.setState(StateEnded, "媒体连接断开")
	})
	go m.segmentTicker(s)
}

func (m *Manager) segmentTicker(s *session) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for range t.C {
		s.mu.Lock()
		active := s.state == StateConnected
		due := time.Since(s.segStarted) >= m.segmentDur() && len(s.inPackets) > 0
		s.mu.Unlock()
		if !active {
			return
		}
		if due {
			m.flushSegment(s, false)
		}
	}
}

func (m *Manager) readIncoming(s *session, track *webrtc.TrackRemote) {
	buf := make([]byte, 1500)
	for {
		n, _, err := track.Read(buf)
		if err != nil {
			return
		}
		pkt := &rtp.Packet{}
		if err := pkt.Unmarshal(buf[:n]); err != nil || len(pkt.Payload) == 0 {
			continue
		}
		s.mu.Lock()
		s.inPackets = append(s.inPackets, append([]byte(nil), pkt.Payload...))
		s.mu.Unlock()
	}
}

// flushSegment 把已收到的对方语音分段送 ASR，转写后唤醒 Agent。
func (m *Manager) flushSegment(s *session, final bool) {
	s.mu.Lock()
	packets := s.inPackets
	s.inPackets = nil
	s.segStarted = time.Now()
	peer, peerID, account := s.peer, s.peerID, s.account
	s.mu.Unlock()
	if len(packets) < 10 { // <0.2s 忽略
		return
	}
	ogg := buildOggOpus(packets)
	tr, err := m.transcribe(context.Background(), ogg)
	s.mu.Lock()
	if err != nil {
		s.transcripts = append(s.transcripts, Transcript{Time: time.Now(), Error: err.Error()})
		s.mu.Unlock()
		m.logger.Warn("通话 ASR 失败", zap.Error(err))
		return
	}
	text := strings.TrimSpace(tr.Text)
	if text != "" {
		s.transcripts = append(s.transcripts, Transcript{Time: time.Now(), Text: text, Backend: tr.Backend})
	}
	s.mu.Unlock()
	if text == "" {
		return
	}
	m.logger.Info("通话转写", zap.String("account", account), zap.String("text", text))
	if m.wake != nil {
		m.wake.Handle(context.Background(), wake.Event{
			Account: account, ChatID: peerID, SenderID: peerID, Sender: peer,
			Text: "[Telegram 通话转写] " + text + "（回复请用 call 工具 speak 播出）",
		})
	}
}

func (m *Manager) transcribe(ctx context.Context, ogg []byte) (*asr.Result, error) {
	cfg := m.asrCfg
	backend := cfg.Backend
	if m.cfg.ASRBackend != "" {
		backend = m.cfg.ASRBackend
	}
	tr, err := asr.New(asr.Config{
		Backend: backend, CLIPath: cfg.ResolveCLIPath(),
		ModelDir: cfg.ResolveModelDir(m.dataDir), FFmpegPath: cfg.FFmpegPath,
		NumThreads: cfg.NumThreads, APIKey: cfg.APIKey,
		Endpoint: cfg.Endpoint, Language: cfg.Language,
	})
	if err != nil {
		return nil, err
	}
	return tr.Transcribe(ctx, ogg, "audio/ogg")
}

// Speak 把文本（TTS）或音频文件注入当前通话。
func (m *Manager) Speak(ctx context.Context, account, text, audioPath string) error {
	m.mu.Lock()
	s, ok := m.sessions[account]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("账号 %s 没有通话", account)
	}
	s.mu.Lock()
	conn, state := s.conn, s.state
	if s.speaking {
		s.mu.Unlock()
		return fmt.Errorf("正在播出上一段语音")
	}
	s.speaking = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.speaking = false; s.mu.Unlock() }()
	if conn == nil || state != StateConnected {
		return fmt.Errorf("通话未接通（当前 %s）", state)
	}
	path := audioPath
	if text != "" {
		tmp, err := m.tts(ctx, text)
		if err != nil {
			return err
		}
		defer os.Remove(tmp)
		path = tmp
	}
	if path == "" {
		return fmt.Errorf("speak 需要 text 或 audio_path")
	}
	packets, err := m.encodeOpus(ctx, path)
	if err != nil {
		return err
	}
	track := conn.AudioTrack()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for _, p := range packets {
		s.mu.Lock()
		s.seq++
		s.timestamp += 960
		seq, ts := s.seq, s.timestamp
		s.mu.Unlock()
		pkt := &rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: ts, SSRC: conn.AudioSSRC()},
			Payload: p,
		}
		if err := track.WriteRTP(pkt); err != nil {
			return fmt.Errorf("写入通话音频失败: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	s.mu.Lock()
	s.addEventLocked("speak", text)
	s.mu.Unlock()
	return nil
}

func (m *Manager) ffmpeg() string {
	if m.cfg.FFmpegPath != "" {
		return m.cfg.FFmpegPath
	}
	if m.asrCfg.FFmpegPath != "" {
		return m.asrCfg.FFmpegPath
	}
	return "ffmpeg"
}

// encodeOpus 用 ffmpeg 把任意音频转成 Ogg Opus 并拆包。
func (m *Manager) encodeOpus(ctx context.Context, path string) ([][]byte, error) {
	cmd := exec.CommandContext(ctx, m.ffmpeg(), "-v", "error", "-i", path,
		"-ac", "1", "-ar", "48000", "-c:a", "libopus", "-b:a", "32k",
		"-frame_duration", "20", "-f", "ogg", "-")
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg 转 Opus 失败: %v %s", err, strings.TrimSpace(errBuf.String()))
	}
	return parseOggOpusPackets(out.Bytes())
}

// tts 把文本合成为音频文件，返回临时文件路径。
func (m *Manager) tts(ctx context.Context, text string) (string, error) {
	dir := filepath.Join(m.dataDir, "call-tts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	out := filepath.Join(dir, fmt.Sprintf("tts-%d.mp3", time.Now().UnixNano()))
	var cmd *exec.Cmd
	if m.cfg.TTSCommand != "" {
		line := strings.ReplaceAll(m.cfg.TTSCommand, "{text}", text)
		line = strings.ReplaceAll(line, "{out}", out)
		cmd = exec.CommandContext(ctx, "sh", "-c", line)
	} else {
		voice := m.cfg.TTSVoice
		if voice == "" {
			voice = "zh-CN-XiaoxiaoNeural"
		}
		bin, err := exec.LookPath("edge-tts")
		if err != nil {
			return "", fmt.Errorf("未找到 edge-tts，请安装或在配置 call.tts_command 指定 TTS 命令")
		}
		cmd = exec.CommandContext(ctx, bin, "--voice", voice, "--text", text, "--write-media", out)
	}
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("TTS 失败: %v %s", err, strings.TrimSpace(errBuf.String()))
	}
	return out, nil
}

// fallbackNotify 未接听/失败时发 ntfy 紧急推送（配置了才发）。
func (m *Manager) fallbackNotify(peer string, st State) {
	if m.cfg.NtfyURL == "" || m.cfg.NtfyTopic == "" {
		return
	}
	url := strings.TrimRight(m.cfg.NtfyURL, "/") + "/" + m.cfg.NtfyTopic
	body := fmt.Sprintf("Telegram 通话未接通（%s）：%s，请看手机。", st, peer)
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Priority", "5")
	req.Header.Set("Title", "通话叫醒")
	resp, err := m.http.Do(req)
	if err != nil {
		m.logger.Warn("ntfy 降级推送失败", zap.Error(err))
		return
	}
	resp.Body.Close()
}
