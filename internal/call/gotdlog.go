package call

import (
	"context"
	"strings"

	"github.com/gotd/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// gotdLogger 把 *zap.Logger 适配到 github.com/gotd/log.Logger 接口，
// 让 gotd/td 通话客户端的诊断日志汇入同一 zap 输出。
type gotdLogger struct {
	l *zap.Logger
}

func newGotdLogger(l *zap.Logger) log.Logger {
	if l == nil {
		l = zap.NewNop()
	}
	return &gotdLogger{l: l}
}

func (g *gotdLogger) Enabled(_ context.Context, level log.Level) bool {
	// Debug 日志会被提升为 Info 输出，因此对 Debug 始终返回 true。
	if level < log.LevelInfo {
		return true
	}
	return g.l.Core().Enabled(zapLevel(level))
}

func (g *gotdLogger) Log(_ context.Context, level log.Level, msg string, attrs ...log.Attr) {
	zlevel := zapLevel(level)
	if level < log.LevelInfo {
		// 将 gotd 的 Debug 日志提升为 Info，并加上统一前缀。
		zlevel = zapcore.InfoLevel
		msg = "gotd: " + msg
	}
	if !g.l.Core().Enabled(zlevel) {
		return
	}
	fields := make([]zap.Field, 0, len(attrs))
	for _, a := range attrs {
		fields = appendGotdAttr(fields, a)
	}
	g.l.Log(zlevel, msg, fields...)
}

func zapLevel(level log.Level) zapcore.Level {
	switch {
	case level < log.LevelInfo:
		return zapcore.DebugLevel
	case level < log.LevelWarn:
		return zapcore.InfoLevel
	case level < log.LevelError:
		return zapcore.WarnLevel
	default:
		return zapcore.ErrorLevel
	}
}

func appendGotdAttr(fields []zap.Field, a log.Attr) []zap.Field {
	v := a.Value
	if a.Key == "address" {
		// 脱敏地址：reflector 地址标记为 reflector，其余标记为 ip，绝不输出原值。
		if strings.Contains(v.String(), ".reflector") {
			return append(fields, zap.String(a.Key, "reflector"))
		}
		return append(fields, zap.String(a.Key, "ip"))
	}
	switch v.Kind() {
	case log.KindString:
		return append(fields, zap.String(a.Key, v.String()))
	case log.KindInt64:
		return append(fields, zap.Int64(a.Key, v.Int64()))
	case log.KindUint64:
		return append(fields, zap.Uint64(a.Key, v.Uint64()))
	case log.KindFloat64:
		return append(fields, zap.Float64(a.Key, v.Float64()))
	case log.KindBool:
		return append(fields, zap.Bool(a.Key, v.Bool()))
	case log.KindDuration:
		return append(fields, zap.Duration(a.Key, v.Duration()))
	case log.KindTime:
		return append(fields, zap.Time(a.Key, v.Time()))
	case log.KindError:
		return append(fields, zap.NamedError(a.Key, v.Error()))
	case log.KindGroup:
		children := v.Group()
		if a.Key == "" {
			for _, c := range children {
				fields = appendGotdAttr(fields, c)
			}
			return fields
		}
		m := make(map[string]any, len(children))
		for _, c := range children {
			m[c.Key] = c.Value.Any()
		}
		return append(fields, zap.Any(a.Key, m))
	default:
		return append(fields, zap.Any(a.Key, v.Any()))
	}
}
