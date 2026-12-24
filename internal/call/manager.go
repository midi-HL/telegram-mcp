// Package call 实现 Telegram 1:1 语音通话（基于 gotd/td telegram/calls，
// tgcalls v2 + pion/webrtc），供 MCP call 工具使用：发起/接听/挂断、
// TTS 注入、对方语音 ASR 转写、转写唤醒 Agent、未接听 ntfy 降级推送。
package call

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/calls"
	"github.com/gotd/td/tg"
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
	Time       time.Time `json:"time"`
	Seq        int       `json:"seq,omitempty"`
	Incomplete bool      `json:"incomplete,omitempty"`
	Text       string    `json:"text"`
	Backend    string    `json:"backend,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// Event 是一条通话事件日志。
type Event struct {
	Time   time.Time `json:"time"`
	Kind   string    `json:"kind"`
	Detail string    `json:"detail,omitempty"`
}

// Status 是通话状态快照。
type Status struct {
	Account        string       `json:"account"`
	State          State        `json:"state"`
	Peer           string       `json:"peer,omitempty"`
	PeerID         int64        `json:"peer_id,omitempty"`
	StartedAt      *time.Time   `json:"started_at,omitempty"`
	ConnectedAt    *time.Time   `json:"connected_at,omitempty"`
	InPacketsTotal int64        `json:"in_packets_total"`
	TrackReceived  bool         `json:"track_received"`
	Transcripts    []Transcript `json:"transcripts,omitempty"`
	Events         []Event      `json:"events,omitempty"`
}

// CallRecord 是一通通话落盘到 dataDir/calls/ 的 JSON 记录。
type CallRecord struct {
	Account        string       `json:"account"`
	Peer           string       `json:"peer"`
	PeerID         int64        `json:"peer_id"`
	StartedAt      time.Time    `json:"started_at"`
	ConnectedAt    *time.Time   `json:"connected_at,omitempty"`
	EndedAt        *time.Time   `json:"ended_at,omitempty"`
	State          State        `json:"state"`
	Events         []Event      `json:"events,omitempty"`
	Transcripts    []Transcript `json:"transcripts,omitempty"`
	InPacketsTotal int64        `json:"in_packets_total"`
	TrackReceived  bool         `json:"track_received"`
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
	account string
	owner   *tgclient.Account
	ctx     context.Context
	mu      sync.Mutex
	current *attempt
	events  []Event
}

type attempt struct {
	client      *calls.Client
	conn        *calls.Conn
	incoming    *calls.IncomingCall
	input       tg.InputPhoneCall
	state       State
	peer        string
	peerID      int64
	startedAt   time.Time
	connectedAt time.Time
	transcripts []Transcript
	seq         uint16
	timestamp   uint32
	inPackets   [][]byte
	inTotal     int64
	trackSeen   bool
	speaking    bool
	segSeq      int
	history     []chatMsg
	speakMu     sync.Mutex
	echoUntil   time.Time
	outgoing    bool
	recordPath  string
	endedAt     time.Time
	events      []Event
	ctx         context.Context
	cancel      context.CancelFunc
	asrCtx      context.Context
	stopASR     context.CancelFunc
	timer       *time.Timer
	pending     []*tg.UpdatePhoneCallSignalingData
}

// New 创建通话管理器。wake 可为 nil。
func New(cfg config.Call, asrCfg config.ASR, dataDir string, logger *zap.Logger, wakeEngine *wake.Engine) *Manager {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Manager{
		cfg: cfg, asrCfg: asrCfg, dataDir: dataDir, logger: logger,
		wake: wakeEngine, http: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		sessions: make(map[string]*session),
	}
}

func (m *Manager) ringTimeout() time.Duration {
	if m.cfg.RingTimeoutSec > 0 && int64(m.cfg.RingTimeoutSec) <= (1<<63-1)/int64(time.Second) {
		return time.Duration(m.cfg.RingTimeoutSec) * time.Second
	}
	return 60 * time.Second
}

func (m *Manager) segmentDur() time.Duration {
	if m.cfg.SegmentSec > 0 && m.cfg.SegmentSec <= 30 {
		return time.Duration(m.cfg.SegmentSec) * time.Second
	}
	return 5 * time.Second
}

func (m *Manager) Register(acc *tgclient.Account) {
	dispatcher := acc.Dispatcher()
	dispatcher.OnPhoneCall(func(ctx context.Context, _ tg.Entities, update *tg.UpdatePhoneCall) error {
		m.logger.Info("收到通话更新", zap.String("account", acc.Name), zap.String("type", fmt.Sprintf("%T", update.PhoneCall)))
		if sess := m.lookup(acc.Name, acc); sess != nil {
			return m.handleUpdate(ctx, sess, update)
		}
		m.logger.Warn("通话更新无活跃 session，已忽略", zap.String("account", acc.Name))
		return nil
	})
	dispatcher.OnPhoneCallSignalingData(func(ctx context.Context, _ tg.Entities, update *tg.UpdatePhoneCallSignalingData) error {
		sess := m.lookup(acc.Name, acc)
		if sess == nil {
			return nil
		}
		sess.mu.Lock()
		active := sess.current
		if active == nil || active.ctx.Err() != nil || active.input.ID != update.PhoneCallID {
			sess.mu.Unlock()
			return nil
		}
		if active.conn == nil {
			if active.incoming == nil && len(active.pending) < 64 && len(update.Data) <= 65536 {
				copied := *update
				copied.Data = bytes.Clone(update.Data)
				active.pending = append(active.pending, &copied)
			}
			sess.mu.Unlock()
			return nil
		}
		sess.mu.Unlock()
		return active.client.HandleSignalingData(ctx, update)
	})
}

func (m *Manager) Activate(ctx context.Context, acc *tgclient.Account) {
	sess := &session{account: acc.Name, owner: acc, ctx: ctx}
	m.mu.Lock()
	previous := m.sessions[acc.Name]
	m.sessions[acc.Name] = sess
	m.mu.Unlock()
	if previous != nil {
		m.retire(previous)
	}
	context.AfterFunc(ctx, func() { m.retire(sess) })
	// Telegram 只把来电推送给在线设备；gotd 会话默认离线时手机响铃但本端收不到
	// UpdatePhoneCall。保持在线状态心跳。
	go func() {
		setOnline := func() {
			if acc.API() == nil {
				return
			}
			_, err := acc.API().AccountUpdateStatus(ctx, false)
			if err != nil && ctx.Err() == nil {
				m.logger.Warn("设置在线状态失败", zap.String("account", acc.Name), zap.Error(err))
			}
		}
		setOnline()
		t := time.NewTicker(60 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				setOnline()
			}
		}
	}()
}

func (m *Manager) retire(sess *session) {
	m.mu.Lock()
	if m.sessions[sess.account] == sess {
		delete(m.sessions, sess.account)
	}
	m.mu.Unlock()
	sess.mu.Lock()
	active := sess.current
	if active != nil {
		active.stopASR()
	}
	sess.mu.Unlock()
	if active != nil {
		_ = m.finish(sess, active, StateEnded, false)
	}
}

func (m *Manager) lookup(account string, owner *tgclient.Account) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess := m.sessions[account]
	if sess == nil || sess.ctx.Err() != nil || (owner != nil && sess.owner != owner) {
		return nil
	}
	return sess
}

func (s *session) addEventLocked(kind, detail string) {
	ev := Event{Time: time.Now(), Kind: kind, Detail: detail}
	s.events = append(s.events, ev)
	if len(s.events) > 100 {
		s.events = s.events[len(s.events)-100:]
	}
	if s.current != nil {
		s.current.events = append(s.current.events, ev)
		if len(s.current.events) > 100 {
			s.current.events = s.current.events[len(s.current.events)-100:]
		}
	}
}

func (m *Manager) beginLocked(sess *session, state State, peer string, peerID int64) *attempt {
	if old := sess.current; old != nil {
		if old.ctx.Err() == nil {
			return nil
		}
		old.stopASR()
	}
	if sess.ctx.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithCancel(sess.ctx)
	asrCtx, stopASR := context.WithCancel(sess.ctx)
	active := &attempt{ctx: ctx, cancel: cancel, asrCtx: asrCtx, stopASR: stopASR, state: state, peer: peer, peerID: peerID, startedAt: time.Now(), outgoing: state == StateDialing, seq: uint16(rand.Intn(60000)), timestamp: rand.Uint32()}
	active.recordPath = filepath.Join(m.dataDir, "calls", recordName(sess.account, active.startedAt))
	sess.current = active
	active.timer = time.AfterFunc(m.ringTimeout(), func() { _ = m.finish(sess, active, StateTimeout, true) })
	return active
}

func (m *Manager) handleUpdate(ctx context.Context, sess *session, update *tg.UpdatePhoneCall) error {
	if update.PhoneCall == nil {
		return nil
	}
	sess.mu.Lock()
	if request, ok := update.PhoneCall.(*tg.PhoneCallRequested); ok {
		active := m.beginLocked(sess, StateRinging, fmt.Sprint(request.AdminID), request.AdminID)
		if active == nil {
			sess.mu.Unlock()
			return nil
		}
		active.input = tg.InputPhoneCall{ID: request.ID, AccessHash: request.AccessHash}
		api := sess.owner.API()
		var inv tg.Invoker
		if api != nil {
			inv = api.Invoker()
		}
		active.client = calls.NewClient(tg.NewClient(dialInvoker{inv, sess, active}), calls.Options{Logger: newGotdLogger(m.logger)})
		active.client.OnIncoming(func(in *calls.IncomingCall) { active.incoming = in })
		err := active.client.Handle(ctx, update)
		sess.addEventLocked("incoming", "收到来电")
		sess.mu.Unlock()
		if err != nil {
			_ = m.finish(sess, active, StateFailed, false)
			return err
		}
		if m.cfg.AutoAnswer {
			go func() {
				if err := m.answer(active.ctx, sess, active); err != nil && sess.ctx.Err() == nil {
					m.logger.Warn("自动接听未完成", zap.String("account", sess.account))
				}
			}()
		}
		return nil
	}
	active := sess.current
	if active == nil || active.ctx.Err() != nil || active.input.ID != update.PhoneCall.GetID() {
		sess.mu.Unlock()
		return nil
	}
	state := active.state
	sess.mu.Unlock()
	if _, ok := update.PhoneCall.(*tg.PhoneCallDiscarded); ok {
		terminal := StateEnded
		if state != StateConnected {
			terminal = StateDeclined
		}
		return m.finish(sess, active, terminal, false)
	}
	return active.client.Handle(ctx, update)
}

type dialInvoker struct {
	tg.Invoker
	sess   *session
	active *attempt
}

func (dial dialInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	switch req := input.(type) {
	case *tg.PhoneRequestCallRequest:
		req.Protocol.SetUDPReflector(false)
	case *tg.PhoneAcceptCallRequest:
		req.Protocol.SetUDPReflector(false)
	}
	if err := dial.Invoker.Invoke(ctx, input, output); err != nil {
		return err
	}
	if _, ok := input.(*tg.PhoneRequestCallRequest); ok {
		if result, ok := output.(*tg.PhonePhoneCall); ok {
			if waiting, ok := result.PhoneCall.(*tg.PhoneCallWaiting); ok {
				peer := tg.InputPhoneCall{ID: waiting.ID, AccessHash: waiting.AccessHash}
				dial.sess.mu.Lock()
				ended := dial.active.ctx.Err() != nil
				dial.active.input = peer
				dial.sess.mu.Unlock()
				if ended {
					_ = discard(dial.sess, peer, false)
				}
			}
		}
	}
	return nil
}

func discard(sess *session, peer tg.InputPhoneCall, busy bool) error {
	ctx, cancel := context.WithTimeout(sess.ctx, 10*time.Second)
	defer cancel()
	var reason tg.PhoneCallDiscardReasonClass = &tg.PhoneCallDiscardReasonHangup{}
	if busy {
		reason = &tg.PhoneCallDiscardReasonBusy{}
	}
	_, err := sess.owner.API().PhoneDiscardCall(ctx, &tg.PhoneDiscardCallRequest{Peer: peer, Reason: reason})
	if err != nil {
		return fmt.Errorf("Telegram 挂断请求失败")
	}
	return nil
}

func (m *Manager) finish(sess *session, active *attempt, state State, send bool) error {
	sess.mu.Lock()
	if sess.current != active || !activeCall(active.state) || (state == StateTimeout && active.state == StateConnected) {
		sess.mu.Unlock()
		return nil
	}
	wasConnected := active.state == StateConnected
	if state == StateDeclined && wasConnected {
		state = StateEnded
	}
	busy := active.incoming != nil
	peer, conn := active.input, active.conn
	active.state = state
	active.endedAt = time.Now()
	active.timer.Stop()
	active.cancel()
	active.incoming, active.conn, active.pending = nil, nil, nil
	sess.addEventLocked(string(state), "")
	sess.mu.Unlock()
	m.writeRecord(sess, active)
	if conn != nil {
		go func() {
			if err := conn.Close(); err != nil {
				m.logger.Warn("关闭通话媒体失败")
			}
		}()
	}
	if active.outgoing && !wasConnected && (state == StateTimeout || state == StateFailed || state == StateDeclined) && sess.ctx.Err() == nil {
		go m.notify(sess.ctx, active.peer, state)
	}
	if send && peer.ID != 0 && sess.ctx.Err() == nil {
		return discard(sess, peer, busy)
	}
	return nil
}

func activeCall(state State) bool {
	return state == StateDialing || state == StateRinging || state == StateConnected
}

func (m *Manager) Start(ctx context.Context, acc *tgclient.Account, account string, user tg.InputUserClass, peerLabel string, peerID int64) (*Status, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sess := m.lookup(account, acc)
	if sess == nil || acc == nil || acc.API() == nil {
		return nil, fmt.Errorf("账号 %s 通话服务尚未就绪", account)
	}
	sess.mu.Lock()
	active := m.beginLocked(sess, StateDialing, peerLabel, peerID)
	if active == nil {
		sess.mu.Unlock()
		return nil, fmt.Errorf("账号 %s 已有通话进行中，先 hangup", account)
	}
	active.client = calls.NewClient(tg.NewClient(dialInvoker{acc.API().Invoker(), sess, active}), calls.Options{Logger: newGotdLogger(m.logger)})
	sess.addEventLocked("dialing", peerLabel)
	status := sess.snapshotLocked()
	sess.mu.Unlock()
	go func() {
		if active.ctx.Err() != nil {
			return
		}
		conn, err := active.client.Request(active.ctx, user)
		if err != nil {
			_ = m.finish(sess, active, StateFailed, true)
			return
		}
		m.attachConn(sess, active, conn)
	}()
	return status, nil
}

func (m *Manager) Answer(ctx context.Context, acc *tgclient.Account, account string) error {
	sess := m.lookup(account, acc)
	if sess == nil {
		return fmt.Errorf("账号 %s 当前没有待接听来电", account)
	}
	sess.mu.Lock()
	active := sess.current
	sess.mu.Unlock()
	return m.answer(ctx, sess, active)
}

func (m *Manager) answer(ctx context.Context, sess *session, active *attempt) error {
	sess.mu.Lock()
	if active == nil || active != sess.current || active.incoming == nil || active.ctx.Err() != nil {
		sess.mu.Unlock()
		return fmt.Errorf("账号 %s 当前没有待接听来电", sess.account)
	}
	incoming := active.incoming
	active.incoming = nil
	sess.mu.Unlock()
	acceptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(active.ctx, cancel)
	defer stop()
	conn, err := incoming.Accept(acceptCtx)
	if err != nil {
		_ = m.finish(sess, active, StateFailed, true)
		return fmt.Errorf("接听失败或来电已结束")
	}
	if !m.attachConn(sess, active, conn) {
		return fmt.Errorf("来电已结束")
	}
	return nil
}

func (m *Manager) Hangup(ctx context.Context, acc *tgclient.Account, account string) error {
	sess := m.lookup(account, acc)
	if sess == nil {
		return nil
	}
	sess.mu.Lock()
	active := sess.current
	if active == nil || !activeCall(active.state) {
		if active != nil {
			active.state = StateIdle
		}
		sess.mu.Unlock()
		return nil
	}
	sess.mu.Unlock()
	return m.finish(sess, active, StateEnded, true)
}

func (m *Manager) Status(account string) *Status {
	sess := m.lookup(account, nil)
	if sess == nil {
		return &Status{Account: account, State: StateIdle}
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.snapshotLocked()
}

func (s *session) snapshotLocked() *Status {
	status := &Status{Account: s.account, State: StateIdle, Events: append([]Event(nil), s.events...)}
	if active := s.current; active != nil {
		started, connected := active.startedAt, active.connectedAt
		status.State, status.Peer, status.PeerID, status.StartedAt = active.state, active.peer, active.peerID, &started
		if !connected.IsZero() {
			status.ConnectedAt = &connected
		}
		status.Transcripts = append([]Transcript(nil), active.transcripts...)
		status.InPacketsTotal = active.inTotal
		status.TrackReceived = active.trackSeen
	}
	return status
}

// writeRecord 把当前通话快照写入 dataDir/calls/，失败只记日志。
func (m *Manager) writeRecord(sess *session, active *attempt) {
	if active == nil || active.recordPath == "" {
		return
	}
	sess.mu.Lock()
	rec := CallRecord{
		Account:        sess.account,
		Peer:           active.peer,
		PeerID:         active.peerID,
		StartedAt:      active.startedAt,
		State:          active.state,
		Events:         append([]Event(nil), active.events...),
		Transcripts:    append([]Transcript(nil), active.transcripts...),
		InPacketsTotal: active.inTotal,
		TrackReceived:  active.trackSeen,
	}
	if !active.connectedAt.IsZero() {
		connected := active.connectedAt
		rec.ConnectedAt = &connected
	}
	if !active.endedAt.IsZero() {
		ended := active.endedAt
		rec.EndedAt = &ended
	}
	path := active.recordPath
	sess.mu.Unlock()
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		m.logger.Warn("通话记录编码失败", zap.String("account", sess.account), zap.Error(err))
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		m.logger.Warn("创建通话记录目录失败", zap.String("account", sess.account), zap.Error(err))
		return
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		m.logger.Warn("打开通话记录文件失败", zap.String("account", sess.account), zap.Error(err))
		return
	}
	_, werr := file.Write(data)
	cerr := file.Close()
	if werr != nil || cerr != nil {
		m.logger.Warn("写入通话记录失败", zap.String("account", sess.account), zap.Error(werr))
	}
}

// recordName 以 时间+账号 生成唯一文件名，避免不同通话互相覆盖。
func recordName(account string, started time.Time) string {
	var b strings.Builder
	for _, r := range account {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	name := b.String()
	if name == "" {
		name = "unknown"
	}
	return started.Format("20060102-150405.000000000") + "_" + name + ".json"
}

func (m *Manager) attachConn(sess *session, active *attempt, conn *calls.Conn) bool {
	conn.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if track == nil {
			return
		}
		sess.mu.Lock()
		active.trackSeen = true
		sess.mu.Unlock()
		m.logger.Info("收到远端音轨", zap.String("account", sess.account),
			zap.String("kind", track.Kind().String()), zap.Uint32("ssrc", uint32(track.SSRC())))
		if track.Kind() == webrtc.RTPCodecTypeAudio {
			go m.readIncoming(sess, active, track)
		}
	})
	conn.OnDisconnected(func() { go m.disconnected(sess, active) })
	sess.mu.Lock()
	if sess.current != active || active.ctx.Err() != nil {
		sess.mu.Unlock()
		_ = conn.Close()
		return false
	}
	active.conn = conn
	pending := active.pending
	active.pending = nil
	sess.mu.Unlock()
	if conn.State() == "closed" {
		m.disconnected(sess, active)
		return false
	}
	conn.OnConnected(func() {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		if sess.current != active || active.ctx.Err() != nil || active.state == StateConnected {
			return
		}
		active.timer.Stop()
		active.state = StateConnected
		active.connectedAt = time.Now()
		sess.addEventLocked("connected", active.peer)
		go m.segmentTicker(sess, active)
		go m.keepaliveRTP(sess, active)
		go m.greeting(sess, active)
	})
	for _, update := range pending {
		if active.ctx.Err() != nil {
			return false
		}
		if err := active.client.HandleSignalingData(active.ctx, update); err != nil {
			_ = m.finish(sess, active, StateFailed, true)
			return false
		}
	}
	return active.ctx.Err() == nil
}

func (m *Manager) disconnected(sess *session, active *attempt) {
	sess.mu.Lock()
	state := StateEnded
	if active.state != StateConnected {
		state = StateFailed
	}
	sess.mu.Unlock()
	_ = m.finish(sess, active, state, true)
}

func (m *Manager) segmentTicker(sess *session, active *attempt) {
	ticker := time.NewTicker(min(m.segmentDur(), 30*time.Second))
	defer ticker.Stop()
	defer active.stopASR()
	for {
		select {
		case <-active.ctx.Done():
			m.flushSegment(sess, active, true)
			return
		case <-ticker.C:
			m.flushSegment(sess, active, false)
		}
	}
}

func (m *Manager) readIncoming(sess *session, active *attempt, track *webrtc.TrackRemote) {
	stop := context.AfterFunc(active.ctx, func() { _ = track.SetReadDeadline(time.Now()) })
	defer stop()
	for active.ctx.Err() == nil {
		packet, _, err := track.ReadRTP()
		if err != nil {
			if active.ctx.Err() == nil {
				m.logger.Warn("读取远端 RTP 失败", zap.String("account", sess.account), zap.Error(err))
			}
			return
		}
		sess.mu.Lock()
		active.inTotal++
		first := active.inTotal == 1
		sess.mu.Unlock()
		if first {
			m.logger.Info("收到远端首个 RTP 包", zap.String("account", sess.account), zap.Int("payload", len(packet.Payload)))
		}
		if len(packet.Payload) == 0 || len(packet.Payload) > 1500 {
			continue
		}
		sess.mu.Lock()
		if time.Now().Before(active.echoUntil) {
			sess.mu.Unlock()
			continue
		}
		if active.ctx.Err() == nil && len(active.inPackets) < 1500 {
			active.inPackets = append(active.inPackets, bytes.Clone(packet.Payload))
		}
		sess.mu.Unlock()
	}
}

func (m *Manager) flushSegment(sess *session, active *attempt, final bool) {
	sess.mu.Lock()
	packets := active.inPackets
	active.inPackets = nil
	active.segSeq++
	seq := active.segSeq
	sess.mu.Unlock()
	stat := analyzeSegment(packets)
	m.logger.Info("通话分段", zap.String("account", sess.account), zap.Int("seq", seq),
		zap.Int("packets", len(packets)), zap.Int("有效包数", stat.Valid), zap.Bool("final", final))
	if active.asrCtx.Err() != nil {
		return
	}
	if !stat.speech() {
		m.logger.Info("通话分段静音跳过ASR", zap.String("account", sess.account), zap.Int("seq", seq),
			zap.Int("packets", stat.Packets), zap.Int("有效包数", stat.Valid),
			zap.Float64("有效字节占比", stat.ratio()))
		return
	}
	ctx, cancel := context.WithTimeout(active.asrCtx, 120*time.Second)
	defer cancel()
	start := time.Now()
	result, err := m.transcribe(ctx, buildOggOpus(packets))
	sess.mu.Lock()
	if sess.current != active || active.asrCtx.Err() != nil {
		sess.mu.Unlock()
		return
	}
	transcript := Transcript{Time: time.Now(), Seq: seq, Incomplete: !final}
	if err != nil || result == nil {
		transcript.Error = "通话 ASR 失败"
		m.logger.Warn("通话 ASR 失败", zap.String("account", sess.account), zap.Int("seq", seq), zap.Error(err))
	} else {
		transcript.Text = strings.TrimSpace(result.Text)
		transcript.Backend = result.Backend
	}
	m.logger.Info("通话转写", zap.String("account", sess.account), zap.Int("seq", seq),
		zap.Duration("asr_dur", time.Since(start)), zap.String("text", truncateRunes(transcript.Text, 80)))
	if transcript.Text != "" || transcript.Error != "" {
		if len(active.transcripts) >= 100 {
			active.transcripts = active.transcripts[1:]
		}
		active.transcripts = append(active.transcripts, transcript)
	}
	sess.mu.Unlock()
	m.writeRecord(sess, active)
	if transcript.Text == "" {
		return
	}
	if m.wake != nil && ctx.Err() == nil {
		mark := "不完整，后续还有"
		if final {
			mark = "完整"
		}
		m.wake.Handle(ctx, wake.Event{Account: sess.account, ChatID: active.peerID, SenderID: active.peerID, Sender: active.peer,
			Text: fmt.Sprintf("[Telegram 通话转写 第%d段/%s] %s（回复请用 call 工具 speak 播出）", seq, mark, transcript.Text)})
	}
	go m.autoReplySegment(sess, active, seq, transcript.Text, final)
}

func (m *Manager) transcribe(ctx context.Context, ogg []byte) (*asr.Result, error) {
	cfg := m.asrCfg
	backend := cfg.Backend
	if m.cfg.ASRBackend != "" {
		backend = m.cfg.ASRBackend
	}
	tr, err := asr.New(asr.Config{
		Backend: backend, CLIPath: cfg.ResolveCLIPath(),
		ModelDir: cfg.ResolveModelDir(m.dataDir), FFmpegPath: m.ffmpeg(),
		NumThreads: cfg.NumThreads, APIKey: cfg.APIKey,
		Endpoint: cfg.Endpoint, Language: cfg.Language, Model: cfg.Model,
	})
	if err != nil {
		return nil, err
	}
	return tr.Transcribe(ctx, ogg, "audio/ogg")
}

// Speak 把文本（TTS）或音频文件注入当前通话。
func (m *Manager) Speak(ctx context.Context, account, text, audioPath string) error {
	sess := m.lookup(account, nil)
	if sess == nil {
		return fmt.Errorf("账号 %s 没有通话", account)
	}
	sess.mu.Lock()
	active := sess.current
	if active == nil || active.state != StateConnected || active.conn == nil || active.ctx.Err() != nil {
		sess.mu.Unlock()
		return fmt.Errorf("通话未接通")
	}
	conn := active.conn
	sess.mu.Unlock()
	active.speakMu.Lock()
	defer active.speakMu.Unlock()
	sess.mu.Lock()
	active.speaking = true
	active.echoUntil = time.Now().Add(2 * time.Minute)
	sess.mu.Unlock()
	defer func() {
		sess.mu.Lock()
		active.speaking = false
		active.echoUntil = time.Now().Add(1 * time.Second)
		active.inPackets = nil
		sess.mu.Unlock()
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(active.ctx, cancel)
	defer stop()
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
	if track == nil {
		return fmt.Errorf("通话音轨不可用")
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for _, payload := range packets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := active.ctx.Err(); err != nil {
			return err
		}
		packet := active.nextRTPPacket(conn.AudioSSRC(), payload)
		if err := track.WriteRTP(packet); err != nil {
			return fmt.Errorf("写入通话音频失败")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if err := active.ctx.Err(); err != nil {
		return err
	}
	sess.addEventLocked("speak", "")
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
	if path == "" || (!filepath.IsAbs(path) && !filepath.IsLocal(path)) || strings.HasPrefix(path, "//") || filepath.VolumeName(path) != "" && strings.HasPrefix(filepath.VolumeName(path), `\\`) {
		return nil, fmt.Errorf("音频路径必须是本地文件路径")
	}
	if parsed, err := url.Parse(path); err == nil && parsed.Scheme != "" && filepath.VolumeName(path) == "" {
		return nil, fmt.Errorf("音频路径必须是本地文件路径")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("音频文件不可用")
	}
	var file *os.File
	if filepath.IsAbs(path) {
		file, err = os.Open(path)
	} else {
		file, err = os.OpenInRoot(".", path)
	}
	if err != nil {
		return nil, fmt.Errorf("打开音频文件失败")
	}
	defer file.Close()
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return nil, fmt.Errorf("音频文件已变化")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.ffmpeg(), "-nostdin", "-v", "error", "-protocol_whitelist", "pipe", "-i", "pipe:0", "-map", "0:a:0", "-ac", "1", "-ar", "48000", "-c:a", "libopus", "-b:a", "32k", "-frame_duration", "20", "-f", "ogg", "pipe:1")
	cmd.Stdin = file
	cmd.WaitDelay = 2 * time.Second
	out := &opusBuffer{}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("ffmpeg 转 Opus 失败（请检查格式和长度）")
	}
	return parseOggOpusPackets(out.data.Bytes())
}

type opusBuffer struct{ data bytes.Buffer }

func (out *opusBuffer) Write(data []byte) (int, error) {
	if out.data.Len()+len(data) > 16<<20 {
		return 0, fmt.Errorf("Opus 输出过大")
	}
	return out.data.Write(data)
}

func ttsTemplate(template string) string {
	return strings.NewReplacer(`"{text}"`, `"${1}"`, `'{text}'`, `"${1}"`, `{text}`, `"${1}"`, `"{out}"`, `"${2}"`, `'{out}'`, `"${2}"`, `{out}`, `"${2}"`).Replace(template)
}

func (m *Manager) tts(ctx context.Context, text string) (string, error) {
	dir := filepath.Join(m.dataDir, "call-tts")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("创建 TTS 目录失败")
	}
	file, err := os.CreateTemp(dir, "tts-*.mp3")
	if err != nil {
		return "", fmt.Errorf("创建 TTS 临时文件失败")
	}
	out := file.Name()
	success := false
	defer func() {
		if !success {
			_ = os.Remove(out)
		}
	}()
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("关闭 TTS 临时文件失败")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if m.cfg.TTSURL != "" && m.cfg.TTSCommand == "" {
		if err := m.ttsViaURL(ctx, text, out); err == nil {
			if info, err := os.Lstat(out); err == nil && info.Size() > 0 {
				success = true
				return out, nil
			}
		} else {
			m.logger.Warn("ncp-tts 失败，回退 edge-tts", zap.Error(err))
		}
	}
	var cmd *exec.Cmd
	if m.cfg.TTSCommand != "" {
		cmd = exec.CommandContext(ctx, "sh", "-c", ttsTemplate(m.cfg.TTSCommand), "tts", text, out)
	} else {
		voice := m.cfg.TTSVoice
		if voice == "" {
			voice = "zh-CN-XiaoxiaoNeural"
		}
		binary, err := exec.LookPath("edge-tts")
		if err != nil {
			return "", fmt.Errorf("未找到 edge-tts，请安装或在配置 call.tts_command 指定 TTS 命令")
		}
		cmd = exec.CommandContext(ctx, binary, "--voice", voice, "--text="+text, "--write-media", out)
	}
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("TTS 失败，请检查配置")
	}
	info, err := os.Lstat(out)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", fmt.Errorf("TTS 未生成音频文件")
	}
	success = true
	return out, nil
}

func (m *Manager) notify(ctx context.Context, peer string, st State) {
	if m.cfg.NtfyURL == "" || m.cfg.NtfyTopic == "" {
		return
	}
	base, err := url.Parse(m.cfg.NtfyURL)
	topic := m.cfg.NtfyTopic
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" || base.User != nil || base.Fragment != "" || topic == "." || topic == ".." || strings.ContainsAny(topic, `/\?#%`) {
		m.logger.Warn("ntfy 配置无效")
		return
	}
	body := fmt.Sprintf("Telegram 通话未接通（%s）：%s，请看手机。", st, peer)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base.JoinPath(topic).String(), strings.NewReader(body))
	if err != nil {
		m.logger.Warn("创建 ntfy 请求失败")
		return
	}
	req.Header.Set("Priority", "5")
	req.Header.Set("Title", "通话叫醒")
	resp, err := m.http.Do(req)
	if err != nil {
		m.logger.Warn("ntfy 降级推送失败")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		m.logger.Warn("ntfy 降级推送未成功", zap.Int("status", resp.StatusCode))
	}
}
