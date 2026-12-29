package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/eWloYW8/GraphWAN/internal/model"
	"github.com/eWloYW8/GraphWAN/internal/store"
)

func newTestServer(t *testing.T) (*Server, *store.Store, *http.Cookie, string) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "controller.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	srv, err := New(db, Options{Password: "test-admin-password-1234"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	// Log in as admin to obtain session cookie + CSRF token.
	req := httptest.NewRequest("POST", "https://localhost/api/v1/login", bytes.NewReader([]byte(`{"password":"test-admin-password-1234"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.TLS = &tls.ConnectionState{}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return srv, db, rec.Result().Cookies()[0], out.CSRF
}

func TestPutNetworkNormalizesNilSlices(t *testing.T) {
	srv, db, cookie, csrf := newTestServer(t)
	netID := model.NewID()
	_, err := db.Update(0, func(s *model.State) error {
		s.Networks = append(s.Networks, model.Network{
			ID:     netID,
			Name:   "n1",
			CIDR:   netip.MustParsePrefix("10.10.0.0/24"),
			MTU:    model.DefaultMTU,
			Cipher: model.ChaCha20Poly1305,
			Nodes:  []model.Node{},
			Edges:  []model.Edge{},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"id":%q,"name":"renamed","cidr":"10.10.0.0/24","mtu":1280,"cipher":"chacha20-poly1305"}`, netID)
	req := httptest.NewRequest("PUT", "https://localhost/api/v1/networks/"+string(netID), bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("If-Match", `"1"`)
	req.AddCookie(cookie)
	req.TLS = &tls.ConnectionState{}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("PUT network failed: %d %s", rec.Code, rec.Body.String())
	}
	var got model.State
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Networks[0].Nodes == nil || got.Networks[0].Edges == nil {
		t.Fatalf("expected non-nil slices, got nodes=%v edges=%v", got.Networks[0].Nodes, got.Networks[0].Edges)
	}
}

func TestAgentManualEndpointDedupAndCap(t *testing.T) {
	srv, db, cookie, csrf := newTestServer(t)
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	agentID := model.NewID()
	discoveredURL := "udp://203.0.113.10:24752"
	_, err := db.Update(0, func(s *model.State) error {
		s.Agents = append(s.Agents, model.Agent{
			ID:         agentID,
			Name:       "a1",
			PublicKey:  pub,
			ListenPort: model.DefaultPort,
			Endpoints: []model.Endpoint{{
				ID:        model.NewID(),
				Transport: model.UDP,
				URL:       discoveredURL,
				Source:    model.Observed,
				ExpiresAt: time.Now().Add(time.Minute),
			}},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. patchAgent must allow adding a manual endpoint with the same URL as an existing discovered endpoint,
	//    giving Manual precedence and clearing ExpiresAt.
	patchBody := fmt.Sprintf(`{"manual_endpoints":[{"transport":"udp","url":%q,"expires_at":"2030-01-01T00:00:00Z"}]}`, discoveredURL)
	req := httptest.NewRequest("PATCH", "https://localhost/api/v1/agents/"+string(agentID), bytes.NewReader([]byte(patchBody)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("If-Match", `"1"`)
	req.AddCookie(cookie)
	req.TLS = &tls.ConnectionState{}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("PATCH agent with colliding manual URL failed: %d %s", rec.Code, rec.Body.String())
	}
	state, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Agents[0].Endpoints) != 1 || state.Agents[0].Endpoints[0].Source != model.Manual || !state.Agents[0].Endpoints[0].ExpiresAt.IsZero() {
		t.Fatalf("unexpected endpoints after PATCH: %+v", state.Agents[0].Endpoints)
	}

	// 2. updateEndpoints must deduplicate against Manual and cap total endpoints at model.MaxEndpoints.
	reported := make([]model.Endpoint, 0, model.MaxEndpoints)
	reported = append(reported, model.Endpoint{
		ID:        model.NewID(),
		Transport: model.UDP,
		URL:       discoveredURL,
		Source:    model.Interface,
	})
	for i := 1; i < model.MaxEndpoints; i++ {
		reported = append(reported, model.Endpoint{
			ID:        model.NewID(),
			Transport: model.UDP,
			URL:       fmt.Sprintf("udp://198.51.100.%d:%d", (i%200)+1, 20000+i),
			Source:    model.Interface,
		})
	}
	if err := srv.updateEndpoints(agentID, reported); err != nil {
		t.Fatalf("updateEndpoints failed on colliding/max endpoints: %v", err)
	}
	state, err = db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Agents[0].Endpoints) != model.MaxEndpoints {
		t.Fatalf("got %d endpoints, want %d", len(state.Agents[0].Endpoints), model.MaxEndpoints)
	}
	if state.Agents[0].Endpoints[0].Source != model.Manual || state.Agents[0].Endpoints[0].URL != discoveredURL {
		t.Fatalf("manual endpoint lost precedence: %+v", state.Agents[0].Endpoints[0])
	}
}

func TestAgentRenewCertificate(t *testing.T) {
	srv, db, _, _ := newTestServer(t)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	agentID := model.NewID()
	_, err := db.Update(0, func(s *model.State) error {
		s.Agents = append(s.Agents, model.Agent{
			ID:         agentID,
			Name:       "renew-agent",
			PublicKey:  pub,
			ListenPort: model.DefaultPort,
			Endpoints:  []model.Endpoint{},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, _, err := srv.ca.IssueAgent(agentID, csrDER)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(certPEM)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	tlsState := &tls.ConnectionState{
		PeerCertificates: []*x509.Certificate{leaf},
		VerifiedChains:   [][]*x509.Certificate{{leaf}},
	}

	// Unauthenticated request -> 401.
	body, _ := json.Marshal(map[string]any{"csr": csrDER})
	req := httptest.NewRequest("POST", "https://localhost/api/v1/agent/renew", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("unauthenticated renew got %d, want 401", rec.Code)
	}

	// Valid mTLS request with matching Ed25519 CSR -> 200 with fresh cert.
	req = httptest.NewRequest("POST", "https://localhost/api/v1/agent/renew", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.TLS = tlsState
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("valid renew got %d %s, want 200", rec.Code, rec.Body.String())
	}
	var res struct {
		Certificate []byte `json:"certificate"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	newBlock, _ := pem.Decode(res.Certificate)
	if newBlock == nil {
		t.Fatal("renew response missing PEM certificate")
	}
	renewed, err := x509.ParseCertificate(newBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if renewed.Subject.CommonName != string(agentID) || !renewed.PublicKey.(ed25519.PublicKey).Equal(pub) {
		t.Fatal("renewed cert identity mismatch")
	}
	if renewed.SerialNumber.Cmp(leaf.SerialNumber) == 0 {
		t.Fatal("renewed cert reused original serial")
	}

	// Mismatched CSR key -> 403.
	_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	otherCSR, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, otherPriv)
	otherBody, _ := json.Marshal(map[string]any{"csr": otherCSR})
	req = httptest.NewRequest("POST", "https://localhost/api/v1/agent/renew", bytes.NewReader(otherBody))
	req.Header.Set("Content-Type", "application/json")
	req.TLS = tlsState
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("mismatched key renew got %d, want 403", rec.Code)
	}

	// Revoked agent -> 401.
	_, err = db.Update(1, func(s *model.State) error { s.Agents[0].Revoked = true; return nil })
	if err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest("POST", "https://localhost/api/v1/agent/renew", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.TLS = tlsState
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("revoked renew got %d, want 401", rec.Code)
	}
}

func TestEnrollmentSweepAndAuthAttemptEvictionAndTelemetryMerge(t *testing.T) {
	srv, db, cookie, csrf := newTestServer(t)
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	_, err := db.Update(0, func(s *model.State) error {
		s.ClusterID = model.NewID()
		s.ClusterCA = srv.ca.PEM
		s.Servers = []model.Server{{ID: model.NewID(), Name: "srv", PublicKey: pub}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed expired token, expired receipt, and active token.
	expTok, _ := json.Marshal(enrollmentToken{Expires: time.Now().Add(-time.Minute)})
	expRec, _ := json.Marshal(enrollmentReceipt{Expires: time.Now().Add(-time.Minute), AgentID: model.NewID()})
	liveTok, _ := json.Marshal(enrollmentToken{Expires: time.Now().Add(time.Hour)})
	if err := db.WriteRecords(func(r *store.Records) error {
		_ = r.Put("enrollment/expired-tok", expTok)
		_ = r.Put("enrollment/expired-rec/receipt", expRec)
		return r.Put("enrollment/live-tok", liveTok)
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "https://localhost/api/v1/enrollment-tokens", bytes.NewReader([]byte(`{"ttl_seconds":600}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.AddCookie(cookie)
	req.TLS = &tls.ConnectionState{}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("createEnrollmentToken failed: %d %s", rec.Code, rec.Body.String())
	}
	img, err := db.Export()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := img.Records["enrollment/expired-tok"]; ok {
		t.Fatal("expired enrollment token was not swept")
	}
	if _, ok := img.Records["enrollment/expired-rec/receipt"]; ok {
		t.Fatal("expired enrollment receipt was not swept")
	}
	if _, ok := img.Records["enrollment/live-tok"]; !ok {
		t.Fatal("active enrollment token was erroneously swept")
	}

	// Auth attempt table eviction when hitting 4096 distinct IPs.
	for i := range 4096 {
		r := httptest.NewRequest("POST", "https://localhost/api/v1/login", nil)
		r.RemoteAddr = fmt.Sprintf("10.%d.%d.%d:1234", (i>>16)&255, (i>>8)&255, i&255)
		if !srv.auth.allowAttempt(r) {
			t.Fatalf("rejected attempt %d", i)
		}
	}
	extra := httptest.NewRequest("POST", "https://localhost/api/v1/login", nil)
	extra.RemoteAddr = "198.51.100.7:1234"
	if !srv.auth.allowAttempt(extra) {
		t.Fatal("allowAttempt failed closed instead of evicting oldest entry")
	}

	// Telemetry preferStatus favors Connected=true over newer-clock Connected=false within 45s.
	now := time.Now()
	disconnectedNewer := model.AgentStatus{Connected: false, LastSeen: now.Add(10 * time.Second)}
	connectedSlightlyOlder := model.AgentStatus{Connected: true, LastSeen: now.Add(-2 * time.Second)}
	if got := preferStatus(disconnectedNewer, connectedSlightlyOlder, now); !got.Connected {
		t.Fatal("preferStatus allowed disconnected newer clock to override live connected status")
	}

	// Deleted agents are pruned from s.statuses via localTelemetry.
	staleID := model.NewID()
	srv.mu.Lock()
	srv.statuses[staleID] = model.AgentStatus{AgentID: staleID, Connected: false, LastSeen: now}
	srv.mu.Unlock()
	if list := srv.localTelemetry(); len(list) != 0 {
		t.Fatalf("localTelemetry retained deleted agent: %+v", list)
	}
}

func TestAgentStreamReconnectPreservesLinksAndRetriesEndpoints(t *testing.T) {
	srv, db, _, _ := newTestServer(t)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	agentID := model.NewID()
	_, err := db.Update(0, func(s *model.State) error {
		s.Agents = append(s.Agents, model.Agent{
			ID:         agentID,
			Name:       "stream-agent",
			PublicKey:  pub,
			ListenPort: model.DefaultPort,
			Endpoints:  []model.Endpoint{},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	csrDER, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, priv)
	certPEM, _, err := srv.ca.IssueAgent(agentID, csrDER)
	if err != nil {
		t.Fatal(err)
	}
	clientCert, err := tls.X509KeyPair(certPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: func() []byte { b, _ := x509.MarshalPKCS8PrivateKey(priv); return b }()}))
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, err := srv.ca.ServerTLS([]string{"127.0.0.1", "localhost"})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := &http.Server{Handler: srv, TLSConfig: serverTLS}
	go httpSrv.ServeTLS(ln, "", "")
	t.Cleanup(func() { httpSrv.Close() })

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(srv.ca.PEM)
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{clientCert}, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13}}
	defer tr.CloseIdleConnections()
	httpClient := &http.Client{Transport: tr}

	// Pre-populate recent link telemetry to simulate a fast reconnect.
	netID, edgeID := model.NewID(), model.NewID()
	prevSeen := time.Now().Add(-2 * time.Second).Truncate(time.Millisecond)
	srv.mu.Lock()
	srv.statuses[agentID] = model.AgentStatus{
		AgentID:   agentID,
		Connected: false,
		LastSeen:  prevSeen,
		AgentReport: model.AgentReport{
			AppliedRevision: 1,
			Links:           []model.LinkStatus{{NetworkID: netID, EdgeID: edgeID, LinkID: "l1", Transport: model.UDP, Healthy: true, Active: true}},
		},
	}
	srv.mu.Unlock()

	// Make the first commit fail with ErrUnavailable to verify pending endpoint retry.
	var blockCommits atomic.Bool
	blockCommits.Store(true)
	db.SetCommitter(func(c store.Command) error {
		if blockCommits.Load() {
			return store.ErrUnavailable
		}
		return db.Apply(c)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "wss://"+ln.Addr().String()+"/api/v1/agent/control", &websocket.DialOptions{
		HTTPClient:   httpClient,
		Subprotocols: []string{model.RoutingSubprotocol},
	})
	if err != nil {
		t.Fatalf("dial agent control: %v", err)
	}
	defer ws.CloseNow()

	// Read initial config message; verify recent links & AppliedRevision were preserved on reconnect
	// while LastSeen was NOT refreshed before an actual "ack".
	var msg model.ControlMessage
	if err := wsjson.Read(ctx, ws, &msg); err != nil || msg.Type != "config" {
		t.Fatalf("expected initial config, got %+v err=%v", msg, err)
	}
	srv.mu.Lock()
	st := srv.statuses[agentID]
	srv.mu.Unlock()
	if !st.Connected || st.AppliedRevision != 1 || len(st.Links) != 1 || !st.LastSeen.Equal(prevSeen) {
		t.Fatalf("reconnect status unexpected: got=%+v want LastSeen=%v", st, prevSeen)
	}

	// Send endpoints while store is unavailable; stream must stay open and retry once available.
	ep := model.Endpoint{ID: model.NewID(), Transport: model.UDP, URL: "udp://203.0.113.55:24752", Source: model.Interface}
	if err := wsjson.Write(ctx, ws, model.ControlMessage{Type: "endpoints", Endpoints: []model.Endpoint{ep}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	blockCommits.Store(false)

	// Wait for the 1s ticker retry to persist the pending endpoints.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		state, err := db.Read()
		if err == nil && len(state.Agents[0].Endpoints) == 1 && state.Agents[0].Endpoints[0].URL == ep.URL {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("pending endpoints were not retried after store became available")
}
