package cluster

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/eWloYW8/GraphWAN/internal/model"
	"github.com/eWloYW8/GraphWAN/internal/pki"
	"github.com/eWloYW8/GraphWAN/internal/store"
	"github.com/hashicorp/raft"
)

func expiringSelfSignedCert(t *testing.T, id model.ID, key ed25519.PrivateKey, notAfter time.Time) []byte {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: string(id)},
		NotBefore:    notAfter.Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestIdentityAndClientCertAutoRenewal(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ca, err := pki.LoadOrCreate(db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := LoadIdentity(db)
	if err != nil {
		t.Fatal(err)
	}
	// Seed an already-expired certificate before Initialize.
	id.Certificate = expiringSelfSignedCert(t, id.ID, id.Key, time.Now().Add(-time.Hour))
	if err := id.Save(db); err != nil {
		t.Fatal(err)
	}
	if err := Initialize(db, ca, &id, nil); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	tlsCert, err := id.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(tlsCert.Leaf.NotAfter) < 300*24*time.Hour {
		t.Fatalf("Initialize did not renew expired server cert: NotAfter=%v", tlsCert.Leaf.NotAfter)
	}

	// Now verify clients.clientCertificate live-renews an expiring certificate.
	expiringID := id
	expiringID.Certificate = expiringSelfSignedCert(t, id.ID, id.Key, time.Now().Add(24*time.Hour))
	cl, err := newClients(db, expiringID)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	fresh, err := cl.clientCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(fresh.Leaf.NotAfter) < 300*24*time.Hour {
		t.Fatalf("clientCertificate did not live-renew expiring cert: NotAfter=%v", fresh.Leaf.NotAfter)
	}
	reloaded, err := LoadIdentity(db)
	if err != nil {
		t.Fatal(err)
	}
	reloadedCert, err := reloaded.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	if reloadedCert.Leaf.SerialNumber.Cmp(fresh.Leaf.SerialNumber) != 0 {
		t.Fatal("live-renewed server cert was not persisted locally")
	}
}

func TestInviteSweepsExpiredJoinTokens(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ca, err := pki.LoadOrCreate(db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := LoadIdentity(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := Initialize(db, ca, &id, nil); err != nil {
		t.Fatal(err)
	}
	expRaw, _ := json.Marshal(joinToken{Expires: time.Now().Add(-time.Minute)})
	liveRaw, _ := json.Marshal(joinToken{Expires: time.Now().Add(time.Hour)})
	if err := db.WriteRecords(func(r *store.Records) error {
		_ = r.Put("server-join/expired", expRaw)
		return r.Put("server-join/live", liveRaw)
	}); err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{DB: db, Identity: id}
	if _, err := rt.Invite(); err != nil {
		t.Fatal(err)
	}
	img, err := db.Export()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := img.Records["server-join/expired"]; ok {
		t.Fatal("expired server-join token was not swept")
	}
	if _, ok := img.Records["server-join/live"]; !ok {
		t.Fatal("active server-join token was erroneously swept")
	}
}

func TestMembershipRemovesRevokedVoter(t *testing.T) {
	var dbs [3]*store.Store
	var ids [3]Identity
	for i := range dbs {
		var err error
		dbs[i], err = store.Open(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { dbs[i].Close() })
		ids[i], err = LoadIdentity(dbs[i])
		if err != nil {
			t.Fatal(err)
		}
	}
	ca, err := pki.LoadOrCreate(dbs[0])
	if err != nil {
		t.Fatal(err)
	}
	state := model.EmptyState()
	state.ClusterID = model.NewID()
	state.ClusterCA = ca.PEM
	for i := range ids {
		csr, _ := ids[i].CSR()
		ids[i].Certificate, _, err = ca.IssueAgent(ids[i].ID, csr)
		if err != nil {
			t.Fatal(err)
		}
		ids[i].Joined = true
		state.Servers = append(state.Servers, model.Server{ID: ids[i].ID, Name: ids[i].Name, PublicKey: ids[i].Public()})
	}
	if _, err := dbs[0].Update(0, func(s *model.State) error { *s = state.Clone(); return nil }); err != nil {
		t.Fatal(err)
	}
	image, _ := dbs[0].Export()
	for i := 1; i < len(dbs); i++ {
		if err := dbs[i].Import(image); err != nil {
			t.Fatal(err)
		}
	}
	var nodes [3]*Runtime
	byID := map[model.ID]*Runtime{}
	for i := range nodes {
		nodes[i], err = Start(dbs[i], ids[i], t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nodes[i].Close)
		byID[ids[i].ID] = nodes[i]
	}
	for i := range nodes {
		localID := ids[i].ID
		nodes[i].layer.channels.dial = func(ctx context.Context, target model.ID) (net.Conn, error) {
			peer := byID[target]
			if peer == nil {
				return nil, errors.New("unknown peer")
			}
			a, b := net.Pipe()
			if _, err := peer.layer.channels.attach(localID, b, false); err != nil {
				a.Close()
				return nil, err
			}
			return a, nil
		}
	}
	cfg := raft.Configuration{}
	for _, id := range ids {
		cfg.Servers = append(cfg.Servers, raft.Server{ID: raft.ServerID(id.ID), Address: raft.ServerAddress(id.ID), Suffrage: raft.Voter})
	}
	for _, n := range nodes {
		if err := n.Raft.BootstrapCluster(cfg).Error(); err != nil {
			t.Fatal(err)
		}
		n.StartMembership(nil)
	}

	// Wait for leader election.
	var leader *Runtime
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		for _, n := range nodes {
			if n.Raft.State() == raft.Leader {
				leader = n
				break
			}
		}
		if leader != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if leader == nil {
		t.Fatal("cluster did not elect a leader")
	}

	// Revoke one non-leader voter in desired state and verify StartMembership calls RemoveServer.
	var revokedID model.ID
	for _, id := range ids {
		if id.ID != leader.Identity.ID {
			revokedID = id.ID
			break
		}
	}
	cur, err := leader.DB.Read()
	if err != nil {
		t.Fatal(err)
	}
	_, err = leader.DB.Update(cur.Revision, func(s *model.State) error {
		for i := range s.Servers {
			if s.Servers[i].ID == revokedID {
				s.Servers[i].Revoked = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		f := leader.Raft.GetConfiguration()
		if f.Error() == nil {
			present := false
			for _, s := range f.Configuration().Servers {
				if model.ID(s.ID) == revokedID {
					present = true
				}
			}
			if !present {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("revoked server %s was not removed from Raft configuration", revokedID)
}
