package pkg

import (
	"net"
	"net/http"
	nh "net/http"
)

var (
	_ = &http.Transport{}
	_ = net.Dialer{}
	_ = new(http.Transport)
	_ = new(net.Dialer)
	_ = http.DefaultClient
	_ = nh.DefaultTransport
)

func calls() {
	_, _ = http.Get("http://example.com")
	_, _ = nh.Post("http://example.com", "", nil)
	_, _ = http.Head("http://example.com")
	_, _ = http.PostForm("http://example.com", nil)
	_, _ = net.Dial("tcp", "example.com:80")
	_, _ = net.DialTimeout("tcp", "example.com:80", 0)
}
