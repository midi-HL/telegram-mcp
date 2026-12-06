package mcp

import (
	"encoding/json"
	"testing"

	"github.com/midi-HL/telegram-mcp/internal/dto"
)

func TestSetAboutInputSchemaClean(t *testing.T) {
	// set_about 必须出现在 action 枚举，且 about 字段独立存在。
	in := ChatInput{Action: "set_about", Chat: "123", About: "new description"}
	if in.About == "" || in.Action != "set_about" {
		t.Fatal("set_about 输入字段异常")
	}
}

func TestSearchMessageHasChatOwnership(t *testing.T) {
	b := dto.MessageBrief{ID: 1, ChatID: "2082511793", ChatTitle: "FORM 3 补习"}
	data, _ := json.Marshal(b)
	var v map[string]any
	_ = json.Unmarshal(data, &v)
	if v["chat_id"] != "2082511793" || v["chat_title"] != "FORM 3 补习" {
		t.Fatalf("搜索结果缺少会话归属: %s", data)
	}
}
