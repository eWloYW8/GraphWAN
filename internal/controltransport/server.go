package controltransport

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/eWloYW8/GraphWAN/internal/transport"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

const (
	maxPendingPeeks   = 128
	maxPendingTunnels = 128
	maxPendingPerIP   = 16
)

type grpcAbortKey struct{}

type pendingPool struct {
	mu    sync.Mutex
	total int
	limit int
	perIP map[string]int
}

func newPendingPool(limit int) *pendingPool {
	return &pendingPool{limit: limit, perIP: make(map[string]int)}
}

func (p *pendingPool) acquire(addr string) (string, bool) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.Unmap().IsLoopback() {
		host = ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.total >= p.limit || (host != "" && p.perIP[host] >= maxPendingPerIP) {
		return "", false
	}
	p.total++
	if host != "" {
		p.perIP[host]++
	}
	return host, true
}

func (p *pendingPool) release(host string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if host != "" {
		if p.perIP[host] > 1 {
			p.perIP[host]--
		} else {
			delete(p.perIP, host)
		}
	}
	if p.total > 0 {
		p.total--
	}
}

// Server multiplexes direct TLS, plaintext WebSocket and HTTP/2 gRPC on one
// socket. HTTPS also accepts outer WSS. Tunnels terminate at a separate inner
// TLS listener: their headers can never substitute for a verified client cert,
// and the inner handler cannot recursively open more tunnels.
type Server struct {
	listener                         net.Listener
	tlsConfig                        *tls.Config
	plain, secure, inner             *queueListener
	plainHTTP, secureHTTP, innerHTTP *http.Server
	grpc                             *grpc.Server
	peeks, tunnels                   *pendingPool
	mu                               sync.Mutex
	draining                         atomic.Bool
	closed                           bool
	connections                      map[net.Conn]struct{}
	closeOnce                        sync.Once
	wg                               sync.WaitGroup
}

func NewServer(listener net.Listener, handler http.Handler, config *tls.Config) *Server {
	s := &Server{
		listener:    listener,
		tlsConfig:   config.Clone(),
		peeks:       newPendingPool(maxPendingPeeks),
		tunnels:     newPendingPool(maxPendingTunnels),
		connections: make(map[net.Conn]struct{}),
	}
	s.plain, s.secure, s.inner = newListener(listener.Addr()), newListener(listener.Addr()), newListener(listener.Addr())
	s.grpc = grpc.NewServer(grpc.UnknownServiceHandler(s.acceptGRPC), grpc.MaxRecvMsgSize(maxChunk+4), grpc.MaxSendMsgSize(maxChunk+4), grpc.MaxConcurrentStreams(16), grpc.MaxHeaderListSize(8192))
	outer := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == WebSocketPath:
			s.acceptWebSocket(w, r)
		case r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc"):
			// The outer gRPC is only a byte carrier; authentication happens
			// inside its TLS stream, even when reached through a proxy.
			rc := http.NewResponseController(w)
			if rc.SetReadDeadline(time.Time{}) != nil || rc.SetWriteDeadline(time.Time{}) != nil {
				http.Error(w, "stream deadlines unavailable", 500)
				return
			}
			var abortMu sync.Mutex
			finished := false
			abort := func() {
				abortMu.Lock()
				if !finished {
					past := time.Now().Add(-time.Second)
					_ = rc.SetWriteDeadline(past)
					_ = rc.SetReadDeadline(past)
				}
				abortMu.Unlock()
			}
			defer func() {
				abortMu.Lock()
				finished = true
				abortMu.Unlock()
			}()
			s.grpc.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), grpcAbortKey{}, abort)))
		case r.TLS != nil:
			handler.ServeHTTP(w, r)
		default:
			http.Error(w, "HTTPS required", http.StatusUpgradeRequired)
		}
	})
	newHTTP := func(h http.Handler) *http.Server {
		return &http.Server{
			Handler:           h,
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       90 * time.Second,
			MaxHeaderBytes:    32 << 10,
			HTTP2: &http.HTTP2Config{
				MaxConcurrentStreams: 16,
				SendPingTimeout:      30 * time.Second,
				PingTimeout:          15 * time.Second,
				WriteByteTimeout:     10 * time.Second,
			},
		}
	}
	s.plainHTTP, s.secureHTTP, s.innerHTTP = newHTTP(outer), newHTTP(outer), newHTTP(handler)
	s.secureHTTP.TLSConfig = config.Clone()
	s.plainHTTP.Protocols = new(http.Protocols)
	s.plainHTTP.Protocols.SetHTTP1(true)
	s.plainHTTP.Protocols.SetUnencryptedHTTP2(true)
	// WebSocket upgrades require HTTP/1.1 on the *inner* connection.
	s.innerHTTP.Protocols = new(http.Protocols)
	s.innerHTTP.Protocols.SetHTTP1(true)
	return s
}

func (s *Server) track(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		c.Close()
		return false
	}
	s.connections[c] = struct{}{}
	return true
}
func (s *Server) untrack(c net.Conn) { s.mu.Lock(); delete(s.connections, c); s.mu.Unlock() }

func (s *Server) Serve() error {
	defer func() {
		if !s.draining.Load() {
			s.Close()
		}
	}()
	for _, serve := range []func() error{
		func() error { return s.plainHTTP.Serve(s.plain) },
		func() error { return s.secureHTTP.ServeTLS(s.secure, "", "") },
		func() error { return s.innerHTTP.Serve(s.inner) },
	} {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			serve()
			if !s.draining.Load() {
				s.Close()
			}
		}()
	}
	backoff := 5 * time.Millisecond
	for {
		c, err := s.listener.Accept()
		if err != nil {
			if transport.IsTransientAcceptError(err) {
				slog.Warn("controller TCP accept transient error", "error", err)
				timer := time.NewTimer(backoff)
				select {
				case <-timer.C:
				case <-s.plain.done:
					timer.Stop()
					return net.ErrClosed
				}
				backoff = min(backoff*2, time.Second)
				continue
			}
			return err
		}
		backoff = 5 * time.Millisecond
		if err := transport.ConfigureTCP(c); err != nil {
			slog.Warn("failed to configure accepted controller TCP connection", "remote", c.RemoteAddr(), "error", err)
			c.Close()
			continue
		}
		host, ok := s.peeks.acquire(c.RemoteAddr().String())
		if !ok {
			c.Close()
			continue
		}
		if !s.track(c) {
			s.peeks.release(host)
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer s.peeks.release(host)
			handed := false
			defer func() {
				if !handed {
					c.Close()
					s.untrack(c)
				}
			}()
			c.SetReadDeadline(time.Now().Add(5 * time.Second))
			r := bufio.NewReaderSize(c, 1024)
			prefix, err := r.Peek(1)
			if err != nil {
				c.Close()
				return
			}
			c.SetReadDeadline(time.Time{})
			target := s.plain
			if prefix[0] == 22 {
				target = s.secure
			} else if prefix[0] != 'G' && prefix[0] != 'P' {
				c.Close()
				return
			}
			handed = target.put(&bufferedConn{Conn: c, reader: r, release: sync.OnceFunc(func() { s.untrack(c) })})
		}()
	}
}

// Shutdown drains active short-lived HTTP handlers (such as /api/v1/servers/join)
// up to ctx before forcibly closing remaining connections and listeners.
func (s *Server) Shutdown(ctx context.Context) error {
	s.draining.Store(true)
	s.listener.Close()
	_ = s.innerHTTP.Shutdown(ctx)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = s.plainHTTP.Shutdown(ctx) }()
	go func() { defer wg.Done(); _ = s.secureHTTP.Shutdown(ctx) }()
	wg.Wait()
	return s.Close()
}

func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		connections := make([]net.Conn, 0, len(s.connections))
		for c := range s.connections {
			connections = append(connections, c)
		}
		s.mu.Unlock()
		s.listener.Close()
		s.plain.Close()
		s.secure.Close()
		s.inner.Close()
		for _, c := range connections {
			c.Close()
		}
		s.plainHTTP.Close()
		s.secureHTTP.Close()
		s.innerHTTP.Close()
		s.grpc.Stop()
	})
	return nil
}

// Wait is called after Serve returns and Close has interrupted pending I/O.
func (s *Server) Wait() { s.wg.Wait() }

func (s *Server) acceptWebSocket(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" || r.Header.Get("Origin") != "" || r.URL.RawQuery != "" || r.URL.ForceQuery || r.Header.Get("Sec-WebSocket-Protocol") != WebSocketProtocol {
		http.Error(w, "control tunnel required", http.StatusBadRequest)
		return
	}
	host, ok := s.tunnels.acquire(r.RemoteAddr)
	if !ok {
		http.Error(w, "too many pending tunnels", http.StatusServiceUnavailable)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{WebSocketProtocol}, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		s.tunnels.release(host)
		return
	}
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	c := webSocketConn(ws, local, address(r.RemoteAddr))
	s.acceptTunnel(c, host)
	c.wait()
}

func (s *Server) acceptGRPC(_ any, stream grpc.ServerStream) error {
	method, _ := grpc.MethodFromServerStream(stream)
	md, _ := metadata.FromIncomingContext(stream.Context())
	if method != GRPCMethod || len(md.Get("origin")) != 0 {
		return status.Error(codes.PermissionDenied, "control tunnel required")
	}
	p, ok := peer.FromContext(stream.Context())
	if !ok || p.Addr == nil {
		return status.Error(codes.Internal, "missing peer address")
	}
	host, acquired := s.tunnels.acquire(p.Addr.String())
	if !acquired {
		return status.Error(codes.ResourceExhausted, "too many pending tunnels")
	}
	if err := stream.SendHeader(metadata.Pairs("graphwan-protocol", GRPCProtocol)); err != nil {
		s.tunnels.release(host)
		return err
	}
	abort, _ := stream.Context().Value(grpcAbortKey{}).(func())
	if abort == nil {
		abort = func() {}
	}
	c := grpcConn(stream, abort, s.listener.Addr(), p.Addr)
	s.acceptTunnel(c, host)
	c.wait()
	return nil
}

// The caller holds a pending tunnel slot. A verified inner TLS handshake releases
// it; enrollment can then run without a certificate, while /agent/control still
// enforces the controller's normal mTLS identity and revocation checks.
func (s *Server) acceptTunnel(c *tunnelConn, host string) {
	if !s.track(c) {
		s.tunnels.release(host)
		return
	}
	defer s.untrack(c)
	defer c.Close()
	config := s.tlsConfig.Clone()
	config.NextProtos = []string{"http/1.1"}
	inner := tls.Server(c, config)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := inner.HandshakeContext(ctx)
	cancel()
	s.tunnels.release(host)
	if err != nil {
		return
	}
	if !s.inner.put(inner) {
		return
	}
	<-c.done
}

type bufferedConn struct {
	net.Conn
	reader  *bufio.Reader
	release func()
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
func (c *bufferedConn) Close() error               { err := c.Conn.Close(); c.release(); return err }

type queueListener struct {
	addr     net.Addr
	incoming chan net.Conn
	done     chan struct{}
	once     sync.Once
}

func newListener(addr net.Addr) *queueListener {
	return &queueListener{addr: addr, incoming: make(chan net.Conn), done: make(chan struct{})}
}
func (l *queueListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.incoming:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *queueListener) put(c net.Conn) bool {
	select {
	case l.incoming <- c:
		return true
	case <-l.done:
		return false
	}
}
func (l *queueListener) Addr() net.Addr { return l.addr }
func (l *queueListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }

// Closed is useful to callers sharing shutdown handling with net/http.Server.
func Closed(err error) bool {
	return errors.Is(err, net.ErrClosed) || errors.Is(err, http.ErrServerClosed)
}
