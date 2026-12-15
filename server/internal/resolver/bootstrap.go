package resolver

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/AdguardTeam/dnsproxy/upstream"
)

var (
	errBootstrapLoopback = errors.New("上游引导解析返回回环地址 (loopback)")
	errBootstrapEmpty    = errors.New("上游引导解析无可用地址")
)

type bootstrapChain struct {
	servers       []upstream.Resolver
	allowLoopback bool
}

// 引导地址是要查询的 DNS 服务器，只接受 IP 字面量和可选端口。
// 每个服务器使用独立的 net.Resolver，避免并发查询合并到另一台服务器。
func bootstrapResolver(addrs []string) bootstrapChain {
	var chain bootstrapChain
	seen := make(map[netip.AddrPort]bool)
	for _, raw := range addrs {
		a := strings.TrimSpace(raw)
		server, err := netip.ParseAddrPort(a)
		if err != nil {
			ip, err := netip.ParseAddr(a)
			if err != nil {
				continue
			}
			server = netip.AddrPortFrom(ip, 53)
		}
		if server.Port() == 0 || server.Addr().WithZone("").Unmap().IsUnspecified() || seen[server] {
			continue
		}
		seen[server] = true
		addr := server.String()
		chain.servers = append(chain.servers, &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				// UDP 回包被截断时，Go 会用 TCP 重试同一台引导服务器。
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			},
		})
	}
	if len(chain.servers) == 0 {
		chain.servers = []upstream.Resolver{net.DefaultResolver}
	}
	return chain
}

// IsLocalBootstrapHost reports whether a resolver name can refer to a loopback service.
func IsLocalBootstrapHost(host string) bool {
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	if ip, err := netip.ParseAddr(name); err == nil {
		return ip.Unmap().IsLoopback()
	}
	return !strings.Contains(name, ".") || strings.HasSuffix(name, ".localhost") ||
		strings.HasSuffix(name, ".local") || name == "home.arpa" || strings.HasSuffix(name, ".home.arpa")
}

// LookupNetIP 只筛选引导结果，不改写上游 URL、TLS 主机名或用户查询的答案。
// 字面量上游由 dnsproxy 直接拨号。私网地址可用于自建服务。
func (b bootstrapChain) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	local := b.allowLoopback || IsLocalBootstrapHost(host)
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(PerUpstreamTimeout)
	}
	var errs []error
	for i, server := range b.servers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// 首台丢包时为后续服务器保留时间，且始终共用同一截止时间。
		budget := time.Until(deadline) / time.Duration(len(b.servers)-i)
		attempt, cancel := context.WithTimeout(ctx, budget)
		ips, err := server.LookupNetIP(attempt, network, host)
		cancel()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		usable := ips[:0]
		reason := errBootstrapEmpty
		for _, ip := range ips {
			addr := ip.WithZone("").Unmap()
			if !addr.IsValid() || addr.IsUnspecified() {
				continue
			}
			if !local && addr.IsLoopback() {
				reason = errBootstrapLoopback
				continue
			}
			usable = append(usable, ip)
		}
		if len(usable) > 0 {
			return usable, nil
		}
		errs = append(errs, reason)
	}
	return nil, errors.Join(errs...)
}
