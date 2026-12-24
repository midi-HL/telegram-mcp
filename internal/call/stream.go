package call

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"go.uber.org/zap"
)

type chatMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

const defaultReplyPrompt = "你正在和用户打电话。对方的话是每5秒一段的语音转写，可能不完整。若对方明显还没说完，只回复 [WAIT]。否则用口语化中文简短回复，1到2句话，不要解释，不要思考过程，直接说要说的话。"

// autoReplySegment 把一段转写送 LLM，回复立即 TTS 播出。
func (m *Manager) autoReplySegment(sess *session, active *attempt, seq int, text string, final bool) {
	cfg := m.cfg.AutoReply
	if !cfg.Enabled || cfg.Endpoint == "" || cfg.Model == "" {
		return
	}
	sess.mu.Lock()
	active.history = append(active.history, chatMsg{Role: "user", Content: text})
	history := append([]chatMsg(nil), active.history...)
	sess.mu.Unlock()

	system := cfg.SystemPrompt
	if system == "" {
		system = defaultReplyPrompt
	}
	msgs := append([]chatMsg{{Role: "system", Content: system}}, history...)
	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 300
	}
	body, _ := json.Marshal(map[string]any{
		"model": cfg.Model, "messages": msgs,
		"max_tokens": maxTokens, "temperature": 0.7,
	})
	ctx, cancel := context.WithTimeout(active.ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Endpoint, bytes.NewReader(body))
	if err != nil {
		m.logger.Warn("自动回复请求创建失败", zap.Error(err))
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	start := time.Now()
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		m.logger.Warn("自动回复 LLM 失败", zap.Error(err))
		return
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		m.logger.Warn("自动回复 LLM 非2xx", zap.Int("status", resp.StatusCode))
		return
	}
	var out struct {
		Choices []struct {
			Message chatMsg `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &out); err != nil || len(out.Choices) == 0 {
		m.logger.Warn("自动回复 LLM 解析失败", zap.Error(err))
		return
	}
	reply := strings.TrimSpace(out.Choices[0].Message.Content)
	m.logger.Info("自动回复", zap.String("account", sess.account), zap.Int("seq", seq),
		zap.Duration("llm_dur", time.Since(start)), zap.String("reply", truncateRunes(reply, 80)))
	if reply == "" || strings.Contains(reply, "[WAIT]") {
		return
	}
	sess.mu.Lock()
	active.history = append(active.history, chatMsg{Role: "assistant", Content: reply})
	active.transcripts = append(active.transcripts, Transcript{Time: time.Now(), Text: "[回复] " + reply, Seq: seq})
	sess.mu.Unlock()
	m.writeRecord(sess, active)
	if err := m.Speak(active.ctx, sess.account, reply, ""); err != nil {
		m.logger.Warn("自动回复播出失败", zap.Error(err))
	}
}

// ttsViaURL 用 ncp-tts HTTP API（OpenAI 兼容 /v1/audio/speech）合成到 out。
func (m *Manager) ttsViaURL(ctx context.Context, text, out string) error {
	voice := m.cfg.TTSVoice
	if voice == "" {
		voice = "zh-CN-XiaoxiaoNeural"
	}
	body, _ := json.Marshal(map[string]any{"model": "tts-1", "input": text, "voice": voice})
	url := strings.TrimRight(m.cfg.TTSURL, "/") + "/v1/audio/speech"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ncp-tts status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil || len(data) == 0 {
		return fmt.Errorf("ncp-tts 空音频")
	}
	return os.WriteFile(out, data, 0600)
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
