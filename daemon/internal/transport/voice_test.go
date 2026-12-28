package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
)

func TestVoiceTranscribeEndpointAuthAndProxy(t *testing.T) {
	// Mock OpenAI/Groq/whisper.cpp /audio/transcriptions server.
	sttSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-stt-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"deploy locus to staging"}`))
	}))
	defer sttSrv.Close()

	t.Setenv("STT_BASE_URL", sttSrv.URL)
	t.Setenv("STT_API_KEY", "test-stt-key")

	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	vmID, _ := LoadOrCreateVMIdentity(filepath.Join(t.TempDir(), "vm_identity.json"))
	eng := runtime.NewEngine(st, &runtime.DemoLLMClient{}, runtime.NewRegistry(), nil, runtime.Config{})
	srv := NewWSServer(vmID, st, eng, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Unauthenticated transcribe MUST return 401.
	unauthReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/web/voice/transcribe", nil)
	unauthReq.Header.Set("Origin", ts.URL)
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil || unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %v err=%v", unauthResp, err)
	}
	_ = unauthResp.Body.Close()

	// 2. Pair browser to get HttpOnly session cookie.
	u, _ := url.Parse(ts.URL)
	qr, _ := CreatePairToken(ctx, st, vmID, "ws://"+u.Host+"/v1/ws")
	pb, _ := json.Marshal(map[string]any{"pair_token": qr.PairToken})
	pReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/web/pair", bytes.NewReader(pb))
	pReq.Header.Set("Origin", ts.URL)
	pResp, err := http.DefaultClient.Do(pReq)
	if err != nil || pResp.StatusCode != http.StatusOK {
		t.Fatalf("pair failed: %v", err)
	}
	cookie := pResp.Cookies()[0]
	_ = pResp.Body.Close()

	// 3. Authenticated transcribe forwards audio and returns text.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "clip.webm")
	_, _ = fw.Write([]byte("fake-audio-bytes"))
	_ = mw.Close()

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/web/voice/transcribe", &body)
	req.Header.Set("Origin", ts.URL)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.AddCookie(cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("transcribe failed: status=%v err=%v", resp, err)
	}
	var out struct {
		OK   bool   `json:"ok"`
		Text string `json:"text"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	_ = resp.Body.Close()
	if !out.OK || out.Text != "deploy locus to staging" {
		t.Fatalf("unexpected transcribe output: %+v", out)
	}
}
