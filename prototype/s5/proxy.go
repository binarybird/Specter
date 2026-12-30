// Package s5 is a throwaway experiment. See README.md.
package s5

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Proxy decides about each connection by the requested name, resolves that
// itself and connects to the address it has checked.
type Proxy struct {
	AllowPublic bool     // network.default: allow
	Allow       []string // host:port; an address in it may be private
	Resolve     func(ctx context.Context, host string) ([]netip.Addr, error)

	mu     sync.Mutex
	Denied []string
	Opened []string
}

// Private covers what a sandbox must not reach by default.
var notPublic = func() (all []netip.Prefix) {
	for _, p := range strings.Fields(`0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.0.0.0/24 192.0.2.0/24 192.88.99.0/24
		192.168.0.0/16 198.18.0.0/15 198.51.100.0/24 203.0.113.0/24 224.0.0.0/4 240.0.0.0/4 ::/3 4000::/2 8000::/1 2001::/23 2001:db8::/32 2002::/16`) {
		all = append(all, netip.MustParsePrefix(p))
	}
	return all
}()

func public(a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range notPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

func (p *Proxy) dial(ctx context.Context, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	listed := false
	for _, a := range p.Allow {
		listed = listed || a == net.JoinHostPort(host, port)
	}
	deny := func(why string) error {
		p.mu.Lock()
		p.Denied = append(p.Denied, host+":"+port)
		p.mu.Unlock()
		return fmt.Errorf("NetworkDenied: %s:%s: %s", host, port, why)
	}
	if !listed && !p.AllowPublic {
		return nil, deny("not in network.allow")
	}
	literal, err := netip.ParseAddr(host)
	addrs := []netip.Addr{literal}
	if err != nil {
		if addrs, err = p.Resolve(ctx, host); err != nil {
			return nil, err
		}
	}
	for _, a := range addrs {
		if !public(a) && !(listed && literal.IsValid()) {
			return nil, deny("its address is private")
		}
	}
	for _, a := range addrs {
		var c net.Conn
		if c, err = (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(a.Unmap().String(), port)); err == nil {
			p.mu.Lock()
			p.Opened = append(p.Opened, host+":"+port)
			p.mu.Unlock()
			return c, nil
		}
	}
	return nil, err
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fail := func(err error) {
		status := http.StatusBadGateway
		if strings.HasPrefix(err.Error(), "NetworkDenied") {
			status = http.StatusForbidden
		}
		http.Error(w, err.Error(), status)
	}
	if r.Method != http.MethodConnect {
		if r.URL.Scheme != "http" {
			http.Error(w, "only a proxy", http.StatusBadRequest)
			return
		}
		r.RequestURI = ""
		r.Header.Del("Proxy-Connection")
		t := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, a string) (net.Conn, error) { return p.dial(ctx, a) }}
		res, err := t.RoundTrip(r)
		if err != nil {
			fail(err)
			return
		}
		defer res.Body.Close()
		for k, v := range res.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(res.StatusCode)
		io.Copy(w, res.Body)
		return
	}
	up, err := p.dial(r.Context(), r.Host)
	if err != nil {
		fail(err)
		return
	}
	defer up.Close()
	w.WriteHeader(200)
	c, in, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer c.Close()
	go func() {
		io.Copy(up, in)
		up.(*net.TCPConn).CloseWrite()
	}()
	io.Copy(c, up)
}
