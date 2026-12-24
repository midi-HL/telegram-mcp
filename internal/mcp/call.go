package mcp

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/gotd/td/tg"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/midi-HL/telegram-mcp/internal/call"
)

// CallInput 是 call 工具的输入。
type CallInput struct {
	// Action: start / answer / hangup / status / speak / listen
	Action string `json:"action" jsonschema:"start|answer|hangup|status|speak|listen"`
	// Chat 是通话对方（@username 或数字用户 ID），start 时必填。
	Chat string `json:"chat,omitempty" jsonschema:"peer @username or numeric user id"`
	// Account 是使用的账号名，空则默认账号。
	Account string `json:"account,omitempty"`
	// Text 是 speak 要 TTS 播出的文本。
	Text string `json:"text,omitempty"`
	// AudioPath 是 speak 要播出的音频文件路径（与 Text 二选一）。
	AudioPath string `json:"audio_path,omitempty"`
}

// CallOutput 是 call 工具的输出。
type CallOutput struct {
	Action  string       `json:"action"`
	OK      bool         `json:"ok"`
	Message string       `json:"message,omitempty"`
	Status  *call.Status `json:"status,omitempty"`
}

func registerCallTools(s *mcp.Server, deps *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "call",
		Description: "Telegram 语音通话：start 发起（chat=@username或用户ID）/ answer 接听 / hangup 挂断 / status 状态与转写 / speak TTS或音频注入通话 / listen 取对方语音转写。对方说话自动 ASR 转写并经 wake 唤醒 Agent。",
		Annotations: &mcp.ToolAnnotations{Title: "语音通话", ReadOnlyHint: false},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in CallInput) (*mcp.CallToolResult, CallOutput, error) {
		return handleCall(ctx, deps, in)
	})
}

func handleCall(ctx context.Context, deps *Deps, in CallInput) (*mcp.CallToolResult, CallOutput, error) {
	out := CallOutput{Action: in.Action}
	if deps.Call == nil {
		out.Message = "通话功能未启用（配置 call.enabled=false）"
		return nil, out, nil
	}
	acc, account, err := deps.Account(in.Account)
	if err != nil {
		out.Message = err.Error()
		return nil, out, nil
	}
	switch in.Action {
	case "", "status", "listen":
		out.Action = in.Action
		if out.Action == "" {
			out.Action = "status"
		}
		out.OK = true
		out.Status = deps.Call.Status(account)
	case "start":
		if strings.TrimSpace(in.Chat) == "" {
			out.Message = "start 需要 chat（@username 或数字用户 ID）"
			return nil, out, nil
		}
		user, peerID, err := resolveInputUser(ctx, deps, account, in.Chat)
		if err != nil {
			out.Message = err.Error()
			return nil, out, nil
		}
		st, err := deps.Call.Start(ctx, acc, account, user, in.Chat, peerID)
		out.Status = st
		if err != nil {
			out.Message = err.Error()
			return nil, out, nil
		}
		out.OK = true
		out.Message = fmt.Sprintf("已向 %s 拨号，接通后用 speak 说话、listen 取转写（status 查状态）", in.Chat)
	case "answer":
		if err := deps.Call.Answer(ctx, acc, account); err != nil {
			out.Message = err.Error()
			return nil, out, nil
		}
		out.OK = true
		out.Status = deps.Call.Status(account)
		out.Message = "已接听"
	case "hangup":
		if err := deps.Call.Hangup(ctx, acc, account); err != nil {
			out.Message = err.Error()
			return nil, out, nil
		}
		out.OK = true
		out.Status = deps.Call.Status(account)
		out.Message = "已挂断"
	case "speak":
		if in.Text == "" && in.AudioPath == "" {
			out.Message = "speak 需要 text 或 audio_path"
			return nil, out, nil
		}
		if err := deps.Call.Speak(ctx, account, in.Text, in.AudioPath); err != nil {
			out.Message = err.Error()
			return nil, out, nil
		}
		out.OK = true
		out.Status = deps.Call.Status(account)
		out.Message = "已播出"
	default:
		out.Message = fmt.Sprintf("未知 action %q（start/answer/hangup/status/speak/listen）", in.Action)
	}
	return nil, out, nil
}

// resolveInputUser 把 @username/数字 ID 解析为 InputUser。
func resolveInputUser(ctx context.Context, deps *Deps, account, chat string) (tg.InputUserClass, int64, error) {
	resolver, err := deps.Resolver(account)
	if err != nil {
		return nil, 0, err
	}
	peer, err := resolver.Resolve(ctx, chat)
	if err != nil {
		return nil, 0, fmt.Errorf("解析对方 %q 失败: %w", chat, err)
	}
	switch p := peer.(type) {
	case *tg.InputPeerUser:
		return &tg.InputUser{UserID: p.UserID, AccessHash: p.AccessHash}, p.UserID, nil
	case *tg.InputPeerSelf:
		acc, _, err := deps.Account(account)
		if err != nil {
			return nil, 0, err
		}
		self := acc.Self()
		if self == nil {
			return nil, 0, fmt.Errorf("账号 %q 尚未就绪", account)
		}
		return &tg.InputUser{UserID: self.ID, AccessHash: self.AccessHash}, self.ID, nil
	default:
		if id, err := strconv.ParseInt(strings.TrimSpace(chat), 10, 64); err == nil {
			return nil, id, fmt.Errorf("对方 %d 不是用户（通话只能打给用户）", id)
		}
		return nil, 0, fmt.Errorf("对方 %q 不是用户（通话只能打给用户）", chat)
	}
}
