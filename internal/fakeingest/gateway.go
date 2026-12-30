package fakeingest

import (
	"net/http"
	"strings"

	"github.com/neo-tax/harness-plugins/contract"
)

// fakeOpenRouterPath is where the fake answers OpenRouter's key check; the
// Gateway keys it issues carry a base URL under it.
const fakeOpenRouterPath = "/_fake/openrouter"

// issueGatewayKey issues a live device a Gateway key, as Neo.Tax's POST
// /harness/v1/gateway-key does (platform-new's managed-gateway#key-for-device),
// replacing any key the device held, as managed-gateway#one-key-per-device
// does. Its base URL is the fake's own OpenRouter stand-in.
//
// @spec: session-event-wire-contract#gateway-key-exchange
// @spec: managed-gateway-key#fake-ingest-issues-gateway-keys
func (s *Server) issueGatewayKey(w http.ResponseWriter, r *http.Request) {
	switch s.takeFault() {
	case FaultUnauthorized:
		writeError(w, http.StatusUnauthorized, "fault: unauthorized")
		return
	case FaultForbidden:
		writeError(w, http.StatusForbidden, "fault: the managed gateway is not on for this organization")
		return
	case FaultConflict:
		writeError(w, http.StatusConflict, "fault: a newer gateway key was issued to this device; use that one")
		return
	case FaultRateLimited:
		w.Header().Set("Retry-After", "3600")
		writeError(w, http.StatusTooManyRequests, "fault: too many gateway keys issued; try again later")
		return
	case FaultServerError:
		writeError(w, http.StatusInternalServerError, "fault: server error")
		return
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
	if err := contract.ValidateGatewayKeyRequest(body); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	gatewayKey := randomID("sk-or-v1-fake-")
	s.mu.Lock()
	for k, owner := range s.gatewayKeys {
		if owner == d {
			delete(s.gatewayKeys, k)
		}
	}
	s.gatewayKeys[gatewayKey] = d
	s.issuedGatewayKeys++
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, contract.GatewayKeyResponse{GatewayKey: gatewayKey, BaseURL: baseURLOf(r) + fakeOpenRouterPath})
}

// checkGatewayKey answers OpenRouter's GET /api/v1/key for a key the fake
// issued: 200 while it is live, 401 otherwise, as OpenRouter answers a key it
// does not know.
func (s *Server) checkGatewayKey(w http.ResponseWriter, r *http.Request) {
	key, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !s.GatewayKeyLive(key) {
		writeError(w, http.StatusUnauthorized, "User not found.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"label": "fake"}})
}

// GatewayKeyLive reports whether key is a Gateway key the fake issued and has
// not since replaced or deleted.
func (s *Server) GatewayKeyLive(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.gatewayKeys[key]
	return d != nil && !d.revoked
}

// DeleteGatewayKey deletes a key as OpenRouter would when Neo.Tax deletes
// it, so the key check rejects it.
func (s *Server) DeleteGatewayKey(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.gatewayKeys, key)
}

// IssuedGatewayKeys is how many Gateway keys the fake has issued, for tests
// that count requests.
func (s *Server) IssuedGatewayKeys() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.issuedGatewayKeys
}
