//go:build kwokcheck

package kwok_test

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// fault is what a proxy does to a connection in place of plain forwarding.
// The zero value forwards.
type fault struct {
	// stall accepts the connection and forwards nothing in either
	// direction: the peer of a network that drops every packet.
	stall bool
	// cutAfter, when above zero, closes the connection once that many
	// bytes came back from the API server. The TLS handshake of this
	// cluster is about 2,000 of them.
	cutAfter int64
	// delay holds every chunk from the API server for that long.
	delay time.Duration
	// first, when above zero, limits the fault to that many connections,
	// counted from the moment the fault was set. Later ones are forwarded.
	first int
}

// proxy forwards TCP connections to the API server of the KWOK cluster and
// breaks them on demand. It forwards bytes and reads none of them, so TLS
// stays between refresh and the real API server.
type proxy struct {
	t        *testing.T
	listener net.Listener
	target   string

	mu     sync.Mutex
	fault  fault
	seen   int // connections since the fault was set
	conns  map[net.Conn]struct{}
	frozen bool
	wg     sync.WaitGroup
}

// newProxy starts a proxy in front of the API server of c. It stops when
// the test ends.
func (c *cluster) newProxy(t *testing.T) *proxy {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("the proxy cannot listen: %v", err)
	}
	p := &proxy{t: t, listener: listener, target: hostPort(t, c.server), conns: map[net.Conn]struct{}{}}
	p.wg.Go(p.accept)
	t.Cleanup(p.close)
	return p
}

func (p *proxy) accept() {
	for {
		client, err := p.listener.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		p.seen++
		f := p.fault
		if f.first > 0 && p.seen > f.first {
			f = fault{}
		}
		p.conns[client] = struct{}{}
		p.mu.Unlock()
		p.wg.Go(func() { p.serve(client, f) })
	}
}

// serve forwards one connection under a fault.
func (p *proxy) serve(client net.Conn, f fault) {
	defer p.forget(client)
	if f.stall {
		// Hold the connection open and say nothing, until the proxy
		// closes it.
		_, _ = io.Copy(io.Discard, client)
		return
	}
	server, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(context.Background(), "tcp", p.target)
	if err != nil {
		return
	}
	p.mu.Lock()
	p.conns[server] = struct{}{}
	p.mu.Unlock()
	defer p.forget(server)
	done := make(chan struct{}, 2)
	go func() { p.pipe(server, client, fault{}); done <- struct{}{} }()
	go func() { p.pipe(client, server, f); done <- struct{}{} }()
	<-done
	// One direction ended: close both ends so that the other one ends too.
	_ = client.Close()
	_ = server.Close()
	<-done
}

// pipe copies from src to dst under a fault, until either end closes.
func (p *proxy) pipe(dst, src net.Conn, f fault) {
	buf := make([]byte, 16<<10)
	var sent int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if f.delay > 0 {
				time.Sleep(f.delay)
			}
			for p.isFrozen() {
				time.Sleep(10 * time.Millisecond)
			}
			chunk := buf[:n]
			if f.cutAfter > 0 && sent+int64(n) >= f.cutAfter {
				_, _ = dst.Write(chunk[:f.cutAfter-sent])
				return
			}
			if _, werr := dst.Write(chunk); werr != nil {
				return
			}
			sent += int64(n)
		}
		if err != nil {
			return
		}
	}
}

func (p *proxy) isFrozen() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.frozen
}

func (p *proxy) forget(conn net.Conn) {
	_ = conn.Close()
	p.mu.Lock()
	delete(p.conns, conn)
	p.mu.Unlock()
}

// set makes f the fault of the connections that come from now on.
func (p *proxy) set(f fault) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fault, p.seen = f, 0
}

// drop closes every open connection, as a load balancer that restarts.
func (p *proxy) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for conn := range p.conns {
		_ = conn.Close()
	}
}

// freeze stops the bytes of every open connection without closing it, as
// a network that starts to drop packets. thaw lets them go on.
func (p *proxy) freeze() { p.setFrozen(true) }
func (p *proxy) thaw()   { p.setFrozen(false) }

func (p *proxy) setFrozen(frozen bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frozen = frozen
}

// stopListening closes the port: a connection to it is refused.
func (p *proxy) stopListening() { _ = p.listener.Close() }

func (p *proxy) close() {
	p.stopListening()
	p.thaw()
	p.drop()
	p.wg.Wait()
}

// url is the address of the proxy, as the server of a kubeconfig.
func (p *proxy) url() string { return "https://" + p.listener.Addr().String() }

// hostPort returns the host and the port of an https URL.
func hostPort(t *testing.T, server string) string {
	t.Helper()
	const scheme = "https://"
	if len(server) <= len(scheme) || server[:len(scheme)] != scheme {
		t.Fatalf("the API server %q is not an https URL", server)
	}
	return server[len(scheme):]
}

// kubeconfigVia writes a copy of the kubeconfig of the cluster whose
// server is the proxy, and returns its path. The certificate of the API
// server names 127.0.0.1, which is the address of the proxy too.
func (c *cluster) kubeconfigVia(t *testing.T, p *proxy) string {
	t.Helper()
	raw, err := clientcmd.LoadFromFile(c.kubeconfig)
	if err != nil {
		t.Fatalf("loading %s: %v", c.kubeconfig, err)
	}
	for _, entry := range raw.Clusters {
		entry.Server = p.url()
	}
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*raw, path); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	return path
}

// clientVia returns a client that reaches the API server through the proxy.
func (c *cluster) clientVia(t *testing.T, p *proxy) kubernetes.Interface {
	t.Helper()
	cfg, err := clientcmd.BuildConfigFromFlags("", c.kubeconfigVia(t, p))
	if err != nil {
		t.Fatalf("the config through the proxy: %v", err)
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("the client through the proxy: %v", err)
	}
	return client
}
