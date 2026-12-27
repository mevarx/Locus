package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
)

func TestWebPairOriginEnforcementAndSessionRevocation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "web.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.EnsureDefaultBot(ctx, dir); err != nil {
		t.Fatal(err)
	}

	vmID, err := LoadOrCreateVMIdentity(filepath.Join(dir, "id.json"))
	if err != nil {
		t.Fatal(err)
	}
	eng := runtime.NewEngine(st, &runtime.DemoLLMClient{}, runtime.NewRegistry(), policy.DeterministicAutoReviewer{}, runtime.Config{Workers: 1})
	wsSrv := NewWSServer(vmID, st, eng, nil)

	ts := httptest.NewServer(wsSrv.Handler())
	defer ts.Close()

	// 1. Create a 120s single-use pair token.
	qr, err := CreatePairToken(ctx, st, vmID, "wss://example.local/v1/ws")
	if err != nil {
		t.Fatal(err)
	}
	qrBytes, _ := json.Marshal(qr)

	// 2. Pair browser using full QR JSON payload.
	pairReqBody, _ := json.Marshal(map[string]string{
		"pair_token":  string(qrBytes),
		"device_name": "Desktop Browser",
	})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/web/pair", bytes.NewReader(pairReqBody))
	req.Header.Set("Origin", ts.URL)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pair status = %d, want 200", resp.StatusCode)
	}
	cookies := resp.Cookies()
	if len(cookies) == 0 || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly session cookie, got %+v", cookies)
	}
	var pairRes struct {
		OK       bool   `json:"ok"`
		DeviceID string `json:"device_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&pairRes)
	if !pairRes.OK || pairRes.DeviceID == "" {
		t.Fatalf("unexpected pair response: %+v", pairRes)
	}

	// 3. Cross-origin WebSocket upgrade MUST be rejected with 403.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/web/ws"
	_, evilResp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Origin": []string{"https://evil.example"},
			"Cookie": []string{cookies[0].String()},
		},
	})
	if err == nil || evilResp == nil || evilResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-origin ws, err=%v resp=%+v", err, evilResp)
	}

	// 4. Same-origin WebSocket with valid session cookie connects and answers ping.
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Origin": []string{ts.URL},
			"Cookie": []string{cookies[0].String()},
		},
	})
	if err != nil {
		t.Fatalf("same-origin web ws dial failed: %v", err)
	}
	defer conn.CloseNow()
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"kind":"ping","payload":{}}`)); err != nil {
		t.Fatal(err)
	}
	_, msg, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(msg), `"kind":"pong"`) {
		t.Fatalf("expected pong envelope, got %s", string(msg))
	}

	// 5. Revoking the device kills the session immediately.
	if err := wsSrv.RevokeDevice(ctx, pairRes.DeviceID); err != nil {
		t.Fatal(err)
	}
	sessReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/web/session", nil)
	sessReq.AddCookie(cookies[0])
	sessResp, err := http.DefaultClient.Do(sessReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sessResp.Body.Close()
	var sessBody struct {
		Authenticated bool `json:"authenticated"`
	}
	_ = json.NewDecoder(sessResp.Body).Decode(&sessBody)
	if sessBody.Authenticated {
		t.Fatalf("expected revoked browser session to report authenticated=false")
	}
}
