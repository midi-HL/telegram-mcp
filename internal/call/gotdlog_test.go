package call

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gotd/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func TestGotdLoggerDebugPromotedAndAddressMasked(t *testing.T) {
	var buf bytes.Buffer
	enc := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
	core := zapcore.NewCore(enc, zapcore.AddSync(&buf), zapcore.InfoLevel)
	l := newGotdLogger(zap.New(core))

	ctx := context.Background()
	if !l.Enabled(ctx, log.LevelDebug) {
		t.Fatal("Enabled 对 Debug 应为 true")
	}
	if !l.Enabled(ctx, log.LevelInfo) {
		t.Fatal("Enabled 对 Info 应为 true")
	}

	l.Log(ctx, log.LevelDebug, "hello",
		log.String("address", "1.2.3.4.reflector.example.com"),
		log.String("address", "1.2.3.4:443"),
		log.String("other", "keep-me"),
	)

	out := buf.String()
	if out == "" {
		t.Fatal("Debug 日志应被提升为 Info 输出，实际无输出")
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rec); err != nil {
		t.Fatalf("解析日志失败: %v (%s)", err, out)
	}
	if rec["level"] != "info" {
		t.Fatalf("Debug 日志应提升为 info，得到 %v", rec["level"])
	}
	if rec["msg"] != "gotd: hello" {
		t.Fatalf("msg 应带 gotd: 前缀，得到 %v", rec["msg"])
	}
	if rec["other"] != "keep-me" {
		t.Fatalf("普通属性应保留，得到 %v", rec["other"])
	}
	if rec["address"] != "ip" {
		t.Fatalf("重复 address 后者脱敏为 ip，得到 %v", rec["address"])
	}
	if strings.Contains(out, "1.2.3.4.reflector.example.com") || strings.Contains(out, "1.2.3.4:443") {
		t.Fatalf("不应输出原始地址: %s", out)
	}
}

func TestGotdLoggerAddressReflector(t *testing.T) {
	var buf bytes.Buffer
	enc := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
	core := zapcore.NewCore(enc, zapcore.AddSync(&buf), zapcore.InfoLevel)
	l := newGotdLogger(zap.New(core))

	l.Log(context.Background(), log.LevelInfo, "connect",
		log.String("address", "149.154.167.51:443.reflector"))

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("解析日志失败: %v (%s)", err, buf.String())
	}
	if rec["address"] != "reflector" {
		t.Fatalf("含 .reflector 的地址应脱敏为 reflector，得到 %v", rec["address"])
	}
}
