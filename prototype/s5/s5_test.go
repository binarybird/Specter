package s5

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// DOCKER_HOST must name a rootless Docker.

const browser = "mcr.microsoft.com/playwright/mcp@sha256:e2b408bd18452f9fcdbdda0d00c8377c430aaa6525cdc647e06557e4ec240fd3"

var helper string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "s5-")
	if err != nil {
		panic(err)
	}
	os.Chmod(dir, 0o755)
	helper = filepath.Join(dir, "inside")
	cmd := exec.Command("go", "build", "-o", helper, "./inside")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func (p *Proxy) serve(t *testing.T) (dir string) {
	dir = t.TempDir()
	os.Chmod(dir, 0o755)
	l, err := net.Listen("unix", filepath.Join(dir, "proxy.sock"))
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(filepath.Join(dir, "proxy.sock"), 0o666)
	if p.Resolve == nil {
		p.Resolve = func(ctx context.Context, h string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
		}
	}
	s := &http.Server{Handler: p}
	go s.Serve(l)
	t.Cleanup(func() { s.Close() })
	return dir
}

// strict is every restriction that a sandbox has.
func strict(sock string) []string {
	return []string{"run", "--rm", "-i", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--user=1000:1000", "--network=none", "--ipc=private",
		"--cpus=1", "--memory=256m", "--memory-swap=256m", "--pids-limit=64", "--tmpfs=/tmp:size=32m,mode=1777,nosuid,nodev", "--tmpfs=/home:size=32m,mode=1777,nosuid,nodev", "-e=HOME=/home",
		"-v=" + helper + ":/.specter/inside:ro", "-v=" + sock + ":/run/specter:ro"}
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(c, "docker", args...).CombinedOutput()
	s := strings.TrimSpace(string(out))
	if err != nil {
		s += " (" + err.Error() + ")"
	}
	return s
}

func inside(t *testing.T, sock, script string) string {
	t.Helper()
	return docker(t, append(strict(sock), "--entrypoint=/.specter/inside", "alpine:3", "run", "sh", "-c", script)...)
}

func has(t *testing.T, what, got string, want ...string) {
	t.Helper()
	t.Logf("%s:\n%s", what, got)
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("%s lacks %q", what, w)
		}
	}
}

func TestPrivileges(t *testing.T) {
	sock := (&Proxy{}).serve(t)
	has(t, "identity", inside(t, sock, `id -u; cat /proc/self/uid_map; grep -E "CapEff|CapBnd|NoNewPrivs|Seccomp:" /proc/self/status; touch /x; touch /usr/x; touch /tmp/ok && echo tmp ok; mount -t tmpfs x /mnt; unshare -Ur id; ls /var/run/docker.sock /run/docker.sock`),
		"CapEff:\t0000000000000000", "CapBnd:\t0000000000000000", "NoNewPrivs:\t1", "Seccomp:\t2", "/x: Read-only", "tmp ok", "docker.sock: No such")
	has(t, "mounts that name host paths", inside(t, sock, `grep -E "specter" /proc/self/mountinfo; ls -la /run/specter; echo x > /run/specter/y`), "Read-only")
	has(t, "on the host", docker(t, "info", "--format", "{{.SecurityOptions}}"), "rootless", "seccomp")
}

func TestLimits(t *testing.T) {
	sock := (&Proxy{}).serve(t)
	has(t, "limits", inside(t, sock, `cat /sys/fs/cgroup/cpu.max /sys/fs/cgroup/memory.max /sys/fs/cgroup/pids.max`), "100000 100000", "268435456", "64")
	has(t, "memory", inside(t, sock, `/.specter/inside eat 400; echo "exit $?"; grep oom_kill /sys/fs/cgroup/memory.events; echo still here`), "exit 137", "oom_kill 1", "still here")
	has(t, "processes", inside(t, sock, `for i in $(seq 100); do sleep 3 & done; echo end`), "can't fork")
	has(t, "disk", inside(t, sock, `dd if=/dev/zero of=/tmp/big bs=1M count=100; ls -l /tmp/big`), "No space left")
	has(t, "tmpfs counts as memory", inside(t, sock, `a=$(cat /sys/fs/cgroup/memory.current); dd if=/dev/zero of=/tmp/big bs=1M count=30 2>/dev/null; echo $((($(cat /sys/fs/cgroup/memory.current)-a)>>20)) MiB more`), "MiB more")
	t.Logf("a cap on the image's writable layer: %s", docker(t, "run", "--rm", "--storage-opt=size=32m", "alpine:3", "dd", "if=/dev/zero", "of=/big", "bs=1M", "count=100"))
	start := time.Now()
	c, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	exec.CommandContext(c, "docker", append(strict(sock), "--name=s5-orphan", "--entrypoint=sleep", "alpine:3", "300")...).Run()
	has(t, "a sandbox whose client was killed", docker(t, "ps", "--filter=name=s5-orphan", "--format", "{{.Names}}"))
	has(t, "removal", docker(t, "rm", "-f", "s5-orphan"))
	t.Log(time.Since(start))
}

func TestDirectNetwork(t *testing.T) {
	// A service on this machine that listens on every address.
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	c, _ := net.Dial("udp", "192.0.2.1:9")
	lan := c.LocalAddr().(*net.UDPAddr).IP.String()
	docker(t, "network", "create", "--internal", "s5-a")
	docker(t, "network", "create", "--internal", "s5-b")
	defer docker(t, "network", "rm", "s5-a", "s5-b")
	docker(t, "run", "-d", "--rm", "--name=s5-other", "--network=s5-b", "alpine:3", "nc", "-lk", "-p", "80", "-e", "true")
	defer docker(t, "rm", "-f", "s5-other")
	other := docker(t, "inspect", "s5-other", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}")
	gw := docker(t, "network", "inspect", "s5-a", "--format", "{{(index .IPAM.Config 0).Gateway}}")
	targets := []string{fmt.Sprintf("127.0.0.1:%d", port), fmt.Sprintf("%s:%d", lan, port), fmt.Sprintf("10.0.2.2:%d", port), fmt.Sprintf("%s:%d", gw, port),
		gw + ":22", other + ":80", "169.254.169.254:80", "1.1.1.1:443", "example.com:443", "[2606:4700:4700::1111]:443"}
	script := "ip -o addr;"
	for _, a := range targets {
		script += " /.specter/inside try " + a + ";"
	}
	sock := (&Proxy{}).serve(t)
	got := inside(t, sock, script)
	has(t, "no network", got)
	if strings.Contains(got, "REACHED") {
		t.Error("reached something")
	}
	args := strict(sock)
	for i, a := range args {
		if a == "--network=none" {
			args[i] = "--network=s5-a"
		}
	}
	t.Logf("for comparison, an internal network:\n%s", docker(t, append(args, "--entrypoint=sh", "alpine:3", "-c", script)...))
	t.Logf("for comparison, the default network:\n%s", docker(t, "run", "--rm", "-v="+helper+":/.specter/inside:ro", "alpine:3", "sh", "-c", script))
}

func TestProxyRules(t *testing.T) {
	secret, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go http.Serve(secret, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "PRIVATE") }))
	port := secret.Addr().(*net.TCPAddr).Port
	resolve := func(ctx context.Context, h string) ([]netip.Addr, error) {
		switch h {
		case "rebind.test":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		case "mixed.test":
			return []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("10.0.0.1")}, nil
		}
		return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
	}
	open := &Proxy{AllowPublic: true, Resolve: resolve}
	closed := &Proxy{Allow: []string{"example.com:443", fmt.Sprintf("127.0.0.1:%d", port)}, Resolve: resolve}
	get := func(sock string, urls ...string) string {
		s := ""
		for _, u := range urls {
			s += " echo '" + u + "'; /.specter/inside get '" + u + "';"
		}
		return inside(t, sock, s)
	}
	at := func(h string) string { return fmt.Sprintf("http://%s:%d/", h, port) }
	bad := []string{at("127.0.0.1"), at("rebind.test"), at("localhost"), at("2130706433"), at("0x7f.1"), at("0"), at("[::1]"), at("[::ffff:127.0.0.1]"), "http://mixed.test/", "http://169.254.169.254/latest/", "https://192.168.1.1/", "http://[fd00::1]/"}
	got := get(open.serve(t), append(bad, "https://example.com/", "http://example.com/")...)
	has(t, "network.default: allow", got, "200 <!doctype html>")
	if strings.Contains(got, "PRIVATE") {
		t.Error("a private address was reached")
	}
	got = get(closed.serve(t), "https://example.com/", "http://example.com/", "https://go.dev/", at("127.0.0.1"), at("rebind.test"))
	has(t, "network.allow", got, "200 <!doctype html>", "NetworkDenied: example.com:80", "200 PRIVATE", "NetworkDenied: rebind.test")
	t.Log(closed.Denied, closed.Opened)
}

// mcp talks to an MCP server over standard input and output.
type mcp struct {
	t    *testing.T
	name string
	in   io.Writer
	out  *bufio.Reader
	id   int
}

func startBrowser(t *testing.T, sock string, more ...string) *mcp {
	t.Helper()
	name := fmt.Sprintf("s5-browser-%d", time.Now().UnixNano())
	args := strict(sock)
	for i, a := range args {
		switch a {
		case "--memory=256m", "--memory-swap=256m":
			args[i] = strings.Replace(a, "256m", "2g", 1)
		case "--pids-limit=64":
			args[i] = "--pids-limit=512"
		case "--cpus=1":
			args[i] = "--cpus=2"
		}
		args[i] = strings.Replace(args[i], "size=32m", "size=256m", 1)
	}
	args = append(args, "--shm-size=512m", "--tmpfs=/artifacts:size=64m,mode=1777", "--name="+name, "--entrypoint=/.specter/inside", browser, "run", "node", "/app/cli.js",
		"--headless", "--browser", "chromium", "--isolated", "--output-dir", "/artifacts", "--proxy-server", "http://127.0.0.1:3128")
	cmd := exec.Command("docker", append(args, more...)...)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	var said bytes.Buffer
	cmd.Stderr = &said
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		docker(t, "rm", "-f", name)
		cmd.Wait()
		if said.Len() > 0 {
			t.Logf("standard error: %.500s", said.String())
		}
	})
	m := &mcp{t: t, name: name, in: in, out: bufio.NewReaderSize(out, 1<<20)}
	m.call("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "s5", "version": "0"}})
	fmt.Fprintln(in, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return m
}

func (m *mcp) call(method string, params any) map[string]any {
	m.t.Helper()
	m.id++
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.id, "method": method, "params": params})
	fmt.Fprintf(m.in, "%s\n", b)
	for {
		line, err := m.out.ReadBytes('\n')
		if err != nil {
			m.t.Fatalf("%s: %v", method, err)
		}
		var r struct {
			ID     int
			Result map[string]any
			Error  any
		}
		if json.Unmarshal(line, &r) == nil && r.ID == m.id {
			if r.Error != nil {
				m.t.Errorf("%s: %v", method, r.Error)
			}
			return r.Result
		}
	}
}

func (m *mcp) tool(name string, args any) (text string, picture []byte) {
	m.t.Helper()
	r := m.call("tools/call", map[string]any{"name": name, "arguments": args})
	all, _ := r["content"].([]any)
	for _, c := range all {
		c := c.(map[string]any)
		if s, ok := c["text"].(string); ok {
			text += s
		}
		if s, ok := c["data"].(string); ok {
			picture, _ = base64.StdEncoding.DecodeString(s)
		}
	}
	return text, picture
}

func TestBrowserOnRealSites(t *testing.T) {
	p := &Proxy{AllowPublic: true}
	start := time.Now()
	m := startBrowser(t, p.serve(t), "--no-sandbox")
	t.Logf("ready after %s", time.Since(start))
	keep := os.Getenv("S5_SHOTS")
	for _, site := range []string{"https://example.com/", "https://en.wikipedia.org/wiki/Garden", "https://github.com/ergo-services/ergo", "https://go.dev/", "https://www.bbc.com/news", "https://developer.mozilla.org/en-US/"} {
		start := time.Now()
		text, _ := m.tool("browser_navigate", map[string]any{"url": site})
		title := ""
		for line := range strings.Lines(text) {
			if strings.Contains(line, "Page Title") {
				title = strings.TrimSpace(line)
			}
		}
		_, shot := m.tool("browser_take_screenshot", map[string]any{"type": "png"})
		t.Logf("%s: %s, snapshot %d KiB, screenshot %d KiB, %s", site, title, len(text)>>10, len(shot)>>10, time.Since(start).Round(time.Millisecond))
		if title == "" || len(shot) < 1000 {
			t.Errorf("%.400s", text)
		}
		if keep != "" {
			os.WriteFile(filepath.Join(keep, fmt.Sprintf("%d.png", start.Unix())), shot, 0o600)
		}
	}
	has(t, "memory and processes", docker(t, "stats", "--no-stream", "--format", "{{.MemUsage}} {{.PIDs}}", m.name))
	out, err := exec.Command("docker", "exec", m.name, "/.specter/inside", "tar", "/artifacts").Output()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for r := tar.NewReader(bytes.NewReader(out)); ; n++ {
		h, err := r.Next()
		if err != nil {
			break
		}
		t.Log("artifact", h.Name, h.Size)
	}
	if n == 0 {
		t.Error("no files came out")
	}
	t.Logf("%d connections, denied: %v", len(p.Opened), p.Denied)
}

// A10, with a site of our own at an address that the profile lists.
func TestTwoBrowsers(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	site := "http://" + l.Addr().String()
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := r.Cookie("who")
		if c == nil {
			http.SetCookie(w, &http.Cookie{Name: "who", Value: r.URL.Query().Get("me")})
			fmt.Fprint(w, "<title>new</title>You are new")
			return
		}
		fmt.Fprintf(w, "<title>known</title>You are %s", c.Value)
	}))
	var wg sync.WaitGroup
	for _, me := range []string{"ann", "ben"} {
		p := &Proxy{Allow: []string{l.Addr().String()}}
		m := startBrowser(t, p.serve(t), "--no-sandbox")
		wg.Go(func() {
			first, _ := m.tool("browser_navigate", map[string]any{"url": site + "/?me=" + me})
			second, _ := m.tool("browser_navigate", map[string]any{"url": site})
			// The page's content is in a file, and navigation only links to it.
			third, _ := m.tool("browser_snapshot", map[string]any{})
			t.Logf("%s, a snapshot: %s", me, third)
			if !strings.Contains(first, "Title: new") || !strings.Contains(second, "Title: known") || !strings.Contains(third, "You are "+me) {
				t.Errorf("%s: %s\n%s", me, first, second)
			}
			other, _ := m.tool("browser_navigate", map[string]any{"url": "https://example.com/"})
			private, _ := m.tool("browser_navigate", map[string]any{"url": "http://192.168.1.1/"})
			t.Logf("%s, a site that is not listed: %.300s\na private address: %.300s\nthe proxy denied %v", me, other, private, p.Denied)
			if len(p.Denied) < 2 {
				t.Error("nothing was denied")
			}
		})
	}
	wg.Wait()
}

// What Chromium does if its own sandbox stays on.
func TestInnerSandbox(t *testing.T) {
	m := startBrowser(t, (&Proxy{AllowPublic: true}).serve(t), "--sandbox")
	text, _ := m.tool("browser_navigate", map[string]any{"url": "https://example.com/"})
	t.Logf("%.600s", text)
}
