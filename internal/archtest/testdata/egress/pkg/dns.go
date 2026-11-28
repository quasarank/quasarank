package pkg

import (
	"context"
	"net"
	stdnet "net"
)

var (
	_ = net.DefaultResolver
	_ = net.Resolver{}
	_ = &stdnet.Resolver{PreferGo: true}
	_ = new(net.Resolver)
)

func lookups(ctx context.Context) {
	_, _ = net.LookupHost("example.com")
	_, _ = net.LookupIP("example.com")
	_, _ = net.LookupAddr("192.0.2.1")
	_, _ = net.LookupCNAME("example.com")
	_, _ = net.LookupMX("example.com")
	_, _ = net.LookupNS("example.com")
	_, _, _ = stdnet.LookupSRV("xmpp", "tcp", "example.com")
	_, _ = net.LookupTXT("example.com")
	_, _ = net.LookupPort("tcp", "https")
	_, _ = net.DefaultResolver.LookupNetIP(ctx, "ip", "example.com")
}
