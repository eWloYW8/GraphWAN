package controltransport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/eWloYW8/GraphWAN/internal/pki"
	"github.com/eWloYW8/GraphWAN/internal/store"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func testServerTLS(t *testing.T) (*tls.Config, *x509.CertPool) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ca, err := pki.LoadOrCreate(db)
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg, err := ca.ServerTLS([]string{"127.0.0.1", "localhost"})
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca.PEM) {
		t.Fatal("failed to parse CA")
	}
	return tlsCfg, roots
}

func TestPendingPoolPerIPCapAndIsolation(t *testing.T) {
	pool := newPendingPool(128)
	var held []string
	for range maxPendingPerIP {
		host, ok := pool.acquire("192.0.2.1:12345")
		if !ok {
			t.Fatal("failed to acquire within per-IP limit")
		}
		held = append(held, host)
	}
	if _, ok := pool.acquire("192.0.2.1:54321"); ok {
		t.Fatal("exceeded per-IP pending cap")
	}
	// Another IP is unaffected.
	other, ok := pool.acquire("192.0.2.2:1111")
	if !ok {
		t.Fatal("unrelated IP blocked by first IP")
	}
	pool.release(other)
	// Loopback (e.g. local reverse proxy) is exempt from the per-IP cap while still bounded by global limit.
	var loopbackHeld []string
	for range maxPendingPerIP + 4 {
		host, ok := pool.acquire("127.0.0.1:443")
		if !ok || host != "" {
			t.Fatalf("loopback should bypass per-IP cap: host=%q ok=%v", host, ok)
		}
		loopbackHeld = append(loopbackHeld, host)
	}
	for _, h := range loopbackHeld {
		pool.release(h)
	}
	for _, h := range held {
		pool.release(h)
	}
	if _, ok := pool.acquire("192.0.2.1:9999"); !ok {
		t.Fatal("pool did not release slots")
	}
}

func TestGRPCAndWebSocketTunnelsAndPerIPIsolation(t *testing.T) {
	tlsCfg, roots := testServerTLS(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok"))
	})
	srv := NewServer(ln, handler, tlsCfg)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve()
	}()
	t.Cleanup(func() {
		srv.Close()
		<-done
		srv.Wait()
	})

	addr := ln.Addr().String()
	// Verify gRPC and WebSocket tunnels both carry inner HTTPS requests.
	for _, kind := range []string{"tcp", "websocket", "wss", "grpc"} {
		t.Run(kind, func(t *testing.T) {
			tr := &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13},
				DialContext:     DialContext(kind, roots, "127.0.0.1"),
			}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
			resp, err := client.Get("https://" + addr + "/ping")
			if err != nil {
				t.Fatalf("%s request failed: %v", kind, err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || string(body) != "ok" {
				t.Fatalf("%s unexpected response: %d %q", kind, resp.StatusCode, body)
			}
		})
	}

	// Open >maxPendingPerIP stalled gRPC tunnel handshakes over loopback (simulating a local reverse proxy).
	// Loopback must remain exempt from the per-IP cap, and direct TLS HTTPS (peeks pool) must stay responsive.
	stallCtx, stallCancel := context.WithCancel(context.Background())
	defer stallCancel()
	var conns []*grpc.ClientConn
	for range 2 {
		cc, err := grpc.NewClient("passthrough:///"+addr,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithNoProxy(), grpc.WithDisableServiceConfig())
		if err != nil {
			t.Fatal(err)
		}
		defer cc.Close()
		conns = append(conns, cc)
		for range 10 {
			st, err := cc.NewStream(stallCtx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, GRPCMethod)
			if err != nil {
				t.Fatal(err)
			}
			if hdr, err := st.Header(); err != nil || len(hdr.Get("graphwan-protocol")) != 1 {
				t.Fatalf("expected loopback reverse-proxy gRPC stream to succeed: hdr=%v err=%v", hdr, err)
			}
		}
	}
	// Direct TLS HTTPS (using peeks pool, not tunnels pool) must still succeed immediately!
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13}}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr, Timeout: 3 * time.Second}).Get("https://" + addr + "/direct")
	if err != nil {
		t.Fatalf("direct HTTPS blocked by stalled gRPC tunnels: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("direct HTTPS status=%d", resp.StatusCode)
	}

	// Send an invalid/truncated TLS frame on a gRPC stream and cancel stalled streams;
	// Shutdown must return promptly without deadlocking grpc.Server.Stop().
	stallCancel()
	badCtx, badCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer badCancel()
	badStream, err := conns[0].NewStream(badCtx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, GRPCMethod)
	if err == nil {
		_ = badStream.SendMsg(&wrapperspb.BytesValue{Value: []byte("not-a-tls-hello")})
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srv.Shutdown(shutdownCtx)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("server did not shut down cleanly")
	}
}

func TestShutdownFlushesInFlightResponse(t *testing.T) {
	tlsCfg, roots := testServerTLS(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(202)
		_, _ = w.Write([]byte(`{"restarting":true}`))
	})
	srv := NewServer(ln, handler, tlsCfg)
	done := make(chan error, 1)
	go func() { done <- srv.Serve() }()

	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13}}
	defer tr.CloseIdleConnections()
	respCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get("https://" + ln.Addr().String() + "/join")
		if err != nil {
			errCh <- err
			return
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		respCh <- string(body)
	}()

	<-started
	// Trigger Shutdown while the handler is still active, then let the handler respond.
	shutDone := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
		close(shutDone)
	}()
	time.Sleep(50 * time.Millisecond)
	close(release)

	select {
	case err := <-errCh:
		t.Fatalf("in-flight response dropped during Shutdown: %v", err)
	case body := <-respCh:
		if body != `{"restarting":true}` {
			t.Fatalf("unexpected body %q", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for response")
	}
	<-shutDone
	<-done
	srv.Wait()
}
