package workerlink

import (
	"context"
	"net"
	"net/netip"

	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

// ClientIP names the client of a call from its peer and metadata, through the
// trusted proxies; nil when it cannot.
type ClientIP func(peer netip.Addr, header func(name string) []string) net.IP

// Source is the client address of ctx's call, "" when it has none.
func Source(ctx context.Context, clientIP ClientIP) string {
	pr, ok := peer.FromContext(ctx)
	if !ok || pr.Addr == nil {
		return ""
	}
	ap, err := netip.ParseAddrPort(pr.Addr.String())
	if err != nil {
		return ""
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if ip := clientIP(ap.Addr(), md.Get); ip != nil {
		return ip.String()
	}
	return ""
}
