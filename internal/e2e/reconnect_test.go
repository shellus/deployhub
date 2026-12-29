//go:build unix

package e2e

import (
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// flakyProxy 是可随时切断全部连接的 TCP 转发器，用于模拟部署期间断网。
type flakyProxy struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
	count int
}

func newFlakyProxy(t *testing.T, target string) *flakyProxy {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &flakyProxy{Listener: l}
	t.Cleanup(func() { l.Close(); p.cut() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", target)
			if err != nil {
				in.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, in, out)
			p.count++
			p.mu.Unlock()
			go func() { _, _ = io.Copy(out, in); out.Close() }()
			go func() { _, _ = io.Copy(in, out); in.Close() }()
		}
	}()
	return p
}

func (p *flakyProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
	p.conns = nil
}

func (p *flakyProxy) accepted() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.count
}

func TestReceiptsResumeAfterNetworkCuts(t *testing.T) {
	app := appName()
	n := newNode(t, "e2e-node-1", app, `echo x >> runs; for i in $(seq 1 40); do echo "line-$i."; sleep 0.1; done`, "")
	hub, _ := url.Parse(hubURL)
	proxy := newFlakyProxy(t, hub.Host)
	n.write("config.yaml", strings.Replace(n.read("config.yaml"), hub.Host, proxy.Addr().String(), 1), 0o600)
	n.start()

	type result struct {
		out  string
		code int
	}
	done := make(chan result, 1)
	go func() { o, c := pub(app, "v1"); done <- result{o, c} }()
	eventually(t, "开始执行", func() bool { return n.read("runs") == "x\n" })
	proxy.cut()
	eventually(t, "首次重连", func() bool { return proxy.accepted() == 2 })
	proxy.cut()

	got := <-done
	expect(t, got.out, got.code, 0, "e2e-node-1: succeeded")
	if proxy.accepted() < 3 {
		t.Fatalf("仅建立 %d 次连接，未覆盖重连", proxy.accepted())
	}
	if n.read("runs") != "x\n" {
		t.Fatalf("断网不应重复执行: %q", n.read("runs"))
	}
	var lines []string
	for _, l := range strings.Split(got.out, "\n") {
		if strings.Contains(l, "line-") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 40 || !strings.HasSuffix(lines[0], "line-1.") || !strings.HasSuffix(lines[39], "line-40.") {
		t.Fatalf("日志丢失或重复，共 %d 行:\n%s", len(lines), got.out)
	}
}
