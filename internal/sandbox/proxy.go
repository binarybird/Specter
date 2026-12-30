// Package sandbox runs programs in containers that can reach nothing except
// through a proxy in this process.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"specter.dev/specter/internal/spec"
)

// Proxy decides about each connection by the name that was asked for. It looks
// the name up itself, and connects to an address that it has checked.
type Proxy struct {
	Network spec.Network
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error) // default: the machine's

	mu     sync.Mutex
	denied []string
	seen   map[string]bool // in denied
}

// notPublic lists what a sandbox reaches only if it is listed by address. Of
// IPv6, only 2000::/3 is public.
var notPublic = func() (all []netip.Prefix) {
	for _, p := range strings.Fields(`0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.0.0.0/24 192.0.2.0/24 192.88.99.0/24
		192.168.0.0/16 198.18.0.0/15 198.51.100.0/24 203.0.113.0/24 224.0.0.0/4 240.0.0.0/4 ::/3 4000::/2 8000::/1 2001::/23 2001:db8::/32 2002::/16 3fff::/20`) {
		all = append(all, netip.MustParsePrefix(p))
	}
	return all
}()

func public(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	return !slices.ContainsFunc(notPublic, func(p netip.Prefix) bool { return p.Contains(a) })
}

const (
	maxDenied = 1000
	maxHost   = 254 // the longest name in DNS, with a dot at the end
)

// deniedError means that the network settings forbid a connection.
type deniedError struct{ host, why string }

func (e deniedError) Error() string { return fmt.Sprintf("NetworkDenied: %s: %s", e.host, e.why) }

func (p *Proxy) deny(host, why string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.seen[host] && len(p.denied) < maxDenied {
		if p.seen == nil {
			p.seen = map[string]bool{}
		}
		p.seen[host] = true
		p.denied = append(p.denied, host)
	}
	return deniedError{host, why}
}

// Denied lists what was refused since the last call, as host:port, once each.
func (p *Proxy) Denied() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	all := p.denied
	p.denied, p.seen = nil, nil
	return all
}

func (p *Proxy) dial(ctx context.Context, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if len(host) > maxHost {
		return nil, errors.New("the name of the host is too long")
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return nil, err
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	name := net.JoinHostPort(host, port)
	literal, err := netip.ParseAddr(host)
	isLiteral := err == nil
	listed := slices.ContainsFunc(p.Network.Allow, func(d spec.Destination) bool {
		if a, err := netip.ParseAddr(d.Host); err == nil && isLiteral {
			return a.Unmap() == literal.Unmap() && d.Port == int(number)
		}
		return d.Host == host && d.Port == int(number)
	})
	if !listed && p.Network.Default != "allow" {
		return nil, p.deny(name, "it is not in network.allow")
	}
	addrs := []netip.Addr{literal}
	if !isLiteral {
		resolve := p.Resolve
		if resolve == nil {
			resolve = func(ctx context.Context, h string) ([]netip.Addr, error) {
				return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
			}
		}
		if addrs, err = resolve(ctx, host); err != nil {
			return nil, fmt.Errorf("%s cannot be found", host)
		}
		// This is how a DNS server blocks a name. It is not somebody's private address.
		if !slices.ContainsFunc(addrs, func(a netip.Addr) bool { return !a.Unmap().IsUnspecified() }) {
			return nil, fmt.Errorf("%s cannot be found", host)
		}
	}
	if !(listed && isLiteral) && slices.ContainsFunc(addrs, func(a netip.Addr) bool { return !public(a) }) {
		return nil, p.deny(name, "its address is private")
	}
	for _, a := range addrs {
		var c net.Conn
		if c, err = (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", netip.AddrPortFrom(a.Unmap(), uint16(number)).String()); err == nil {
			return c, nil
		}
	}
	return nil, fmt.Errorf("%s cannot be reached", name)
}

// Serve answers connections until the listener closes.
func (p *Proxy) Serve(l net.Listener) error {
	ctx, cancel := context.WithCancel(context.Background()) // tunnels are not the server's any more, so this ends them
	defer cancel()
	s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { p.serve(ctx, w, r) }), ReadHeaderTimeout: 30 * time.Second, MaxHeaderBytes: 64 << 10}
	defer s.Close()
	return s.Serve(l)
}

func refuseWith(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	if errors.As(err, new(deniedError)) {
		status = http.StatusForbidden
	}
	http.Error(w, err.Error(), status)
}

// ofTheHop are headers that concern one connection only.
var ofTheHop = []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// serve answers one request. ctx ends with the sandbox. The request's own ends
// as soon as the client has nothing more to send.
func (p *Proxy) serve(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		if r.URL.Scheme != "http" || r.URL.Host == "" {
			http.Error(w, "this is a proxy", http.StatusBadRequest)
			return
		}
		r.RequestURI = ""
		for _, h := range ofTheHop {
			r.Header.Del(h)
		}
		t := &http.Transport{DisableKeepAlives: true, DisableCompression: true,
			DialContext: func(ctx context.Context, _, a string) (net.Conn, error) { return p.dial(ctx, a) }}
		res, err := t.RoundTrip(r)
		if err != nil {
			// An error page would look like the site's own, to a browser and to
			// whoever judges the site by it. So the connection just ends.
			panic(http.ErrAbortHandler)
		}
		defer res.Body.Close()
		for k, v := range res.Header {
			if !slices.Contains(ofTheHop, k) {
				w.Header()[k] = v
			}
		}
		w.WriteHeader(res.StatusCode)
		out := http.NewResponseController(w)
		buf := make([]byte, 32<<10)
		for {
			n, err := res.Body.Read(buf)
			if _, werr := w.Write(buf[:n]); err != nil || werr != nil {
				return
			}
			out.Flush() // it may be a stream of events
		}
	}
	up, err := p.dial(r.Context(), r.Host)
	if err != nil {
		refuseWith(w, err)
		return
	}
	defer up.Close()
	c, in, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() {
		c.Close()
		up.Close()
	})()
	io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
	go func() {
		io.Copy(up, in)
		closeWrite(up)
	}()
	io.Copy(c, up)
}

func closeWrite(c net.Conn) {
	if h, ok := c.(interface{ CloseWrite() error }); ok {
		h.CloseWrite()
		return
	}
	c.Close()
}
