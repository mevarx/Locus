package transport

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
)

func buildTestAttestationObject(t *testing.T, rpID string, credID []byte, pub *ecdsa.PublicKey, signCount uint32) []byte {
	t.Helper()
	x := make([]byte, 32)
	y := make([]byte, 32)
	pub.X.FillBytes(x)
	pub.Y.FillBytes(y)

	// Minimal deterministic CBOR encoding for COSE EC2 P-256 key map (5 entries):
	// { 1: 2, 3: -7, -1: 1, -2: x(32), -3: y(32) }
	var cose bytes.Buffer
	cose.WriteByte(0xa5)
	cose.Write([]byte{0x01, 0x02}) // 1: 2 (EC2)
	cose.Write([]byte{0x03, 0x26}) // 3: -7 (ES256)
	cose.Write([]byte{0x20, 0x01}) // -1: 1 (P-256)
	cose.Write([]byte{0x21, 0x58, 0x20})
	cose.Write(x)
	cose.Write([]byte{0x22, 0x58, 0x20})
	cose.Write(y)

	rpHash := sha256.Sum256([]byte(rpID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(0x41) // UP (0x01) | AT (0x40)
	_ = binary.Write(&authData, binary.BigEndian, signCount)
	authData.Write(make([]byte, 16)) // AAGUID
	_ = binary.Write(&authData, binary.BigEndian, uint16(len(credID)))
	authData.Write(credID)
	authData.Write(cose.Bytes())

	// CBOR map {"authData": <bytes>}
	var att bytes.Buffer
	att.WriteByte(0xa1)
	att.WriteByte(0x68) // text(8)
	att.WriteString("authData")
	ad := authData.Bytes()
	att.WriteByte(0x58) // bstr(1-byte len)
	att.WriteByte(byte(len(ad)))
	att.Write(ad)
	return att.Bytes()
}

func TestPersistentWebSessionSurvivesRestartAndPasskeyFlow(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "locus.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	vmID, err := LoadOrCreateVMIdentity(filepath.Join(t.TempDir(), "vm_identity.json"))
	if err != nil {
		t.Fatalf("vm id: %v", err)
	}
	eng := runtime.NewEngine(st, &runtime.DemoLLMClient{}, runtime.NewRegistry(), nil, runtime.Config{})
	srv1 := NewWSServer(vmID, st, eng, nil)
	ts1 := httptest.NewServer(srv1.Handler())
	defer ts1.Close()
	u1, _ := url.Parse(ts1.URL)
	rpID := u1.Hostname()

	// 1. Pair browser on srv1.
	qr, err := CreatePairToken(ctx, st, vmID, "ws://"+u1.Host+"/v1/ws")
	if err != nil {
		t.Fatalf("CreatePairToken: %v", err)
	}
	pairBody, _ := json.Marshal(map[string]any{"pair_token": qr.PairToken, "device_name": "Laptop"})
	req, _ := http.NewRequest(http.MethodPost, ts1.URL+"/api/web/pair", bytes.NewReader(pairBody))
	req.Header.Set("Origin", ts1.URL)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("pair failed: status=%v err=%v", resp, err)
	}
	cookies := resp.Cookies()
	_ = resp.Body.Close()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie")
	}
	sessCookie := cookies[0]

	// 2. Simulate daemon restart: brand-new WSServer instance with empty in-memory map.
	srv2 := NewWSServer(vmID, st, eng, nil)
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()

	checkReq, _ := http.NewRequest(http.MethodGet, ts2.URL+"/api/web/session", nil)
	checkReq.AddCookie(sessCookie)
	checkResp, err := http.DefaultClient.Do(checkReq)
	if err != nil || checkResp.StatusCode != http.StatusOK {
		t.Fatalf("session check after restart failed: %v", err)
	}
	var sessState struct {
		Authenticated bool `json:"authenticated"`
	}
	_ = json.NewDecoder(checkResp.Body).Decode(&sessState)
	_ = checkResp.Body.Close()
	if !sessState.Authenticated {
		t.Fatal("expected browser session to persist across daemon restart")
	}

	// 3. Register a real P-256 Passkey on srv2.
	regOptReq, _ := http.NewRequest(http.MethodPost, ts2.URL+"/api/web/passkey/register/options", nil)
	regOptReq.Header.Set("Origin", ts2.URL)
	regOptReq.AddCookie(sessCookie)
	regOptResp, err := http.DefaultClient.Do(regOptReq)
	if err != nil || regOptResp.StatusCode != http.StatusOK {
		t.Fatalf("register options failed: %v", err)
	}
	var regOpts struct {
		Challenge string `json:"challenge"`
	}
	_ = json.NewDecoder(regOptResp.Body).Decode(&regOpts)
	_ = regOptResp.Body.Close()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate p256: %v", err)
	}
	credID := []byte("locus-test-cred-01")
	attObj := buildTestAttestationObject(t, rpID, credID, &priv.PublicKey, 1)
	cdJSON, _ := json.Marshal(map[string]any{
		"type":      "webauthn.create",
		"challenge": regOpts.Challenge,
		"origin":    ts2.URL,
	})
	regVerifyBody, _ := json.Marshal(map[string]any{
		"id":    base64.RawURLEncoding.EncodeToString(credID),
		"label": "Test Key",
		"response": map[string]any{
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(cdJSON),
			"attestationObject": base64.RawURLEncoding.EncodeToString(attObj),
		},
	})
	regVerReq, _ := http.NewRequest(http.MethodPost, ts2.URL+"/api/web/passkey/register/verify", bytes.NewReader(regVerifyBody))
	regVerReq.Header.Set("Origin", ts2.URL)
	regVerReq.AddCookie(sessCookie)
	regVerResp, err := http.DefaultClient.Do(regVerReq)
	if err != nil || regVerResp.StatusCode != http.StatusOK {
		t.Fatalf("register verify failed: status=%d err=%v", regVerResp.StatusCode, err)
	}
	_ = regVerResp.Body.Close()

	// 4. Sign in with Passkey (no cookie, no pair_token).
	loginOptReq, _ := http.NewRequest(http.MethodPost, ts2.URL+"/api/web/passkey/login/options", nil)
	loginOptReq.Header.Set("Origin", ts2.URL)
	loginOptResp, err := http.DefaultClient.Do(loginOptReq)
	if err != nil || loginOptResp.StatusCode != http.StatusOK {
		t.Fatalf("login options failed: %v", err)
	}
	var loginOpts struct {
		Challenge string `json:"challenge"`
	}
	_ = json.NewDecoder(loginOptResp.Body).Decode(&loginOpts)
	_ = loginOptResp.Body.Close()

	signAssertion := func(challenge string, count uint32) []byte {
		rpHash := sha256.Sum256([]byte(rpID))
		var ad bytes.Buffer
		ad.Write(rpHash[:])
		ad.WriteByte(0x01)
		_ = binary.Write(&ad, binary.BigEndian, count)
		lcd, _ := json.Marshal(map[string]any{
			"type":      "webauthn.get",
			"challenge": challenge,
			"origin":    ts2.URL,
		})
		cdHash := sha256.Sum256(lcd)
		signed := append(append([]byte(nil), ad.Bytes()...), cdHash[:]...)
		digest := sha256.Sum256(signed)
		sig, err := ecdsa.SignASN1(rand.Reader, priv, digest[:])
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
		b, _ := json.Marshal(map[string]any{
			"id": base64.RawURLEncoding.EncodeToString(credID),
			"response": map[string]any{
				"clientDataJSON":    base64.RawURLEncoding.EncodeToString(lcd),
				"authenticatorData": base64.RawURLEncoding.EncodeToString(ad.Bytes()),
				"signature":         base64.RawURLEncoding.EncodeToString(sig),
			},
		})
		return b
	}

	// Valid assertion with signCount=2 succeeds and issues a session cookie.
	lvReq, _ := http.NewRequest(http.MethodPost, ts2.URL+"/api/web/passkey/login/verify", bytes.NewReader(signAssertion(loginOpts.Challenge, 2)))
	lvReq.Header.Set("Origin", ts2.URL)
	lvResp, err := http.DefaultClient.Do(lvReq)
	if err != nil || lvResp.StatusCode != http.StatusOK {
		t.Fatalf("passkey login verify failed: status=%d err=%v", lvResp.StatusCode, err)
	}
	if len(lvResp.Cookies()) == 0 {
		t.Fatal("expected persistent session cookie from passkey login")
	}
	_ = lvResp.Body.Close()

	// Replay / regression assertion with signCount=1 MUST fail with 401.
	loReq2, _ := http.NewRequest(http.MethodPost, ts2.URL+"/api/web/passkey/login/options", nil)
	loReq2.Header.Set("Origin", ts2.URL)
	loResp2, _ := http.DefaultClient.Do(loReq2)
	var lo2 struct {
		Challenge string `json:"challenge"`
	}
	_ = json.NewDecoder(loResp2.Body).Decode(&lo2)
	_ = loResp2.Body.Close()

	badReq, _ := http.NewRequest(http.MethodPost, ts2.URL+"/api/web/passkey/login/verify", bytes.NewReader(signAssertion(lo2.Challenge, 1)))
	badReq.Header.Set("Origin", ts2.URL)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil || badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on sign counter regression, got status=%d err=%v", badResp.StatusCode, err)
	}
	_ = badResp.Body.Close()
}
