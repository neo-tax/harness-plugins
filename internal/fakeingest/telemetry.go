package fakeingest

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/neo-tax/harness-plugins/contract"
)

// telemetryCredential is one credential the fake issued to a device.
type telemetryCredential struct {
	device    *device
	expiresAt time.Time
}

// issueTelemetryCredential trades a live device key for a telemetry
// credential, as Neo.Tax's POST /harness/v1/telemetry-credentials does
// (platform-new's otlp-ingest#telemetry-credential-exchange). It honors the
// same faults as the events endpoint.
//
// @spec: session-event-wire-contract#telemetry-credential-exchange
// @spec: claude-code-telemetry-export#fake-ingest-accepts-otlp
func (s *Server) issueTelemetryCredential(w http.ResponseWriter, r *http.Request) {
	switch s.takeFault() {
	case FaultUnauthorized:
		writeError(w, http.StatusUnauthorized, "fault: unauthorized")
		return
	case FaultForbidden:
		writeError(w, http.StatusForbidden, "fault: forbidden")
		return
	case FaultServerError:
		writeError(w, http.StatusInternalServerError, "fault: server error")
		return
	case FaultStall:
		select {
		case <-time.After(s.opts.StallFor):
		case <-r.Context().Done():
			return
		}
	}

	key, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	d := s.byKey[key]
	live := d != nil && !d.revoked
	s.mu.Unlock()
	if !live {
		writeError(w, http.StatusUnauthorized, "invalid or revoked device key")
		return
	}
	body, ok := readBody(w, r)
	if !ok || !versionAccepted(w, body) {
		return
	}
	if err := contract.ValidateTelemetryCredentialRequest(body); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	cred := randomID("ntc_")
	expires := s.now().Add(s.opts.TelemetryCredentialTTL).UTC().Truncate(time.Millisecond)
	s.mu.Lock()
	s.telemetryCredentials[cred] = &telemetryCredential{device: d, expiresAt: expires}
	s.issuedCredentials++
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, contract.TelemetryCredentialResponse{TelemetryCredential: cred, ExpiresAt: expires})
}

// telemetrySender is the device a presented OTLP key sends as: the device a
// telemetry credential was issued to, while the credential is unexpired and
// the device is not revoked. known is true for any key the fake ever issued
// as a telemetry credential, so an expired one is refused rather than taken
// for an ingest key.
func (s *Server) telemetrySender(key string) (deviceID string, live, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.telemetryCredentials[key]
	if c == nil {
		return "", false, false
	}
	if c.device.revoked || !s.now().Before(c.expiresAt) {
		return "", false, true
	}
	return c.device.ID, true, true
}

// IssuedTelemetryCredentials is how many telemetry credentials the fake has
// issued, for tests that count requests.
func (s *Server) IssuedTelemetryCredentials() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.issuedCredentials
}

func (s *Server) listTelemetryCredentials(w http.ResponseWriter, _ *http.Request) {
	type issued struct {
		DeviceID  string    `json:"device_id"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	s.mu.Lock()
	out := []issued{}
	for _, c := range s.telemetryCredentials {
		out = append(out, issued{DeviceID: c.device.ID, ExpiresAt: c.expiresAt})
	}
	s.mu.Unlock()
	b, _ := json.Marshal(out)
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}
