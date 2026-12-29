package agent

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/eWloYW8/GraphWAN/internal/model"
	"github.com/eWloYW8/GraphWAN/internal/routing"
	"github.com/eWloYW8/GraphWAN/internal/testutil"
	"github.com/eWloYW8/GraphWAN/internal/tunnel"
	bolt "go.etcd.io/bbolt"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "GraphWAN Test CA"},
		NotBefore:             time.Now().Add(-72 * time.Hour),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func (ca *testCA) issueAgent(t *testing.T, agentID model.ID, pub ed25519.PublicKey, notBefore, notAfter time.Time) []byte {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: string(agentID)},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, pub, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func (ca *testCA) serverTLS(t *testing.T, dnsNames []string) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	}
}

func TestTargetsBootstrapFallbackAndDedup(t *testing.T) {
	srv := model.Server{
		ID:        testutil.ID(90),
		Name:      "s1",
		PublicKey: testutil.Topology().Agents[0].PublicKey,
		Endpoints: []model.ServerEndpoint{{ID: testutil.ID(91), Transport: "tcp", URL: "tcp://10.0.0.1:8443", Source: model.Manual}},
	}
	dir := &model.ServerDirectory{ClusterID: testutil.ID(99), Revision: 1, Servers: []model.Server{srv}}

	// Distinct bootstrap origin is appended at the end as a fallback.
	got := targets(Registration{Server: "https://bootstrap.example.com:8443", Transport: "tcp", Directory: dir})
	if len(got) != 2 || got[0].origin != "https://10.0.0.1:8443" || got[1].origin != "https://bootstrap.example.com:8443" {
		t.Fatalf("unexpected fallback targets: %+v", got)
	}

	// Duplicate bootstrap origin+transport is deduplicated (including "" == "tcp").
	got = targets(Registration{Server: "https://10.0.0.1:8443", Transport: "", Directory: dir})
	if len(got) != 1 || got[0].origin != "https://10.0.0.1:8443" {
		t.Fatalf("duplicate fallback was not deduplicated: %+v", got)
	}

	// Empty reg.Server (invitation enrollment) does not append an empty fallback.
	got = targets(Registration{Directory: dir})
	if len(got) != 1 {
		t.Fatalf("empty server appended fallback: %+v", got)
	}
}

func TestEnrollRejectsExpiredExistingCertificate(t *testing.T) {
	ca := newTestCA(t)
	cache, err := OpenCache(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	fixture := testutil.Topology()
	server := model.Server{
		ID:        testutil.ID(90),
		Name:      "s1",
		PublicKey: fixture.Agents[0].PublicKey,
		Endpoints: []model.ServerEndpoint{{ID: testutil.ID(91), Transport: "tcp", URL: "tcp://127.0.0.1:8443", Source: model.Manual}},
	}
	dir := model.ServerDirectory{ClusterID: testutil.ID(99), Revision: 1, CA: ca.pem, Servers: []model.Server{server}}
	expiredCert := ca.issueAgent(t, testutil.ID(80), cache.PublicKey(), time.Now().Add(-48*time.Hour), time.Now().Add(-time.Hour))
	if err := cache.SaveRegistration(Registration{CA: ca.pem, Transport: "tcp", Directory: &dir, AgentID: testutil.ID(80), Server: "https://127.0.0.1:8443", Certificate: expiredCert}); err != nil {
		t.Fatal(err)
	}
	invite := model.AgentInvitation{Kind: "graphwan-agent", Version: 1, Token: strings.Repeat("A", 43), ExpiresAt: time.Now().Add(time.Hour), Directory: dir}
	if _, err := Enroll(context.Background(), cache, invite, "test"); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expired certificate error, got: %v", err)
	}
}

func TestConnectConfirmsTargetOnlyAfterConfig(t *testing.T) {
	ca := newTestCA(t)
	cache, err := OpenCache(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	state := testutil.Topology()
	agentID := state.Agents[0].ID
	certPEM := ca.issueAgent(t, agentID, cache.PublicKey(), time.Now().Add(-time.Hour), time.Now().Add(60*24*time.Hour))

	srv1Pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srv2Pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srv1 := model.Server{ID: testutil.ID(90), Name: "s1", PublicKey: srv1Pub}
	srv2 := model.Server{ID: testutil.ID(91), Name: "s2", PublicKey: srv2Pub}

	// Server 1 accepts WebSocket upgrade and closes immediately without sending config.
	badServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{model.RoutingSubprotocol}})
		if err != nil {
			return
		}
		conn.CloseNow()
	}))
	badServer.TLS = ca.serverTLS(t, []string{srv1.TLSName()})
	badServer.StartTLS()
	defer badServer.Close()

	var goodSnap model.Snapshot
	// Server 2 sends a valid config and then closes.
	goodServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{model.RoutingSubprotocol}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_ = wsjson.Write(r.Context(), conn, model.ControlMessage{Type: "config", Snapshot: &goodSnap})
		time.Sleep(50 * time.Millisecond)
	}))
	goodServer.TLS = ca.serverTLS(t, []string{srv2.TLSName()})
	goodServer.StartTLS()
	defer goodServer.Close()

	srv1.Endpoints = []model.ServerEndpoint{{ID: testutil.ID(92), Transport: "tcp", URL: strings.Replace(badServer.URL, "https://", "tcp://", 1), Source: model.Manual}}
	srv2.Endpoints = []model.ServerEndpoint{{ID: testutil.ID(93), Transport: "tcp", URL: strings.Replace(goodServer.URL, "https://", "tcp://", 1), Source: model.Manual}}
	dir := model.ServerDirectory{ClusterID: testutil.ID(99), Revision: state.Revision, CA: ca.pem, Servers: []model.Server{srv1, srv2}}
	state.ClusterID = dir.ClusterID
	state.ClusterCA = ca.pem
	state.Servers = dir.Servers
	goodSnap, err = routing.Compile(state, agentID)
	if err != nil {
		t.Fatal(err)
	}

	if err := cache.SaveRegistration(Registration{CA: ca.pem, Transport: "tcp", Directory: &dir, AgentID: agentID, Server: badServer.URL, Certificate: certPEM}); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(cache, noopRuntime{}, Options{Server: badServer.URL, ServerTransport: "tcp"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	updates := make(chan model.Snapshot, 1)
	acks := make(chan struct{}, 1)
	// First connect hits badServer: fails before config -> failedTargets retains bad target, lastTarget remains "".
	if err := client.connect(context.Background(), agentID, updates, acks); err == nil {
		t.Fatal("expected error from immediate-close server")
	}
	if client.lastTarget != "" {
		t.Fatalf("unconfirmed target was marked lastTarget: %q", client.lastTarget)
	}
	if len(client.failedTargets) != 1 {
		t.Fatalf("expected 1 failed target, got %v", client.failedTargets)
	}
	if saved, _ := cache.lastServer(); saved != "" {
		t.Fatalf("unconfirmed target persisted to last-server: %q", saved)
	}

	// Second connect fails over to goodServer, receives config, confirms lastTarget and clears prior failedTargets.
	_ = client.connect(context.Background(), agentID, updates, acks)
	if !strings.HasPrefix(client.lastTarget, string(srv2.ID)+"/") {
		t.Fatalf("expected srv2 confirmed as lastTarget, got %q", client.lastTarget)
	}
	if saved, _ := cache.lastServer(); saved != client.lastTarget {
		t.Fatalf("expected persisted last-server %q, got %q", client.lastTarget, saved)
	}
}

func TestAgentCertificateAutoRenewal(t *testing.T) {
	ca := newTestCA(t)
	cache, err := OpenCache(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	agentID := testutil.ID(80)
	expiringCert := ca.issueAgent(t, agentID, cache.PublicKey(), time.Now().Add(-time.Hour), time.Now().Add(10*24*time.Hour))
	renewedExpiry := time.Now().Add(365 * 24 * time.Hour).Truncate(time.Second)

	var renewCalls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agent/renew" || r.Method != http.MethodPost {
			w.WriteHeader(404)
			return
		}
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 || r.TLS.PeerCertificates[0].Subject.CommonName != string(agentID) {
			w.WriteHeader(401)
			return
		}
		var in struct {
			CSR []byte `json:"csr"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			w.WriteHeader(400)
			return
		}
		csr, err := x509.ParseCertificateRequest(in.CSR)
		if err != nil || csr.CheckSignature() != nil {
			w.WriteHeader(400)
			return
		}
		pub, ok := csr.PublicKey.(ed25519.PublicKey)
		if !ok || !bytes.Equal(pub, cache.PublicKey()) {
			w.WriteHeader(403)
			return
		}
		renewCalls.Add(1)
		fresh := ca.issueAgent(t, agentID, pub, time.Now().Add(-time.Minute), renewedExpiry)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"certificate": fresh})
	}))
	server := model.Server{ID: testutil.ID(90), Name: "s1", PublicKey: testutil.Topology().Agents[0].PublicKey}
	srv.TLS = ca.serverTLS(t, []string{server.TLSName()})
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.pem)
	srv.TLS.ClientAuth = tls.RequireAndVerifyClientCert
	srv.TLS.ClientCAs = pool
	srv.StartTLS()
	defer srv.Close()

	server.Endpoints = []model.ServerEndpoint{{ID: testutil.ID(91), Transport: "tcp", URL: strings.Replace(srv.URL, "https://", "tcp://", 1), Source: model.Manual}}
	dir := model.ServerDirectory{ClusterID: testutil.ID(99), Revision: 1, CA: ca.pem, Servers: []model.Server{server}}
	if err := cache.SaveRegistration(Registration{CA: ca.pem, Transport: "tcp", Directory: &dir, AgentID: agentID, Server: srv.URL, Certificate: expiringCert}); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(cache, noopRuntime{}, Options{Server: srv.URL, ServerTransport: "tcp"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.selectTarget(); err != nil {
		t.Fatal(err)
	}

	client.maybeRenewCertificate(context.Background())
	if renewCalls.Load() != 1 {
		t.Fatalf("expected 1 renew call, got %d", renewCalls.Load())
	}
	reg, err := cache.Registration()
	if err != nil {
		t.Fatal(err)
	}
	updatedCert, err := cache.TLSCertificate(*reg)
	if err != nil {
		t.Fatal(err)
	}
	if !updatedCert.Leaf.NotAfter.Equal(renewedExpiry) {
		t.Fatalf("expected persisted expiry %v, got %v", renewedExpiry, updatedCert.Leaf.NotAfter)
	}
	if !client.getClientCert().Leaf.NotAfter.Equal(renewedExpiry) {
		t.Fatalf("client did not reload renewed cert")
	}
	// Second call is rate-limited even if a short-lived renewed cert still has <30d remaining.
	shortCert := updatedCert
	shortLeaf := *updatedCert.Leaf
	shortLeaf.NotAfter = time.Now().Add(15 * 24 * time.Hour)
	shortCert.Leaf = &shortLeaf
	client.setClientCert(shortCert)
	client.maybeRenewCertificate(context.Background())
	if renewCalls.Load() != 1 {
		t.Fatalf("renewed again within retry window (got %d calls)", renewCalls.Load())
	}
}

func TestCarryLiveRoutesPartialAndNewNetwork(t *testing.T) {
	s := testutil.Topology()
	snap, err := routing.Compile(s, s.Agents[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	// Edge 0 (A-B) down, so A reaches C via D (cost 31).
	up := map[routing.EdgeKey]bool{}
	for _, e := range s.Networks[0].Edges[1:] {
		up[routing.EdgeKey{Network: s.Networks[0].ID, Edge: e.ID}] = true
	}
	live := routing.LiveRoutes(s, snap, up)

	// Removing one non-adjacent node (E / node 4) keeps valid routes to C and D intact.
	next := snap.Clone()
	next.Revision++
	removed := next.Networks[0].Directory[len(next.Networks[0].Directory)-1].NodeID
	next.Networks[0].Directory = next.Networks[0].Directory[:len(next.Networks[0].Directory)-1]
	// Add a route to removed node in live to verify filtering.
	liveWithRemoved := live
	liveWithRemoved.Networks = []model.NetworkRoutes{{ID: live.Networks[0].ID, Routes: append(append([]model.Route{}, live.Networks[0].Routes...), model.Route{Destination: removed, NextHop: s.Networks[0].Nodes[3].ID, Cost: 50})}}
	got := carryLiveRoutes(next, &liveWithRemoved)
	if err := got.Validate(snap.AgentID); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Networks[0].Routes, live.Networks[0].Routes) {
		t.Fatalf("expected unaffected routes retained, got %+v want %+v", got.Networks[0].Routes, live.Networks[0].Routes)
	}

	// Adding a brand-new network keeps its compiled static routes instead of wiping to nil.
	s2 := testutil.Topology()
	n2 := s2.Clone().Networks[0]
	n2.ID = testutil.ID(70)
	n2.CIDR = netip.MustParsePrefix("10.99.0.0/24")
	for i := range n2.Nodes {
		n2.Nodes[i].ID = testutil.ID(200 + i)
		n2.Nodes[i].Address = netip.AddrFrom4([4]byte{10, 99, 0, byte(i + 1)})
	}
	for i := range n2.Edges {
		n2.Edges[i].ID = testutil.ID(210 + i)
		for j, orig := range s2.Networks[0].Nodes {
			if n2.Edges[i].A == orig.ID {
				n2.Edges[i].A = n2.Nodes[j].ID
			}
			if n2.Edges[i].B == orig.ID {
				n2.Edges[i].B = n2.Nodes[j].ID
			}
		}
	}
	s2.Networks = append(s2.Networks, n2)
	s2.Revision++
	snap2, err := routing.Compile(s2, s2.Agents[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	got2 := carryLiveRoutes(snap2, &live)
	if err := got2.Validate(snap2.AgentID); err != nil {
		t.Fatal(err)
	}
	var newNetRoutes []model.Route
	for _, n := range got2.Networks {
		if n.ID == n2.ID {
			newNetRoutes = n.Routes
		}
	}
	if len(newNetRoutes) == 0 {
		t.Fatal("newly added network had its compiled routes wiped")
	}
}

type liveRouteRuntime struct {
	applied  model.Snapshot
	live     *model.RouteUpdate
	failNext bool
}

func (r *liveRouteRuntime) Apply(_ context.Context, snapshot model.Snapshot) error {
	if r.failNext {
		r.failNext = false
		return errors.New("apply failed")
	}
	carried := carryLiveRoutes(snapshot, r.live)
	if r.live != nil {
		u := routeUpdateFromSnapshot(carried)
		r.live = &u
	}
	r.applied = carried
	return nil
}
func (r *liveRouteRuntime) ApplyRoutes(update model.RouteUpdate) error {
	next, err := update.Apply(r.applied)
	if err != nil {
		return err
	}
	r.applied = next
	u := routeUpdateFromSnapshot(next)
	r.live = &u
	return nil
}
func (r *liveRouteRuntime) LiveRoutes() *model.RouteUpdate { return r.live }
func (r *liveRouteRuntime) Report() []model.LinkStatus     { return nil }

func TestReconcilerPersistsCarriedLiveRoutesAndWrapsCorruptRestore(t *testing.T) {
	ca := newTestCA(t)
	cache, err := OpenCache(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	state := testutil.Topology()
	agentID := state.Agents[0].ID
	certPEM := ca.issueAgent(t, agentID, cache.PublicKey(), time.Now().Add(-time.Hour), time.Now().Add(60*24*time.Hour))
	if err := cache.SaveRegistration(Registration{CA: ca.pem, Transport: "tcp", AgentID: agentID, Server: "https://127.0.0.1:8443", Certificate: certPEM}); err != nil {
		t.Fatal(err)
	}
	snap1, err := routing.Compile(state, agentID)
	if err != nil {
		t.Fatal(err)
	}
	rt := &liveRouteRuntime{}
	rec := NewReconciler(cache, rt)
	if err := rec.Accept(context.Background(), snap1); err != nil {
		t.Fatal(err)
	}
	// Withdraw edge 0 via live route update at rev 1.
	up := map[routing.EdgeKey]bool{}
	for _, e := range state.Networks[0].Edges[1:] {
		up[routing.EdgeKey{Network: state.Networks[0].ID, Edge: e.ID}] = true
	}
	live1 := routing.LiveRoutes(state, snap1, up)
	if err := rec.AcceptRoutes(live1); err != nil {
		t.Fatal(err)
	}
	// Apply rev 2 (discovery change) before controller pushes live routes for rev 2.
	snap2 := snap1.Clone()
	snap2.Revision++
	snap2.Endpoints[0].URL = "udp://192.0.2.200:24752"
	if err := rec.Accept(context.Background(), snap2); err != nil {
		t.Fatal(err)
	}

	// Simulate restart: new runtime & reconciler must restore rev 2 with carried live routes (edge 0 still withdrawn).
	rt2 := &liveRouteRuntime{}
	rec2 := NewReconciler(cache, rt2)
	if err := rec2.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rt2.applied.Networks[0].Routes, live1.Networks[0].Routes) {
		t.Fatalf("restart resurrected withdrawn static path: got %+v want %+v", rt2.applied.Networks[0].Routes, live1.Networks[0].Routes)
	}

	// Corrupt cached routes JSON must return *ApplyError (non-fatal to Client.Run), not abort startup.
	if err := cache.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(agentBucket).Put([]byte("routes"), []byte("{corrupt"))
	}); err != nil {
		t.Fatal(err)
	}
	rt3 := &liveRouteRuntime{}
	rec3 := NewReconciler(cache, rt3)
	err = rec3.Restore(context.Background())
	var applyErr *ApplyError
	if !errors.As(err, &applyErr) {
		t.Fatalf("expected *ApplyError on corrupt cached routes, got %T: %v", err, err)
	}
}

type noopRuntime struct{}

func (noopRuntime) Apply(context.Context, model.Snapshot) error { return nil }
func (noopRuntime) Report() []model.LinkStatus                  { return nil }

type transientBatchTUN struct {
	cfg    tunnel.Config
	reads  chan func([][]byte, []int) (int, error)
	closed atomic.Bool
}

func (d *transientBatchTUN) Name() string                 { return d.cfg.Name }
func (d *transientBatchTUN) Configuration() tunnel.Config { return d.cfg }
func (d *transientBatchTUN) BatchSize() int               { return 4 }
func (d *transientBatchTUN) Read([]byte) (int, error)     { return 0, io.EOF }
func (d *transientBatchTUN) Write(b []byte) (int, error)  { return len(b), nil }
func (d *transientBatchTUN) WriteBatch([][]byte) error    { return nil }
func (d *transientBatchTUN) Close() error {
	if d.closed.CompareAndSwap(false, true) {
		close(d.reads)
	}
	return nil
}
func (d *transientBatchTUN) ReadBatch(buffers [][]byte, sizes []int) (int, error) {
	fn, ok := <-d.reads
	if !ok {
		return 0, io.EOF
	}
	return fn(buffers, sizes)
}

func TestReadTunnelBatchIgnoresTransientErrors(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dev := &transientBatchTUN{
		cfg:   tunnel.Config{Name: "gwtest0", Address: netip.MustParsePrefix("10.42.0.1/24"), MTU: 1420},
		reads: make(chan func([][]byte, []int) (int, error), 4),
	}
	dp, err := NewDataPlane(context.Background(), key, DataPlaneOptions{
		TunnelFactory: func(cfg tunnel.Config) (tunnel.Device, error) {
			cfg.Name = "gwtest0"
			dev.cfg = cfg
			return dev, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dp.Close()

	state := testutil.Topology()
	state.Agents[0].ListenPort = 0
	// Pick an ephemeral listen port by compiling with a non-zero port.
	state.Agents[0].ListenPort = 24791
	snap, err := routing.Compile(state, state.Agents[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	// Strip peers so we don't need sockets to connect; use a loopback bind host.
	snap.Networks[0].Peers = nil
	snap.Networks[0].Routes = nil
	dp.options.BindHost = "127.0.0.1"
	if err := dp.Apply(context.Background(), snap); err != nil {
		t.Fatal(err)
	}
	dev.reads <- func([][]byte, []int) (int, error) { return 0, io.ErrShortBuffer }
	done := make(chan struct{})
	dev.reads <- func(bufs [][]byte, sizes []int) (int, error) {
		close(done)
		sizes[0] = copy(bufs[0], make([]byte, 20))
		return 1, nil
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("readTunnelBatch exited on transient io.ErrShortBuffer")
	}
	if err := dp.Health(); err != nil {
		t.Fatalf("transient read error marked TUN unhealthy: %v", err)
	}
}

func TestRepairTunnelsBacksOffOnAutoRouteFailure(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	// Fake device does not implement routes(), so autoRoutes.Apply fails during recovery.
	var opens atomic.Int32
	dp, err := NewDataPlane(context.Background(), key, DataPlaneOptions{
		BindHost: "127.0.0.1",
		TunnelFactory: func(cfg tunnel.Config) (tunnel.Device, error) {
			opens.Add(1)
			cfg.Name = "gwtest1"
			return &transientBatchTUN{cfg: cfg, reads: make(chan func([][]byte, []int) (int, error))}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dp.Close()

	state := testutil.Topology()
	state.Agents[0].ListenPort = 24792
	// Add an advertised subnet on node 1 and auto-route it on node 0 after initial Apply.
	state.Networks[0].Nodes[1].AdvertisedSubnets = []model.AdvertisedSubnet{{Prefix: netip.MustParsePrefix("192.168.55.0/24"), GatewayMode: model.GatewayOff}}
	snap, err := routing.Compile(state, state.Agents[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	snap.Networks[0].Peers = nil
	snap.Networks[0].Routes = nil
	if err := dp.Apply(context.Background(), snap); err != nil {
		t.Fatal(err)
	}
	// Inject an AutoRoute into a cloned runtime state and fail the device so repairTunnels hits autoRoutes.Apply failure.
	dp.applyMu.Lock()
	cur := dp.state.Load()
	next := *cur
	next.snapshot = cur.snapshot.Clone()
	next.snapshot.Networks[0].Self.AutoRoutes = []netip.Prefix{netip.MustParsePrefix("192.168.55.0/24")}
	old := cur.devices[snap.Networks[0].ID]
	old.backoff = time.Second
	old.retryAt = time.Now().Add(-time.Second)
	old.failure.Store(&tunnelFailure{err: errors.New("boom"), at: time.Now().Add(-2 * time.Second)})
	dp.state.Store(&next)
	dp.applyMu.Unlock()

	dp.repairTunnels(time.Now())
	dp.applyMu.Lock()
	gotBackoff := old.backoff
	dp.applyMu.Unlock()
	if gotBackoff != 2*time.Second {
		t.Fatalf("expected backoff to double to 2s on autoRoutes failure, got %v", gotBackoff)
	}
}
