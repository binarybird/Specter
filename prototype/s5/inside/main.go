// Command inside runs in a sandbox. It is static, so that any image can hold it.
//
//	inside run CMD...   runs CMD, and passes connections to 127.0.0.1:3128 to the host's proxy
//	inside tar DIR      writes the files of DIR to standard output
//	inside try ADDRESS  connects directly, and says what happens
//	inside get URL      fetches through the proxy, and prints status and the first line
//	inside eat MB       uses memory
package main

import (
	"archive/tar"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	arg := os.Args[2]
	switch os.Args[1] {
	case "run":
		l, err := net.Listen("tcp", "127.0.0.1:3128")
		check(err)
		go forward(l)
		cmd := exec.Command(arg, os.Args[3:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		check(cmd.Start())
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
		go func() {
			for s := range signals {
				cmd.Process.Signal(s)
			}
		}()
		cmd.Wait()
		os.Exit(cmd.ProcessState.ExitCode())
	case "tar":
		w := tar.NewWriter(os.Stdout)
		check(w.AddFS(os.DirFS(arg)))
		check(w.Close())
	case "try":
		c, err := net.DialTimeout("tcp", arg, 2*time.Second)
		if err == nil {
			c.Close()
			fmt.Println("REACHED", arg)
			return
		}
		fmt.Println("no:", err)
	case "get":
		proxy, _ := url.Parse("http://127.0.0.1:3128")
		c := http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) { return proxy, nil }}}
		res, err := c.Get(arg)
		if err != nil {
			fmt.Println("error:", err)
			return
		}
		b, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		line, _, _ := strings.Cut(string(b), "\n")
		fmt.Println(res.StatusCode, line)
	case "eat":
		n, _ := strconv.Atoi(arg)
		b := make([]byte, n<<20)
		for i := range b {
			b[i] = 1
		}
		fmt.Println("ate", n)
	}
}

func forward(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			up, err := net.Dial("unix", "/run/specter/proxy.sock")
			if err != nil {
				return
			}
			defer up.Close()
			go func() {
				io.Copy(up, c)
				up.(*net.UnixConn).CloseWrite()
			}()
			io.Copy(c, up)
		}()
	}
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "inside:", err)
		os.Exit(125)
	}
}
