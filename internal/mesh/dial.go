package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/eWloYW8/GraphWAN/internal/link"
	"github.com/eWloYW8/GraphWAN/internal/model"
	"github.com/eWloYW8/GraphWAN/internal/peer"
	"github.com/eWloYW8/GraphWAN/internal/transport"
)

type introduction struct {
	Candidate    string `json:"candidate"`
	Target       string `json:"target,omitempty"`
	Endpoint     string `json:"endpoint"`
	Scope        string `json:"scope,omitempty"`
	PathExchange bool   `json:"path_exchange,omitempty"`
	Ack          bool   `json:"ack,omitempty"`
}

const (
	introRetransmitInitial = 1 * time.Second
	introRetransmitMax     = 2 * time.Second
)

func sendIntroduction(ctx context.Context, channel *peer.Channel, intro introduction) error {
	encoded, _ := json.Marshal(intro)
	msg := append([]byte{0}, encoded...)
	if err := channel.Send(ctx, msg); err != nil {
		return err
	}
	if !channel.Unreliable() {
		return nil
	}
	// On unreliable transports, confirm the responder accepted introduction
	// before starting Link heartbeats so a dropped or reordered introduction
	// cannot be superseded by the initial ping. Start at 1s with backoff so
	// high-RTT WAN links to v0.3.3 peers (no ACK, no case 0:) are not killed
	// by an early duplicate before the responder's first ping/path arrives.
	wait := introRetransmitInitial
	for {
		readCtx, cancel := context.WithTimeout(ctx, wait)
		raw, err := channel.Receive(readCtx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) {
				if err := channel.Send(ctx, msg); err != nil {
					return err
				}
				wait = min(wait*2, introRetransmitMax)
				continue
			}
			return err
		}
		if len(raw) == 1 && raw[0] == 0 {
			return nil
		}
		// Any valid responder Link control message (ping or path) also proves
		// introduction succeeded, preserving compatibility with older peers.
		if len(raw) > 0 && (raw[0] == 2 || raw[0] == 8) {
			return nil
		}
	}
}

func receiveIntroduction(ctx context.Context, channel *peer.Channel) (introduction, error) {
	raw, err := channel.Receive(ctx)
	if err != nil {
		return introduction{}, err
	}
	var intro introduction
	if len(raw) < 2 || len(raw) > 256 || raw[0] != 0 {
		return intro, errors.New("missing link introduction")
	}
	if err := json.Unmarshal(raw[1:], &intro); err != nil {
		return intro, err
	}
	if len(intro.Candidate) != 32 || len(intro.Endpoint) != 32 || (intro.Scope != "" && len(intro.Scope) != 32) {
		return intro, errors.New("invalid candidate identity")
	}
	return intro, nil
}
func (g *group) schedule() {
	defer g.wg.Done()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		g.edge.Tick()
		g.deduplicate()
		g.retireSessions()
		cfg := g.policy.Load()
		candidates := g.candidates(cfg, true)
		valid := map[string]bool{}
		for _, candidate := range candidates {
			valid[candidate.ID] = true
		}
		g.mu.Lock()
		for id, state := range g.attempts {
			if state.candidate.Port != 0 && state.cancel != nil && !g.extensionNeededLocked(id) {
				state.cancel()
			}
			if !valid[id] && !state.inflight {
				delete(g.attempts, id)
			}
		}
		// Visit untried/least-recently-tried extension ports first. A long sweep
		// must not repeatedly revisit its first ports when their cooldown expires.
		slices.SortStableFunc(candidates, func(a, b link.Candidate) int {
			if a.Port == 0 && b.Port == 0 {
				return 0
			}
			if a.Port == 0 {
				return -1
			}
			if b.Port == 0 {
				return 1
			}
			var at, bt time.Time
			if state := g.attempts[a.ID]; state != nil {
				at = state.last
			}
			if state := g.attempts[b.ID]; state != nil {
				bt = state.last
			}
			return at.Compare(bt)
		})
		g.mu.Unlock()
		for _, candidate := range candidates {
			g.mu.Lock()
			if g.ctx.Err() != nil {
				g.mu.Unlock()
				return
			}
			connected := g.candidateConnectedLocked(candidate.ID)
			state := g.attempts[candidate.ID]
			if state == nil {
				state = &attempt{candidate: candidate}
				g.attempts[candidate.ID] = state
			}
			if connected || state.inflight || time.Now().Before(state.next) {
				g.mu.Unlock()
				continue
			}
			extended := candidate.Port != 0
			slots := g.mesh.slots
			timeout := 12 * time.Second
			if extended {
				if g.extensionStart.IsZero() {
					g.extensionStart = time.Now().Add(5 * time.Second)
				}
				if time.Now().Before(g.extensionStart) || g.extensionInflight >= 2 || !g.extensionNeededLocked(candidate.ID) {
					g.mu.Unlock()
					continue
				}
				slots = g.mesh.extensionSlots
				timeout = 4 * time.Second
			}
			select {
			case slots <- struct{}{}:
			default:
				g.mu.Unlock()
				continue
			}
			// The candidate list was built outside the lock. A configuration
			// update may have revoked it before this slot became available.
			if !g.allowsCandidateLocked(g.policy.Load(), candidate) {
				<-slots
				g.mu.Unlock()
				continue
			}
			if extended {
				if !g.mesh.allowExtensionAttempt() {
					<-slots
					g.mu.Unlock()
					continue
				}
				g.extensionInflight++
			}
			dialCtx, cancel := context.WithTimeout(g.ctx, timeout)
			state.inflight, state.candidate, state.cancel = true, candidate, cancel
			state.last = time.Now()
			g.wg.Add(1)
			g.mu.Unlock()
			go func() {
				defer cancel()
				defer g.wg.Done()
				defer func() { <-slots }()
				err := g.dial(dialCtx, candidate)
				g.mu.Lock()
				defer g.mu.Unlock()
				state.inflight, state.cancel = false, nil
				if extended {
					g.extensionInflight--
				}
				if err == nil {
					state.delay = time.Second
					state.next = time.Time{}
					return
				}
				if extended {
					// Bound repeated attempts after a failed probe.
					state.delay = 2 * time.Minute
					state.next = time.Now().Add(state.delay + time.Duration(rand.Int64N(int64(30*time.Second))))
					return
				}
				state.delay = min(max(time.Second, state.delay*2), 30*time.Second)
				state.next = time.Now().Add(state.delay/2 + time.Duration(rand.Int64N(int64(state.delay/2)+1)))
			}()
		}
		select {
		case <-g.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
func (g *group) dial(ctx context.Context, candidate link.Candidate) error {
	parsed, err := url.Parse(candidate.Endpoint.URL)
	if err != nil {
		return err
	}
	target, err := candidate.DialTarget()
	if err != nil {
		return err
	}
	address, err := transport.EndpointDialAddress(candidate.Endpoint, candidate.Family, target)
	if err != nil {
		return err
	}
	if err := g.mesh.checkUnderlayRoute(address); err != nil {
		return err
	}
	var raw transport.Conn
	if candidate.Endpoint.Transport == model.TCP && candidate.Method == link.Punch {
		conn, err := g.mesh.dialTCPPunch(ctx, candidate, g.policy.Load().peer.PublicKey)
		if err != nil {
			return err
		}
		raw = conn
	} else if candidate.Endpoint.Transport == model.TCP {
		dialer := net.Dialer{}
		conn, err := transport.DialTCP(ctx, &dialer, "tcp"+strconv.Itoa(candidate.Family), address)
		if err != nil {
			return err
		}
		raw = transport.NewStream(conn)
	} else if candidate.Endpoint.Transport == model.WS || candidate.Endpoint.Transport == model.WSS {
		conn, err := transport.DialWebSocketAt(ctx, candidate.Endpoint, candidate.Family, g.policy.Load().peer.PublicKey, nil, target)
		if err != nil {
			return err
		}
		raw = conn
	} else if candidate.Endpoint.Transport == model.GRPC {
		conn, err := transport.DialGRPCAt(ctx, candidate.Endpoint, candidate.Family, g.policy.Load().peer.PublicKey, nil, target)
		if err != nil {
			return err
		}
		raw = conn
	} else if candidate.Endpoint.Transport == model.QUIC {
		conn, err := g.mesh.quic.DialAt(ctx, candidate.Endpoint, candidate.Family, g.policy.Load().peer.PublicKey, target)
		if err != nil {
			return err
		}
		raw = conn
	} else {
		if !target.IsValid() {
			target, err = netip.ParseAddr(parsed.Hostname())
		}
		if err != nil || !target.IsValid() {
			return errors.New("unresolved UDP candidate")
		}
		port, err := strconv.ParseUint(parsed.Port(), 10, 16)
		if err != nil {
			return err
		}
		if candidate.Port != 0 {
			port = uint64(candidate.Port)
		}
		conn, err := g.mesh.udp.Dial(netip.AddrPortFrom(target, uint16(port)))
		if err != nil {
			return err
		}
		raw = conn
	}
	// The actual socket can have a different source from the route lookup.
	if g.mesh.overlaySource(raw.LocalAddr()) {
		raw.Close()
		return errors.New("underlay socket uses a GraphWAN address")
	}
	channel, err := peer.Dial(ctx, raw, g.mesh.secure(g.policy.Load(), candidate.Endpoint.Transport))
	if err != nil {
		return err
	}
	intro := introduction{Candidate: candidate.ID, Endpoint: endpointFingerprint(candidate.Endpoint), Scope: link.ScopeIdentity(candidate.Scope), PathExchange: true, Ack: channel.Unreliable()}
	if candidate.Target.IsValid() {
		intro.Target = candidate.Target.String()
	}
	if err := sendIntroduction(ctx, channel, intro); err != nil {
		channel.Close()
		return err
	}
	g.register(channel, candidate, false)
	return nil
}

// Retire only older sessions with a healthy replacement for the same candidate,
// after both endpoints have finished selecting their current common Link.
func (g *group) retireSessions() {
	g.mu.Lock()
	newest := map[string]*link.Link{}
	for _, l := range g.links {
		candidate := l.Info().CandidateID
		if l.Healthy() && (newest[candidate] == nil || l.Created().After(newest[candidate].Created())) {
			newest[candidate] = l
		}
	}
	retire := []*link.Link{}
	for _, l := range g.links {
		if g.retiring[l.ID()] != nil {
			continue // Let the acknowledged duplicate-retirement protocol finish.
		}
		replacement := newest[l.Info().CandidateID]
		if replacement == nil || !l.RenewalDue() || !l.Created().Before(replacement.Created()) || !g.edge.CanRetire(l.ID()) {
			continue
		}
		oldPath, oldKnown := l.Path()
		newPath, newKnown := replacement.Path()
		if oldKnown && (!newKnown || oldPath == newPath) {
			// On both endpoints, wait for address exchange and coordinated
			// retirement to transfer every alias before dropping this keeper.
			continue
		}
		retire = append(retire, l)
	}
	g.mu.Unlock()
	for _, l := range retire {
		l.Close()
	}
}

// Called under g.mu. Preserve renewal of an established extended candidate,
// but stop searching other ports as soon as any path on this edge is healthy.
func (g *group) extensionNeededLocked(id string) bool {
	healthy := false
	for _, l := range g.links {
		if l.Healthy() {
			if l.Info().CandidateID == id {
				return true
			}
			healthy = true
		}
	}
	return !healthy
}

// Separate from normal dial slots: unavailable ordinary candidates must not
// prevent the extension from running, and scanning must not starve direct dials.
func (m *Mesh) allowExtensionAttempt() bool {
	m.extensionMu.Lock()
	defer m.extensionMu.Unlock()
	now := time.Now()
	if now.Before(m.extensionNext) {
		return false
	}
	m.extensionNext = now.Add(500 * time.Millisecond)
	return true
}
