package resolver

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"

	"github.com/ameshkov/dnsstamps"
)

// validateStampPinnedLoopback rejects a public encrypted DNS provider stamp
// that pins its connection to loopback. dnsproxy intentionally replaces the
// bootstrap resolver with a StaticResolver for a stamp containing a literal
// server address, so filtering only Bootstrap.LookupNetIP is insufficient.
func validateStampPinnedLoopback(addr string) error {
	scheme, _, _ := strings.Cut(addr, "://")
	if !strings.EqualFold(scheme, "sdns") {
		return nil
	}
	// Match dnsproxy's URL normalization, including mixed-case schemes.
	u, err := url.Parse(addr)
	if err != nil {
		return fmt.Errorf("无效的 DNS stamp 地址")
	}
	stamp, err := dnsstamps.NewServerStampFromString(u.String())
	if err != nil {
		return fmt.Errorf("无效的 DNS stamp 地址")
	}
	if stamp.ServerAddrStr == "" || stamp.Proto == dnsstamps.StampProtoTypePlain {
		return nil
	}

	serverHost := stamp.ServerAddrStr
	if host, _, splitErr := net.SplitHostPort(serverHost); splitErr == nil {
		serverHost = host
	} else {
		serverHost = strings.Trim(serverHost, "[]")
	}
	serverIP, err := netip.ParseAddr(serverHost)
	if err != nil || !serverIP.WithZone("").Unmap().IsLoopback() {
		return nil
	}

	providerHost := stamp.ProviderName
	if host, _, splitErr := net.SplitHostPort(providerHost); splitErr == nil {
		providerHost = host
	} else {
		providerHost = strings.Trim(providerHost, "[]")
	}
	if providerHost != "" && IsLocalBootstrapHost(providerHost) {
		return nil
	}

	return fmt.Errorf("%w: encrypted DNS stamp pins a public provider to loopback", errBootstrapLoopback)
}
