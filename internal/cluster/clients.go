package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/eWloYW8/GraphWAN/internal/controltransport"
	"github.com/eWloYW8/GraphWAN/internal/model"
	"github.com/eWloYW8/GraphWAN/internal/pki"
	"github.com/eWloYW8/GraphWAN/internal/store"
)

type clients struct {
	mu         sync.Mutex
	db         *store.Store
	identity   Identity
	roots      *x509.CertPool
	cert       tls.Certificate
	transports map[string]*http.Transport
	next       map[model.ID]string
}

func newClients(db *store.Store, identity Identity) (*clients, error) {
	state, err := db.Read()
	if err != nil {
		return nil, err
	}
	cert, err := identity.TLSCertificate()
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(state.ClusterCA) {
		return nil, errors.New("invalid cluster trust")
	}
	return &clients{db: db, identity: identity, roots: roots, cert: cert, transports: map[string]*http.Transport{}, next: map[model.ID]string{}}, nil
}

func (c *clients) clientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !needsCertRenewal(c.cert, time.Now()) {
		cert := c.cert
		return &cert, nil
	}
	if c.db != nil {
		if ca, err := pki.Load(c.db); err == nil {
			if csr, err := c.identity.CSR(); err == nil {
				if pemCert, _, err := ca.IssueAgent(c.identity.ID, csr); err == nil {
					updated := c.identity
					updated.Certificate = pemCert
					if fresh, err := updated.TLSCertificate(); err == nil {
						if err := updated.Save(c.db); err == nil {
							c.identity = updated
							c.cert = fresh
						}
					}
				}
			}
		}
	}
	cert := c.cert
	return &cert, nil
}

func (c *clients) client(server model.Server, ep model.ServerEndpoint) *http.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := string(server.ID) + "/" + ep.Transport + "/" + ep.URL
	tr := c.transports[key]
	if tr == nil {
		if len(c.transports) >= 256 {
			for _, old := range c.transports {
				old.CloseIdleConnections()
			}
			clear(c.transports)
		}
		tr = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: c.roots, GetClientCertificate: c.clientCertificate, ServerName: server.TLSName(), MinVersion: tls.VersionTLS13}, DialContext: controltransport.DialContext(ep.Transport, c.roots, server.TLSName()), TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: 6 * time.Second, MaxIdleConnsPerHost: 4, IdleConnTimeout: 30 * time.Second}
		c.transports[key] = tr
	}
	return &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func (c *clients) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, tr := range c.transports {
		tr.CloseIdleConnections()
	}
}
func (r *Runtime) peer(id model.ID) (model.Server, error) {
	s, err := r.DB.Read()
	if err != nil {
		return model.Server{}, err
	}
	for _, p := range s.Servers {
		if p.ID == id && !p.Revoked {
			return p, nil
		}
	}
	return model.Server{}, errors.New("unknown server")
}
func (r *Runtime) requestDirect(ctx context.Context, id model.ID, path string, input, output any) error {
	p, err := r.peer(id)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	for _, ep := range r.clients.endpoints(p) {
		if ep.Source == model.Observed && time.Now().After(ep.ExpiresAt) {
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, 4*time.Second)
		req, e := http.NewRequestWithContext(attempt, http.MethodPost, ep.Origin()+path, bytes.NewReader(raw))
		if e != nil {
			cancel()
			return e
		}
		req.Header.Set("Content-Type", "application/json")
		resp, e := r.clients.client(p, ep).Do(req)
		if e == nil {
			r.clients.remember(p, ep, true)
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxStateBytes+1))
			resp.Body.Close()
			cancel()
			if readErr != nil {
				return readErr
			}
			if resp.StatusCode != 200 {
				return fmt.Errorf("server returned %d", resp.StatusCode)
			}
			if len(body) > maxStateBytes {
				return errors.New("cluster response too large")
			}
			return json.Unmarshal(body, output)
		}
		cancel()
		r.clients.remember(p, ep, false)
		err = e
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if err == nil {
		err = errors.New("no reachable server endpoints")
	}
	return err
}
func (r *Runtime) dial(ctx context.Context, id model.ID, multiplex bool) (*websocket.Conn, error) {
	p, err := r.peer(id)
	if err != nil {
		return nil, err
	}
	for _, ep := range r.clients.endpoints(p) {
		if ep.Source == model.Observed && time.Now().After(ep.ExpiresAt) {
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, 3*time.Second)
		options := &websocket.DialOptions{HTTPClient: r.clients.client(p, ep), CompressionMode: websocket.CompressionDisabled}
		if multiplex {
			options.Subprotocols = []string{channelProtocol}
		}
		ws, resp, e := websocket.Dial(attempt, ep.Origin()+"/api/v1/cluster/raft", options)
		cancel()
		if e == nil {
			r.clients.remember(p, ep, true)
			if multiplex && ws.Subprotocol() != channelProtocol {
				ws.CloseNow()
				return nil, errLegacyPeer
			}
			return ws, nil
		}
		if resp != nil {
			resp.Body.Close()
		}
		err = e
		r.clients.remember(p, ep, false)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if err == nil {
		err = errors.New("no reachable server endpoints")
	}
	return nil, err
}

// Keep the last working entrance first. Failed attempts advance the starting
// point even when a caller's deadline expires before trying the whole list.
func (c *clients) endpoints(p model.Server) []model.ServerEndpoint {
	c.mu.Lock()
	key := c.next[p.ID]
	c.mu.Unlock()
	start := 0
	for i, e := range p.Endpoints {
		if e.URL == key {
			start = i
			break
		}
	}
	result := append([]model.ServerEndpoint{}, p.Endpoints[start:]...)
	return append(result, p.Endpoints[:start]...)
}
func (c *clients) remember(p model.Server, e model.ServerEndpoint, success bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if success {
		c.next[p.ID] = e.URL
		return
	}
	for i, ep := range p.Endpoints {
		if ep.URL == e.URL {
			c.next[p.ID] = p.Endpoints[(i+1)%len(p.Endpoints)].URL
			return
		}
	}
}

// Control RPCs share the same channel as Raft, including reverse requests to
// peers whose listeners are unreachable. Only old peers use the HTTP fallback.
func (r *Runtime) request(ctx context.Context, id model.ID, path string, input, output any) error {
	request := channelRequest{Path: path}
	if command, ok := input.(store.Command); ok {
		request.Command = &command
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return err
	}
	if len(raw) > maxStateBytes {
		return errors.New("cluster request too large")
	}
	conn, err := r.layer.open(ctx, id, requestStream)
	if errors.Is(err, errLegacyPeer) {
		return r.requestDirect(ctx, id, path, input, output)
	}
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	if _, err = conn.Write(append(raw, '\n')); err != nil {
		return err
	}
	return json.NewDecoder(io.LimitReader(conn, maxStateBytes+1)).Decode(output)
}
