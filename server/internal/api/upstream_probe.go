package api

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/50521136/aegis-dns/server/internal/config"
	"github.com/50521136/aegis-dns/server/internal/resolver"
	"github.com/ameshkov/dnsstamps"
	"github.com/miekg/dns"
)

type upstreamSelf struct {
	domains []string
	ports   map[string]bool
	local   map[netip.Addr]bool
}

func newUpstreamSelf(cfg *config.Config, domain string) upstreamSelf {
	s := upstreamSelf{domains: append([]string{cfg.Domain, domain}, cfg.DNS.FrontendHosts...), ports: make(map[string]bool), local: make(map[netip.Addr]bool)}
	for _, listener := range []string{cfg.DNS.ListenUDP, cfg.DNS.ListenTCP, cfg.DNS.ListenDOT, cfg.DNS.ListenDOH, cfg.DNS.ListenDOHPlain, cfg.DNS.ListenDOQ, cfg.DNS.ListenDOH3} {
		if _, port, err := net.SplitHostPort(listener); err == nil {
			s.ports[port] = true
		}
	}
	if addresses, err := net.InterfaceAddrs(); err == nil {
		for _, addr := range addresses {
			if prefix, err := netip.ParsePrefix(addr.String()); err == nil {
				s.local[prefix.Addr().Unmap()] = true
			}
		}
	}
	return s
}

func (s upstreamSelf) blocksIP(ip netip.Addr, port string) bool {
	ip = ip.WithZone("").Unmap()
	return ip.IsUnspecified() || s.ports[port] && (ip.IsLoopback() || s.local[ip])
}

func (s upstreamSelf) blocksHost(host, port string) bool {
	for _, value := range s.domains {
		domain := strings.TrimSuffix(strings.ToLower(value), ".")
		name := strings.TrimSuffix(strings.ToLower(host), ".")
		if domain != "" && (name == domain || strings.HasSuffix(name, "."+domain)) {
			return true
		}
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && s.blocksIP(ip, port)
}

type probeLookup interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type probeClient struct {
	endpoint *url.URL
	port     string
	pinnedIP netip.Addr
	lookup   probeLookup
	self     upstreamSelf
	http     *http.Client
}

func dohProbeStamp(encoded *url.URL) (*url.URL, netip.Addr) {
	stamp, err := dnsstamps.NewServerStampFromString(encoded.String())
	// The monitor verifies normal HTTPS certificates. Do not silently discard a
	// stamp's additional certificate-hash requirements or probe another protocol.
	if err != nil || stamp.Proto != dnsstamps.StampProtoTypeDoH || len(stamp.Hashes) != 0 ||
		strings.ContainsAny(stamp.ProviderName, "/?#@") ||
		(stamp.Path != "" && !strings.HasPrefix(stamp.Path, "/")) {
		return nil, netip.Addr{}
	}
	u, err := url.Parse("https://" + stamp.ProviderName)
	if err != nil || u.Hostname() == "" {
		return nil, netip.Addr{}
	}
	u.Path = stamp.Path
	if stamp.ServerAddrStr == "" {
		return u, netip.Addr{}
	}
	// Like dnsproxy, validate any address port before using only its IP for
	// bootstrap. The provider still supplies the dial port and TLS/HTTP name.
	host, port, err := net.SplitHostPort(stamp.ServerAddrStr)
	if err != nil {
		host = stamp.ServerAddrStr
	} else if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return nil, netip.Addr{}
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return nil, netip.Addr{}
	}
	target := ip.WithZone("").Unmap()
	if target.IsUnspecified() || (target.IsLoopback() && !resolver.IsLocalBootstrapHost(u.Hostname())) {
		return nil, netip.Addr{}
	}
	return u, ip
}

func newProbeClient(address string, bootstrap []string, self upstreamSelf) *probeClient {
	if !strings.Contains(address, "://") {
		if ip, err := netip.ParseAddr(address); err == nil {
			address = net.JoinHostPort(ip.String(), "53")
		}
		address = "udp://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" || u.Fragment != "" {
		return nil
	}
	var pinnedIP netip.Addr
	isStamp := u.Scheme == "sdns"
	if isStamp {
		u, pinnedIP = dohProbeStamp(u)
		if u == nil {
			return nil
		}
	}
	defaultPorts := map[string]string{"udp": "53", "tcp": "53", "tls": "853", "https": "443"}
	defaultPort, supported := defaultPorts[u.Scheme]
	if !supported {
		return nil
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
		if isStamp {
			// Match dnsproxy's HTTP authority, including the default DoH port.
			u.Host = net.JoinHostPort(u.Hostname(), port)
		}
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return nil
	}
	port = strconv.FormatUint(n, 10)
	if self.blocksHost(u.Hostname(), port) || (pinnedIP.IsValid() && self.blocksIP(pinnedIP, port)) {
		return nil
	}
	p := &probeClient{endpoint: u, port: port, pinnedIP: pinnedIP, lookup: self.bootstrapResolver(bootstrap), self: self}
	if u.Scheme == "https" {
		transport := &http.Transport{DialContext: p.dial, ForceAttemptHTTP2: true, TLSHandshakeTimeout: resolver.PerUpstreamTimeout,
			IdleConnTimeout: 90 * time.Second, MaxIdleConns: 2, MaxResponseHeaderBytes: 32 << 10}
		p.http = &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return p
}

func (p *probeClient) close() {
	if p.http != nil {
		p.http.CloseIdleConnections()
	}
}

func (s upstreamSelf) bootstrapResolver(configured []string) *net.Resolver {
	var fixed string
	for _, address := range configured {
		address = strings.TrimSpace(address)
		if host, _, err := net.SplitHostPort(address); err == nil {
			address = host
		}
		if ip, err := netip.ParseAddr(address); err == nil && !ip.IsUnspecified() {
			fixed = net.JoinHostPort(ip.String(), "53")
			break
		}
	}
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		if fixed != "" {
			address = fixed
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return nil, err
		}
		if s.blocksIP(ip, port) {
			return nil, errors.New("own DNS listener")
		}
		return (&net.Dialer{Timeout: resolver.PerUpstreamTimeout}).DialContext(ctx, network, address)
	}}
}

func (p *probeClient) dial(ctx context.Context, network, address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, resolver.PerUpstreamTimeout)
	defer cancel()
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if p.self.blocksHost(host, port) {
		return nil, errors.New("own DNS listener")
	}
	ip, err := netip.ParseAddr(host)
	var addresses []netip.Addr
	switch {
	case err == nil:
		addresses = []netip.Addr{ip}
	case p.pinnedIP.IsValid():
		addresses = []netip.Addr{p.pinnedIP}
	default:
		addresses, err = p.lookup.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
	}
	d := net.Dialer{}
	for _, ip := range addresses {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if p.self.blocksIP(ip, port) {
			continue
		}
		// Leave time for other addresses, with the same absolute exchange deadline.
		attempt, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		conn, err := d.DialContext(attempt, network, net.JoinHostPort(ip.String(), port))
		cancel()
		if err == nil {
			return conn, nil
		}
	}
	return nil, errors.New("no reachable upstream address")
}

func (p *probeClient) exchangeWire(ctx context.Context, query *dns.Msg, network string) (*dns.Msg, bool) {
	conn, err := p.dial(ctx, network, net.JoinHostPort(p.endpoint.Hostname(), p.port))
	if err != nil {
		return nil, false
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, false
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if p.endpoint.Scheme == "tls" {
		connTLS := tls.Client(conn, &tls.Config{ServerName: p.endpoint.Hostname(), MinVersion: tls.VersionTLS12})
		if err := connTLS.HandshakeContext(ctx); err != nil {
			return nil, false
		}
		return readProbeDNS(connTLS, query)
	}
	return readProbeDNS(conn, query)
}

func readProbeDNS(conn net.Conn, query *dns.Msg) (*dns.Msg, bool) {
	c := &dns.Conn{Conn: conn, UDPSize: dns.MaxMsgSize}
	if err := c.WriteMsg(query); err != nil {
		return nil, false
	}
	data, err := c.ReadMsgHeader(nil)
	if err != nil {
		return nil, errors.Is(err, dns.ErrShortRead)
	}
	answer := new(dns.Msg)
	if err := answer.Unpack(data); err != nil {
		return nil, true
	}
	return answer, true
}

func (p *probeClient) exchangeHTTPS(ctx context.Context, query *dns.Msg) (*dns.Msg, bool) {
	query.Id = 0 // RFC 8484: cache-friendly request ID.
	wire, err := query.Pack()
	if err != nil {
		return nil, false
	}
	u := *p.endpoint
	q := u.Query()
	q.Set("dns", base64.RawURLEncoding.EncodeToString(wire))
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Accept", "application/dns-message")
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK || media != "application/dns-message" {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, dns.MaxMsgSize+1))
	if err != nil {
		return nil, false
	}
	answer := new(dns.Msg)
	if len(data) > dns.MaxMsgSize || answer.Unpack(data) != nil {
		return nil, true
	}
	return answer, true
}

func measureUpstream(ctx context.Context, client *probeClient, query *dns.Msg) float64 {
	if client == nil {
		return probeSkipped
	}
	ctx, cancel := context.WithTimeout(ctx, resolver.PerUpstreamTimeout)
	defer cancel()
	started := time.Now()
	var answer *dns.Msg
	var received bool
	switch client.endpoint.Scheme {
	case "https":
		answer, received = client.exchangeHTTPS(ctx, query)
	case "udp":
		answer, received = client.exchangeWire(ctx, query, "udp")
		if answer != nil && answer.Truncated && answer.Id == query.Id {
			answer, received = client.exchangeWire(ctx, query, "tcp")
		}
	default:
		answer, received = client.exchangeWire(ctx, query, "tcp")
	}
	if !received {
		return transportFailure
	}
	if answer == nil || !validUpstreamAnswer(query, answer) {
		return dnsFailure
	}
	return float64(time.Since(started).Microseconds()) / 1000
}
