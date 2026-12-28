package transport

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/mevarx/locus/daemon/internal/store"
)

const (
	webCookieHTTPS = "__Host-locus_session"
	webCookieHTTP  = "locus_session"
	webSessionTTL  = 30 * 24 * time.Hour
)

type webSession struct {
	deviceID   string
	deviceName string
	expiresAt  time.Time
}

func isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func readSessionToken(r *http.Request) string {
	for _, name := range []string{webCookieHTTPS, webCookieHTTP} {
		if c, err := r.Cookie(name); err == nil && strings.TrimSpace(c.Value) != "" {
			return strings.TrimSpace(c.Value)
		}
	}
	return ""
}

func isSameOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func (s *WSServer) resolveWebSession(ctx context.Context, r *http.Request) (*store.PairedDevice, string, bool) {
	tok := readSessionToken(r)
	if tok == "" {
		return nil, "", false
	}
	tokHash := HashPairToken(tok)
	now := time.Now().UTC()

	s.mu.Lock()
	sess, ok := s.webSessions[tokHash]
	if ok && now.After(sess.expiresAt) {
		delete(s.webSessions, tokHash)
		ok = false
	}
	s.mu.Unlock()

	if !ok {
		rec, err := s.store.GetWebSession(ctx, tokHash)
		if err != nil {
			return nil, "", false
		}
		sess = webSession{
			deviceID:   rec.DeviceID,
			deviceName: rec.DeviceName,
			expiresAt:  rec.ExpiresAt,
		}
		s.mu.Lock()
		s.webSessions[tokHash] = sess
		s.mu.Unlock()
	}

	dev, err := s.store.GetPairedDevice(ctx, sess.deviceID)
	if err != nil || dev.RevokedAt != nil {
		s.mu.Lock()
		delete(s.webSessions, tokHash)
		s.mu.Unlock()
		_ = s.store.DeleteWebSession(ctx, tokHash)
		return nil, "", false
	}
	return dev, tok, true
}

func (s *WSServer) issueWebSession(w http.ResponseWriter, r *http.Request, dev *store.PairedDevice) error {
	rawTok := make([]byte, 32)
	if _, err := rand.Read(rawTok); err != nil {
		return err
	}
	sessionTok := base64.RawURLEncoding.EncodeToString(rawTok)
	tokHash := HashPairToken(sessionTok)
	expiresAt := time.Now().UTC().Add(webSessionTTL)

	if err := s.store.SaveWebSession(r.Context(), tokHash, dev.DeviceID, dev.Name, expiresAt); err != nil {
		return err
	}
	s.mu.Lock()
	s.webSessions[tokHash] = webSession{
		deviceID:   dev.DeviceID,
		deviceName: dev.Name,
		expiresAt:  expiresAt,
	}
	s.mu.Unlock()

	secure := isHTTPSRequest(r)
	cookieName := webCookieHTTP
	if secure {
		cookieName = webCookieHTTPS
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    sessionTok,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(webSessionTTL.Seconds()),
	})
	return nil
}

func (s *WSServer) handleWebPair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Origin") != "" && !isSameOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	var body struct {
		PairToken  string `json:"pair_token"`
		DeviceName string `json:"device_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}

	rawInput := strings.TrimSpace(body.PairToken)
	// Convenience: accept either a bare pair_token or the full JSON printed by `locus pair`.
	if strings.HasPrefix(rawInput, "{") {
		var qr PairingQR
		if err := json.Unmarshal([]byte(rawInput), &qr); err == nil && strings.TrimSpace(qr.PairToken) != "" {
			rawInput = strings.TrimSpace(qr.PairToken)
		}
	}
	if rawInput == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "pair_token is required"})
		return
	}

	ok, err := s.store.ConsumePairToken(r.Context(), HashPairToken(rawInput))
	if err != nil || !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid or expired pair token"})
		return
	}

	name := strings.TrimSpace(body.DeviceName)
	if name == "" {
		name = "Web Browser"
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "keygen failed"})
		return
	}
	dev, err := s.store.AddPairedDevice(r.Context(), &store.PairedDevice{
		Name:          name,
		Ed25519Pubkey: base64.StdEncoding.EncodeToString(pub),
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to register browser device"})
		return
	}

	if err := s.issueWebSession(w, r, dev); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "session creation failed"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"device_id":   dev.DeviceID,
		"device_name": dev.Name,
	})
}

func (s *WSServer) handleWebSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	dev, _, ok := s.resolveWebSession(r.Context(), r)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated": false,
			"protocol":      "locus.v1",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"protocol":      "locus.v1",
		"device_id":     dev.DeviceID,
		"device_name":   dev.Name,
	})
}

func (s *WSServer) handleWebLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Origin") != "" && !isSameOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	if tok := readSessionToken(r); tok != "" {
		tokHash := HashPairToken(tok)
		s.mu.Lock()
		delete(s.webSessions, tokHash)
		s.mu.Unlock()
		_ = s.store.DeleteWebSession(r.Context(), tokHash)
	}
	for _, name := range []string{webCookieHTTPS, webCookieHTTP} {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     "/",
			HttpOnly: true,
			Secure:   name == webCookieHTTPS,
			SameSite: http.SameSiteStrictMode,
			MaxAge:   -1,
		})
	}
	w.Header().Set("Clear-Site-Data", `"cookies", "storage", "cache"`)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleWebWS serves authenticated JSON WebSocket frames for the embedded self-hosted Web PWA.
// Enforces strict server-side Origin checking (CSWSH protection) and HttpOnly session cookie validation.
func (s *WSServer) handleWebWS(w http.ResponseWriter, r *http.Request) {
	if !isSameOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	dev, _, ok := s.resolveWebSession(r.Context(), r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Strict Origin check already performed above.
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(12 * 1024 * 1024)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer conn.CloseNow()

	readFrame := func(rCtx context.Context) ([]byte, error) {
		_, data, err := conn.Read(rCtx)
		return data, err
	}
	writeFrame := func(wCtx context.Context, plain []byte) error {
		return conn.Write(wCtx, websocket.MessageText, plain)
	}
	s.runSession(ctx, cancel, dev, conn, readFrame, writeFrame)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
