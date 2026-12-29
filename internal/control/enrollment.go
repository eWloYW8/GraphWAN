package control

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/eWloYW8/GraphWAN/internal/model"
	"github.com/eWloYW8/GraphWAN/internal/store"
)

type enrollmentToken struct {
	Expires time.Time `json:"expires"`
}

func enrollmentKey(token string) string {
	h := tokenHash(token)
	return "enrollment/" + hex.EncodeToString(h[:])
}

func expiredEnrollmentKeys(db *store.Store, now time.Time) []string {
	image, err := db.Export()
	if err != nil {
		return nil
	}
	var expired []string
	for key, raw := range image.Records {
		if !strings.HasPrefix(key, "enrollment/") {
			continue
		}
		if strings.HasSuffix(key, "/receipt") {
			var receipt enrollmentReceipt
			if json.Unmarshal(raw, &receipt) == nil && !now.Before(receipt.Expires) {
				expired = append(expired, key)
			}
			continue
		}
		var tok enrollmentToken
		if json.Unmarshal(raw, &tok) == nil && !now.Before(tok.Expires) {
			expired = append(expired, key)
		}
	}
	return expired
}

func sweepEnrollmentKeys(records *store.Records, keys []string, now time.Time) {
	for _, key := range keys {
		raw := records.Get(key)
		if raw == nil {
			continue
		}
		if strings.HasSuffix(key, "/receipt") {
			var receipt enrollmentReceipt
			if json.Unmarshal(raw, &receipt) == nil && !now.Before(receipt.Expires) {
				_ = records.Delete(key)
			}
			continue
		}
		var tok enrollmentToken
		if json.Unmarshal(raw, &tok) == nil && !now.Before(tok.Expires) {
			_ = records.Delete(key)
		}
	}
}

func (s *Server) createEnrollmentToken(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TTLSeconds int `json:"ttl_seconds"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.TTLSeconds == 0 {
		in.TTLSeconds = 3600
	}
	if in.TTLSeconds < 60 || in.TTLSeconds > 86400 {
		fail(w, 422, "token lifetime must be 60–86400 seconds")
		return
	}
	now := time.Now()
	expired := expiredEnrollmentKeys(s.db, now)
	token := randomToken()
	record := enrollmentToken{Expires: now.Add(time.Duration(in.TTLSeconds) * time.Second)}
	raw, err := json.Marshal(record)
	if err != nil {
		s.internal(w, err)
		return
	}
	if err := s.db.WriteRecords(func(r *store.Records) error {
		sweepEnrollmentKeys(r, expired, now)
		return r.Put(enrollmentKey(token), raw)
	}); err != nil {
		s.internal(w, err)
		return
	}
	state, err := s.db.Read()
	if err != nil {
		s.internal(w, err)
		return
	}
	directory := state.ServerDirectory()
	if directory == nil {
		fail(w, 503, "server directory unavailable")
		return
	}
	invitation, err := (model.AgentInvitation{Kind: "graphwan-agent", Version: 1, Token: token, ExpiresAt: record.Expires, Directory: *directory}).Encode()
	if err != nil {
		s.internal(w, err)
		return
	}
	respond(w, 201, map[string]any{"token": token, "invitation": invitation, "expires_at": record.Expires})
}
func (s *Server) enroll(w http.ResponseWriter, r *http.Request) {
	if !s.auth.allowAttempt(r) {
		fail(w, 429, "too many enrollment attempts")
		return
	}
	token := bearer(r)
	if token == "" {
		fail(w, 401, "enrollment token required")
		return
	}
	var in struct {
		Name string `json:"name"`
		CSR  []byte `json:"csr"`
	}
	if !decode(w, r, &in) {
		return
	}
	if len(in.CSR) > 4096 {
		fail(w, 400, "CSR too large")
		return
	}
	requestID := r.Header.Get("Idempotency-Key")
	if len(requestID) > 128 {
		fail(w, 400, "idempotency key too long")
		return
	}
	now := time.Now()
	if err := s.db.ReadRecords(func(records *store.Records) error {
		if raw := records.Get(enrollmentKey(token)); raw != nil {
			var record enrollmentToken
			if json.Unmarshal(raw, &record) == nil && now.Before(record.Expires) {
				return nil
			}
		}
		if requestID != "" {
			if raw := records.Get(enrollmentKey(token) + "/receipt"); raw != nil {
				var previous enrollmentReceipt
				if json.Unmarshal(raw, &previous) == nil && previous.RequestID == requestID && now.Before(previous.Expires) {
					return nil
				}
			}
		}
		return errInvalidToken
	}); err != nil {
		fail(w, 401, "invalid or expired enrollment token")
		return
	}
	id := model.NewID()
	certificate, pub, err := s.ca.IssueAgent(id, in.CSR)
	if err != nil {
		fail(w, 400, "invalid Ed25519 certificate request")
		return
	}
	requestHash := sha256.Sum256(append(append([]byte{}, in.CSR...), []byte(in.Name)...))
	expired := expiredEnrollmentKeys(s.db, now)
	var receipt enrollmentReceipt
	var replayed bool
	var state model.State
	for range 8 {
		current, err := s.db.Read()
		if err != nil {
			s.internal(w, err)
			return
		}
		state, err = s.db.UpdateWithRecords(current.Revision, func(state *model.State, records *store.Records) error {
			if requestID != "" {
				var previous enrollmentReceipt
				if raw := records.Get(enrollmentKey(token) + "/receipt"); raw != nil {
					if json.Unmarshal(raw, &previous) != nil || previous.RequestID != requestID || previous.RequestHash != requestHash || !time.Now().Before(previous.Expires) {
						return errInvalidToken
					}
					for _, agent := range state.Agents {
						if agent.ID == previous.AgentID && !agent.Revoked {
							receipt = previous
							replayed = true
							return errEnrollmentReplay
						}
					}
					return errInvalidToken
				}
			}
			var record enrollmentToken
			if err := json.Unmarshal(records.Get(enrollmentKey(token)), &record); err != nil || !time.Now().Before(record.Expires) {
				return errInvalidToken
			}
			sweepEnrollmentKeys(records, expired, now)
			state.Agents = append(state.Agents, model.Agent{ID: id, Name: in.Name, PublicKey: pub, ListenPort: model.DefaultPort, ExcludeContainerIPs: true, STUNServers: model.DefaultSTUNServers(), Endpoints: []model.Endpoint{}})
			if requestID != "" {
				receipt = enrollmentReceipt{RequestID: requestID, RequestHash: requestHash, Expires: record.Expires, AgentID: id, Certificate: certificate, Revision: state.Revision + 1}
				raw, err := json.Marshal(receipt)
				if err != nil {
					return err
				}
				if err := records.Put(enrollmentKey(token)+"/receipt", raw); err != nil {
					return err
				}
			}
			return records.Delete(enrollmentKey(token))
		})
		if errors.Is(err, errEnrollmentReplay) && replayed {
			respond(w, 201, map[string]any{"agent_id": receipt.AgentID, "certificate": receipt.Certificate, "ca_certificate": s.ca.PEM, "revision": receipt.Revision, "servers": current.ServerDirectory()})
			return
		}
		if errors.Is(err, store.ErrUnavailable) {
			s.internal(w, err)
			return
		}
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		if errors.Is(err, errInvalidToken) {
			fail(w, 401, "invalid or expired enrollment token")
			return
		}
		if err != nil {
			fail(w, 422, err.Error())
			return
		}
		s.notify()
		respond(w, 201, map[string]any{"agent_id": id, "certificate": certificate, "ca_certificate": s.ca.PEM, "revision": state.Revision, "servers": state.ServerDirectory()})
		return
	}
	fail(w, 409, "configuration is busy; retry enrollment")
}

var errInvalidToken = errors.New("invalid enrollment token")

// A receipt makes an exact enrollment retry recoverable after response loss.
// It never permits a second identity and expires with the original token.
type enrollmentReceipt struct {
	RequestID   string    `json:"request_id"`
	RequestHash [32]byte  `json:"request_hash"`
	Expires     time.Time `json:"expires"`
	AgentID     model.ID  `json:"agent_id"`
	Certificate []byte    `json:"certificate"`
	Revision    uint64    `json:"revision"`
}

var errEnrollmentReplay = errors.New("enrollment already committed")

func (s *Server) renewAgent(w http.ResponseWriter, r *http.Request) {
	id, err := s.authenticatedAgent(r)
	if err != nil {
		fail(w, 401, "valid agent certificate required")
		return
	}
	var in struct {
		CSR []byte `json:"csr"`
	}
	if !decode(w, r, &in) {
		return
	}
	if len(in.CSR) == 0 || len(in.CSR) > 4096 {
		fail(w, 400, "invalid CSR size")
		return
	}
	csr, err := x509.ParseCertificateRequest(in.CSR)
	if err != nil || csr.CheckSignature() != nil {
		fail(w, 400, "invalid Ed25519 certificate request")
		return
	}
	pub, ok := csr.PublicKey.(ed25519.PublicKey)
	if !ok {
		fail(w, 400, "invalid Ed25519 certificate request")
		return
	}
	state, err := s.db.Read()
	if err != nil {
		s.internal(w, err)
		return
	}
	matched := false
	for _, a := range state.Agents {
		if a.ID == id {
			if a.Revoked {
				fail(w, 401, "valid agent certificate required")
				return
			}
			matched = pub.Equal(ed25519.PublicKey(a.PublicKey))
			break
		}
	}
	if !matched {
		fail(w, 403, "CSR public key does not match agent identity")
		return
	}
	certificate, _, err := s.ca.IssueAgent(id, in.CSR)
	if err != nil {
		s.internal(w, err)
		return
	}
	respond(w, 200, map[string]any{"certificate": certificate})
}
