package sandbox

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"specter.dev/specter/internal/spec"
)

func viaProxy(t *testing.T, p *Proxy) *http.Client {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go p.Serve(l)
	t.Cleanup(func() { l.Close() })
	u := &url.URL{Scheme: "http", Host: l.Addr().String()}
	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u), DisableKeepAlives: true, TLSClientConfig: nil}}
}

func fetch(c *http.Client, u string) string {
	res, err := c.Get(u)
	if err != nil {
		return err.Error()
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return fmt.Sprint(res.StatusCode, " ", strings.TrimSpace(string(b)))
}

func TestProxyRules(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("a header for the proxy was passed on")
		}
		io.WriteString(w, "PRIVATE "+r.Host)
	}))
	defer site.Close()
	_, port, _ := net.SplitHostPort(site.Listener.Addr().String())
	var n int
	fmt.Sscan(port, &n)
	names := map[string]string{"rebind.test": "127.0.0.1", "mixed.test": "1.1.1.1 10.0.0.1", "mapped.test": "::ffff:10.0.0.1", "meta.test": "169.254.169.254", "listed.test": "127.0.0.1", "blocked.test": "0.0.0.0 ::"}
	var asked atomic.Int64
	resolve := func(_ context.Context, h string) (all []netip.Addr, err error) {
		asked.Add(1)
		for _, a := range strings.Fields(names[h]) {
			all = append(all, netip.MustParseAddr(a))
		}
		if all == nil {
			err = errors.New("no such host")
		}
		return all, err
	}
	open := &Proxy{Network: spec.Network{Default: "allow"}, Resolve: resolve}
	c := viaProxy(t, open)
	for _, h := range []string{"127.0.0.1", "rebind.test", "Rebind.Test.", "[::1]", "[::ffff:127.0.0.1]", "mixed.test", "mapped.test", "meta.test", "169.254.169.254",
		"192.168.1.1", "10.1.2.3", "100.64.0.1", "[fd00::1]", "[fe80::1]", "[64:ff9b::a00:1]", "0.0.0.0"} {
		if got := fetch(c, "http://"+h+":"+port+"/"); !strings.HasSuffix(got, "EOF") { // a page would look like the site's own
			t.Errorf("%s: %s", h, got)
		}
		if got := fetch(c, "https://"+h+":"+port+"/"); !strings.Contains(got, "Forbidden") {
			t.Errorf("https %s: %s", h, got)
		}
	}
	if got := open.Denied(); len(got) != 15 || !slices.Contains(got, "rebind.test:"+port) || len(open.Denied()) != 0 {
		t.Errorf("denied %d: %v", len(got), got)
	}
	for _, h := range []string{"blocked.test", "nowhere.test", "2130706433"} {
		if got := fetch(c, "http://"+h+"/"); !strings.HasSuffix(got, "EOF") {
			t.Errorf("%s: %s", h, got)
		}
	}
	if got := open.Denied(); got != nil {
		t.Errorf("denied %v", got)
	}

	asked.Store(0)
	closed := &Proxy{Resolve: resolve, Network: spec.Network{Default: "deny", Allow: []spec.Destination{{Host: "127.0.0.1", Port: n}, {Host: "listed.test", Port: n}}}}
	c = viaProxy(t, closed)
	if got := fetch(c, site.URL); got != "200 PRIVATE 127.0.0.1:"+port {
		t.Errorf("listed by address: %s", got)
	}
	for _, u := range []string{"http://127.0.0.1:1/", "http://[::1]:" + port, "http://other.test:" + port, "http://other.test"} {
		if got := fetch(c, u); !strings.HasSuffix(got, "EOF") {
			t.Errorf("%s: %s", u, got)
		}
	}
	if asked.Load() != 0 {
		t.Error("looked up a name that is not listed, which can carry data out")
	}
	closed.Denied()
	if got, denied := fetch(c, "http://listed.test:"+port), closed.Denied(); !strings.HasSuffix(got, "EOF") || !slices.Equal(denied, []string{"listed.test:" + port}) {
		t.Errorf("a listed name with a private address: %s, denied %v", got, denied)
	}
}

// A tunnel goes to the address that was checked, however the name changes.
func TestProxyTunnel(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	a := echo.Addr().(*net.TCPAddr)
	p := &Proxy{Network: spec.Network{Default: "deny", Allow: []spec.Destination{{Host: "127.0.0.1", Port: a.Port}}}}
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	defer l.Close()
	go p.Serve(l)
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\nearly ", a, a) // data right behind the request
	r := bufio.NewReader(c)
	if line, _ := r.ReadString('\n'); !strings.Contains(line, "200") {
		t.Fatal(line)
	}
	r.ReadString('\n')
	io.WriteString(c, "late")
	c.(*net.TCPConn).CloseWrite()
	if got, err := io.ReadAll(r); string(got) != "early late" || err != nil {
		t.Errorf("%q %v", got, err)
	}
	if got := fetch(viaProxy(t, p), "http://"+l.Addr().String()); !strings.HasSuffix(got, "EOF") {
		t.Error(got)
	}
}
