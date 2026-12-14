package resolver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"

	"github.com/AdguardTeam/dnsproxy/upstream"
)

// 保留正常地址供查询日志定位应答来源。自定义路径也可能携带接入令牌。
type sourceUpstream struct {
	upstream.Upstream
	source string
}

func (u *sourceUpstream) Address() string { return u.source }

func safeSource(addr string) string {
	if !strings.Contains(addr, "://") {
		return addr
	}
	u, err := url.Parse(addr)
	if err != nil || u.Scheme == "sdns" {
		return "[redacted]"
	}
	source := u.Scheme + "://" + u.Host
	if u.Path == "/dns-query" {
		source += u.Path
	}
	return source
}

// dnsproxy 的错误可能包含完整 URL、查询报文和 HTTP 响应正文。
// 只对外输出分类，保留错误链以便调用方用 errors.Is/As 判断。
type exchangeError struct {
	index  int
	reason string
	cause  error
}

func (e *exchangeError) Error() string {
	return fmt.Sprintf("上游 #%d 失败（%s）", e.index, e.reason)
}
func (e *exchangeError) Unwrap() error { return e.cause }

func failureReason(err error) string {
	var certErr *tls.CertificateVerificationError
	var dnsErr *net.DNSError
	var netErr net.Error
	switch {
	case errors.Is(err, errBootstrapLoopback):
		return errBootstrapLoopback.Error()
	case errors.Is(err, errBootstrapEmpty):
		return errBootstrapEmpty.Error()
	case errors.As(err, &certErr):
		return "TLS 证书校验失败"
	case errors.Is(err, context.Canceled):
		return "context canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "上游超时"
	case errors.As(err, &dnsErr):
		return "上游引导解析失败"
	default:
		return "上游连接或应答异常"
	}
}

// 这个文件过滤 dnsproxy 上游库打的「客户端主动放弃」类日志。
//
// 背景：线上 7 小时里 aegis-dnsd 打了 599 条 level=ERROR，全部是
//   msg="response received" status="exchanging: ... : context canceled"
// 也就是客户端（手机/路由器）发来查询后自己不等了、切网了、关页面了，
// Go 的 HTTP 客户端于是把请求取消掉。
//
// 这**不是故障**：请求是我们主动发出、对方先放弃。但它有两个实际危害：
//  1. 日志噪音把真正的错误淹掉 —— 599 条真错误里混进 599 条假错误，
//     没人会一条条翻；
//  2. 级别标成 ERROR 会让「有没有故障」这个判断本身失效。
//
// dnsproxy 的 upstream.Options 支持注入 Logger，所以在这里包一层：
// 判断错误文本属于「对端取消/连接被关」就降到 Debug，输出前清理敏感字段。
// 真正的上游故障（超时、连接被拒、TLS 失败、状态码异常）仍然记 ERROR。

// canceledSubstrings 表示「请求是对端主动取消的」，不是我们这边出错。
var canceledSubstrings = []string{
	"context canceled",
	"operation was canceled",
	"use of closed network connection",
	"connection reset by peer",
}

// upstreamLogger 返回给 dnsproxy 用的 logger。
func upstreamLogger(base *slog.Logger) *slog.Logger {
	if base == nil {
		base = slog.Default()
	}
	return slog.New(&cancelFilterHandler{next: base.Handler()})
}

// cancelFilterHandler 把「对端取消」类日志降到 Debug。
type cancelFilterHandler struct {
	next slog.Handler
}

func (h *cancelFilterHandler) Enabled(ctx context.Context, lvl slog.Level) bool {
	return h.next.Enabled(ctx, lvl)
}

func (h *cancelFilterHandler) Handle(ctx context.Context, r slog.Record) error {
	downgraded := r.Level >= slog.LevelError && isCanceledRecord(&r)
	if downgraded {
		r.Level = slog.LevelDebug
		if !h.next.Enabled(ctx, r.Level) {
			return nil
		}
	}
	clean := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		clean.AddAttrs(safeLogAttr(a))
		return true
	})
	if downgraded {
		// 补一句说明，避免以后有人看到 Debug 记录一头雾水。
		clean.AddAttrs(slog.String("downgraded", "客户端主动取消，非上游故障"))
	}
	return h.next.Handle(ctx, clean)
}

func safeLogAttr(a slog.Attr) slog.Attr {
	switch a.Key {
	case "addr":
		return slog.String(a.Key, safeSource(a.Value.String()))
	case "status", "err":
		if err, ok := a.Value.Any().(error); ok {
			return slog.String(a.Key, failureReason(err))
		}
		if strings.Contains(a.Value.String(), "://") {
			return slog.String(a.Key, "[redacted]")
		}
	}
	return a
}

func (h *cancelFilterHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := append([]slog.Attr(nil), attrs...)
	for i, a := range clean {
		clean[i] = safeLogAttr(a)
	}
	return &cancelFilterHandler{next: h.next.WithAttrs(clean)}
}

func (h *cancelFilterHandler) WithGroup(name string) slog.Handler {
	return &cancelFilterHandler{next: h.next.WithGroup(name)}
}

// isCanceledRecord 检查这条日志的所有属性里是否出现取消类关键词。
func isCanceledRecord(r *slog.Record) bool {
	hit := false
	r.Attrs(func(a slog.Attr) bool {
		if containsCanceled(a.Value.String()) {
			hit = true
			return false
		}
		return true
	})
	if hit {
		return true
	}
	return containsCanceled(r.Message)
}

func containsCanceled(s string) bool {
	if s == "" {
		return false
	}
	for _, sub := range canceledSubstrings {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
