package transport

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mevarx/locus/daemon/internal/store"
)

const webauthnChallengeTTL = 2 * time.Minute

type webauthnChallenge struct {
	purpose   string // "register" | "login"
	deviceID  string // set for "register"
	rpID      string
	expiresAt time.Time
}

func requestRPID(r *http.Request) string {
	host := strings.TrimSpace(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		return strings.ToLower(h)
	}
	return strings.ToLower(host)
}

func (s *WSServer) newChallenge(purpose, deviceID, rpID string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	ch := base64.RawURLEncoding.EncodeToString(raw)
	now := time.Now().UTC()
	s.mu.Lock()
	for k, v := range s.webauthnChallenges {
		if now.After(v.expiresAt) {
			delete(s.webauthnChallenges, k)
		}
	}
	s.webauthnChallenges[ch] = webauthnChallenge{
		purpose:   purpose,
		deviceID:  deviceID,
		rpID:      rpID,
		expiresAt: now.Add(webauthnChallengeTTL),
	}
	s.mu.Unlock()
	return ch, nil
}

func (s *WSServer) consumeChallenge(ch, purpose, rpID string) (webauthnChallenge, bool) {
	s.mu.Lock()
	rec, ok := s.webauthnChallenges[ch]
	if ok {
		delete(s.webauthnChallenges, ch)
	}
	s.mu.Unlock()
	if !ok {
		return webauthnChallenge{}, false
	}
	if time.Now().UTC().After(rec.expiresAt) || rec.purpose != purpose || rec.rpID != rpID {
		return webauthnChallenge{}, false
	}
	return rec, true
}

func b64urlDecode(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty base64url value")
	}
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(s)
}

func (s *WSServer) handlePasskeyRegisterOptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Origin") != "" && !isSameOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	dev, _, ok := s.resolveWebSession(r.Context(), r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return
	}
	rpID := requestRPID(r)
	ch, err := s.newChallenge("register", dev.DeviceID, rpID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "challenge generation failed"})
		return
	}
	existing, _ := s.store.ListPasskeys(r.Context(), rpID)
	exclude := make([]map[string]any, 0, len(existing))
	for _, pk := range existing {
		exclude = append(exclude, map[string]any{
			"type": "public-key",
			"id":   pk.ID,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge": ch,
		"rp": map[string]any{
			"id":   rpID,
			"name": "Locus Control Room",
		},
		"user": map[string]any{
			"id":          base64.RawURLEncoding.EncodeToString([]byte(dev.DeviceID)),
			"name":        dev.Name,
			"displayName": dev.Name,
		},
		"pubKeyCredParams": []map[string]any{
			{"type": "public-key", "alg": -7}, // ES256 (ECDSA P-256)
		},
		"authenticatorSelection": map[string]any{
			"residentKey":      "preferred",
			"userVerification": "preferred",
		},
		"timeout":            60000,
		"attestation":        "none",
		"excludeCredentials": exclude,
	})
}

func (s *WSServer) handlePasskeyRegisterVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Origin") != "" && !isSameOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	dev, _, ok := s.resolveWebSession(r.Context(), r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return
	}
	var body struct {
		ID       string `json:"id"`
		Label    string `json:"label"`
		Response struct {
			ClientDataJSON    string `json:"clientDataJSON"`
			AttestationObject string `json:"attestationObject"`
		} `json:"response"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	clientDataBytes, err := b64urlDecode(body.Response.ClientDataJSON)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid clientDataJSON"})
		return
	}
	var cd struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		Origin    string `json:"origin"`
	}
	if err := json.Unmarshal(clientDataBytes, &cd); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "malformed clientDataJSON"})
		return
	}
	if cd.Type != "webauthn.create" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unexpected webauthn ceremony type"})
		return
	}
	if reqOrigin := strings.TrimSpace(r.Header.Get("Origin")); reqOrigin != "" && !strings.EqualFold(cd.Origin, reqOrigin) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "origin mismatch"})
		return
	}
	rpID := requestRPID(r)
	chRec, ok := s.consumeChallenge(cd.Challenge, "register", rpID)
	if !ok || chRec.deviceID != dev.DeviceID {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid or expired challenge"})
		return
	}

	attBytes, err := b64urlDecode(body.Response.AttestationObject)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid attestationObject"})
		return
	}
	credID, pubX, pubY, signCount, err := parseAttestationObjectES256(attBytes, rpID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	label := strings.TrimSpace(body.Label)
	if label == "" {
		label = dev.Name + " Passkey"
	}
	pk := &store.PasskeyRecord{
		ID:         base64.RawURLEncoding.EncodeToString(credID),
		DeviceID:   dev.DeviceID,
		Label:      label,
		PublicKeyX: base64.RawURLEncoding.EncodeToString(pubX),
		PublicKeyY: base64.RawURLEncoding.EncodeToString(pubY),
		SignCount:  signCount,
		RPID:       rpID,
	}
	if err := s.store.SavePasskey(r.Context(), pk); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to store passkey"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "passkey": pk})
}

func (s *WSServer) handlePasskeyLoginOptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Origin") != "" && !isSameOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	rpID := requestRPID(r)
	pks, err := s.store.ListPasskeys(r.Context(), rpID)
	if err != nil || len(pks) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no passkeys registered for this host yet; pair once and add a passkey in System"})
		return
	}
	ch, err := s.newChallenge("login", "", rpID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "challenge generation failed"})
		return
	}
	allow := make([]map[string]any, 0, len(pks))
	for _, pk := range pks {
		allow = append(allow, map[string]any{
			"type": "public-key",
			"id":   pk.ID,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge":        ch,
		"rpId":             rpID,
		"timeout":          60000,
		"userVerification": "preferred",
		"allowCredentials": allow,
	})
}

func (s *WSServer) handlePasskeyLoginVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Origin") != "" && !isSameOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	var body struct {
		ID       string `json:"id"`
		Response struct {
			ClientDataJSON    string `json:"clientDataJSON"`
			AuthenticatorData string `json:"authenticatorData"`
			Signature         string `json:"signature"`
		} `json:"response"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	clientDataBytes, err := b64urlDecode(body.Response.ClientDataJSON)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid clientDataJSON"})
		return
	}
	var cd struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		Origin    string `json:"origin"`
	}
	if err := json.Unmarshal(clientDataBytes, &cd); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "malformed clientDataJSON"})
		return
	}
	if cd.Type != "webauthn.get" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unexpected webauthn ceremony type"})
		return
	}
	if reqOrigin := strings.TrimSpace(r.Header.Get("Origin")); reqOrigin != "" && !strings.EqualFold(cd.Origin, reqOrigin) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "origin mismatch"})
		return
	}
	rpID := requestRPID(r)
	if _, ok := s.consumeChallenge(cd.Challenge, "login", rpID); !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid or expired challenge"})
		return
	}

	pk, err := s.store.GetPasskey(r.Context(), strings.TrimSpace(body.ID))
	if err != nil || pk.RPID != rpID {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unknown passkey"})
		return
	}
	dev, err := s.store.GetPairedDevice(r.Context(), pk.DeviceID)
	if err != nil || dev.RevokedAt != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "linked device has been revoked"})
		return
	}

	authData, err := b64urlDecode(body.Response.AuthenticatorData)
	if err != nil || len(authData) < 37 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid authenticatorData"})
		return
	}
	rpHash := sha256.Sum256([]byte(rpID))
	if !bytes.Equal(authData[:32], rpHash[:]) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "rpIdHash mismatch"})
		return
	}
	flags := authData[32]
	if flags&0x01 == 0 {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "user presence flag missing"})
		return
	}
	newCount := binary.BigEndian.Uint32(authData[33:37])
	if (pk.SignCount > 0 || newCount > 0) && newCount <= pk.SignCount {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "passkey sign counter regression detected"})
		return
	}

	sigBytes, err := b64urlDecode(body.Response.Signature)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid signature"})
		return
	}
	pubXBytes, err := b64urlDecode(pk.PublicKeyX)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "corrupt passkey x"})
		return
	}
	pubYBytes, err := b64urlDecode(pk.PublicKeyY)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "corrupt passkey y"})
		return
	}
	pubKey := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(pubXBytes),
		Y:     new(big.Int).SetBytes(pubYBytes),
	}
	cdHash := sha256.Sum256(clientDataBytes)
	signed := make([]byte, 0, len(authData)+len(cdHash))
	signed = append(signed, authData...)
	signed = append(signed, cdHash[:]...)
	digest := sha256.Sum256(signed)
	if !ecdsa.VerifyASN1(pubKey, digest[:], sigBytes) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid passkey signature"})
		return
	}

	_ = s.store.UpdatePasskeySignCount(r.Context(), pk.ID, newCount)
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

func (s *WSServer) handlePasskeyList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if _, _, ok := s.resolveWebSession(r.Context(), r); !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return
	}
	pks, err := s.store.ListPasskeys(r.Context(), "")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to list passkeys"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"passkeys": pks})
}

func (s *WSServer) handlePasskeyDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Origin") != "" && !isSameOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	if _, _, ok := s.resolveWebSession(r.Context(), r); !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*1024)).Decode(&body); err != nil || strings.TrimSpace(body.ID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	if err := s.store.DeletePasskey(r.Context(), strings.TrimSpace(body.ID)); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to delete passkey"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Minimal zero-dependency CBOR decoder for WebAuthn attestationObject & COSE ES256 keys ---

func parseAttestationObjectES256(attBytes []byte, rpID string) (credID, pubX, pubY []byte, signCount uint32, err error) {
	dec := &cborReader{data: attBytes}
	val, err := dec.readValue()
	if err != nil {
		return nil, nil, nil, 0, fmt.Errorf("decode attestationObject CBOR: %w", err)
	}
	top, ok := val.(map[any]any)
	if !ok {
		return nil, nil, nil, 0, errors.New("attestationObject must be a CBOR map")
	}
	authData, ok := top["authData"].([]byte)
	if !ok || len(authData) < 55 {
		return nil, nil, nil, 0, errors.New("missing or truncated authData")
	}
	rpHash := sha256.Sum256([]byte(rpID))
	if !bytes.Equal(authData[:32], rpHash[:]) {
		return nil, nil, nil, 0, errors.New("rpIdHash mismatch")
	}
	flags := authData[32]
	if flags&0x01 == 0 {
		return nil, nil, nil, 0, errors.New("user presence flag missing")
	}
	if flags&0x40 == 0 {
		return nil, nil, nil, 0, errors.New("attested credential data flag missing")
	}
	signCount = binary.BigEndian.Uint32(authData[33:37])
	// Skip 16-byte AAGUID at [37:53].
	credLen := int(binary.BigEndian.Uint16(authData[53:55]))
	if credLen <= 0 || len(authData) < 55+credLen {
		return nil, nil, nil, 0, errors.New("invalid credential ID length")
	}
	credID = append([]byte(nil), authData[55:55+credLen]...)
	coseReader := &cborReader{data: authData[55+credLen:]}
	coseVal, err := coseReader.readValue()
	if err != nil {
		return nil, nil, nil, 0, fmt.Errorf("decode COSE public key: %w", err)
	}
	coseMap, ok := coseVal.(map[any]any)
	if !ok {
		return nil, nil, nil, 0, errors.New("COSE key must be a map")
	}
	alg, _ := toInt64(coseMap[int64(3)])
	kty, _ := toInt64(coseMap[int64(1)])
	crv, _ := toInt64(coseMap[int64(-1)])
	if kty != 2 || alg != -7 || crv != 1 {
		return nil, nil, nil, 0, fmt.Errorf("unsupported passkey algorithm (want ES256 P-256, got kty=%d alg=%d crv=%d)", kty, alg, crv)
	}
	xBytes, okX := coseMap[int64(-2)].([]byte)
	yBytes, okY := coseMap[int64(-3)].([]byte)
	if !okX || !okY || len(xBytes) != 32 || len(yBytes) != 32 {
		return nil, nil, nil, 0, errors.New("invalid P-256 public key coordinates")
	}
	xInt := new(big.Int).SetBytes(xBytes)
	yInt := new(big.Int).SetBytes(yBytes)
	if !elliptic.P256().IsOnCurve(xInt, yInt) {
		return nil, nil, nil, 0, errors.New("public key point is not on P-256 curve")
	}
	return credID, append([]byte(nil), xBytes...), append([]byte(nil), yBytes...), signCount, nil
}

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case uint64:
		return int64(n), true
	default:
		return 0, false
	}
}

type cborReader struct {
	data []byte
	pos  int
}

func (c *cborReader) readByte() (byte, error) {
	if c.pos >= len(c.data) {
		return 0, errors.New("unexpected EOF")
	}
	b := c.data[c.pos]
	c.pos++
	return b, nil
}

func (c *cborReader) readUint(ai byte) (uint64, error) {
	switch {
	case ai < 24:
		return uint64(ai), nil
	case ai == 24:
		b, err := c.readByte()
		return uint64(b), err
	case ai == 25:
		if c.pos+2 > len(c.data) {
			return 0, errors.New("unexpected EOF")
		}
		v := binary.BigEndian.Uint16(c.data[c.pos : c.pos+2])
		c.pos += 2
		return uint64(v), nil
	case ai == 26:
		if c.pos+4 > len(c.data) {
			return 0, errors.New("unexpected EOF")
		}
		v := binary.BigEndian.Uint32(c.data[c.pos : c.pos+4])
		c.pos += 4
		return uint64(v), nil
	case ai == 27:
		if c.pos+8 > len(c.data) {
			return 0, errors.New("unexpected EOF")
		}
		v := binary.BigEndian.Uint64(c.data[c.pos : c.pos+8])
		c.pos += 8
		return v, nil
	default:
		return 0, fmt.Errorf("unsupported CBOR additional info %d", ai)
	}
}

func (c *cborReader) readValue() (any, error) {
	b, err := c.readByte()
	if err != nil {
		return nil, err
	}
	major := b >> 5
	ai := b & 0x1f
	switch major {
	case 0: // unsigned int
		u, err := c.readUint(ai)
		return int64(u), err
	case 1: // negative int
		u, err := c.readUint(ai)
		return -1 - int64(u), err
	case 2: // byte string
		n, err := c.readUint(ai)
		if err != nil || uint64(len(c.data)-c.pos) < n {
			return nil, errors.New("invalid CBOR byte string")
		}
		out := c.data[c.pos : c.pos+int(n)]
		c.pos += int(n)
		return out, nil
	case 3: // text string
		n, err := c.readUint(ai)
		if err != nil || uint64(len(c.data)-c.pos) < n {
			return nil, errors.New("invalid CBOR text string")
		}
		out := string(c.data[c.pos : c.pos+int(n)])
		c.pos += int(n)
		return out, nil
	case 4: // array
		n, err := c.readUint(ai)
		if err != nil || n > 1024 {
			return nil, errors.New("invalid CBOR array")
		}
		arr := make([]any, 0, int(n))
		for i := uint64(0); i < n; i++ {
			v, err := c.readValue()
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		return arr, nil
	case 5: // map
		n, err := c.readUint(ai)
		if err != nil || n > 1024 {
			return nil, errors.New("invalid CBOR map")
		}
		m := make(map[any]any, int(n))
		for i := uint64(0); i < n; i++ {
			k, err := c.readValue()
			if err != nil {
				return nil, err
			}
			v, err := c.readValue()
			if err != nil {
				return nil, err
			}
			m[k] = v
		}
		return m, nil
	case 7: // simple / float
		switch ai {
		case 20:
			return false, nil
		case 21:
			return true, nil
		case 22, 23:
			return nil, nil
		default:
			return nil, fmt.Errorf("unsupported CBOR simple value %d", ai)
		}
	default:
		return nil, fmt.Errorf("unsupported CBOR major type %d", major)
	}
}
