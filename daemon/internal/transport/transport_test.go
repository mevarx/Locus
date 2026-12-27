package transport

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mevarx/locus/daemon/internal/store"
)

func TestEd25519ToX25519ConversionMatchesSeedDerivation(t *testing.T) {
	// Deterministic seed vector for cross-implementation Noise_IK Ed25519->X25519 checks.
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)

	id, err := IdentityFromEd25519(priv, pub)
	if err != nil {
		t.Fatalf("IdentityFromEd25519: %v", err)
	}
	converted, err := Ed25519PubToX25519(pub)
	if err != nil {
		t.Fatalf("Ed25519PubToX25519: %v", err)
	}
	if converted != id.X25519Pub {
		t.Fatalf("conversion mismatch: got %s want %s", hex.EncodeToString(converted[:]), hex.EncodeToString(id.X25519Pub[:]))
	}
	t.Logf("VECTOR ed_pub=%s x_pub=%s x_priv=%s", hex.EncodeToString(pub), hex.EncodeToString(converted[:]), hex.EncodeToString(id.X25519Priv[:]))
}

func TestNoiseIKHandshakeAndTamperRejection(t *testing.T) {
	srvPub, srvPriv, _ := ed25519.GenerateKey(rand.Reader)
	srvID, _ := IdentityFromEd25519(srvPriv, srvPub)
	cliPub, cliPriv, _ := ed25519.GenerateKey(rand.Reader)
	cliID, _ := IdentityFromEd25519(cliPriv, cliPub)

	ni := NewNoiseInitiator(cliID.X25519Priv, cliID.X25519Pub, srvID.X25519Pub)
	msg1, err := ni.WriteMessage1([]byte(`{"hello":"server"}`))
	if err != nil {
		t.Fatalf("WriteMessage1: %v", err)
	}

	nr := NewNoiseResponder(srvID.X25519Priv, srvID.X25519Pub)
	pt1, recoveredPub, err := nr.ReadMessage1(msg1)
	if err != nil {
		t.Fatalf("ReadMessage1: %v", err)
	}
	if string(pt1) != `{"hello":"server"}` || recoveredPub != cliID.X25519Pub {
		t.Fatalf("unexpected msg1 decrypt: %q", string(pt1))
	}

	msg2, srvSess, err := nr.WriteMessage2([]byte(`{"hello":"client"}`))
	if err != nil {
		t.Fatalf("WriteMessage2: %v", err)
	}
	pt2, cliSess, err := ni.ReadMessage2(msg2)
	if err != nil {
		t.Fatalf("ReadMessage2: %v", err)
	}
	if string(pt2) != `{"hello":"client"}` {
		t.Fatalf("unexpected msg2 decrypt: %q", string(pt2))
	}

	// Bidirectional encrypted transport frames.
	ct, err := cliSess.EncryptFrame([]byte("secret-payload"))
	if err != nil {
		t.Fatalf("EncryptFrame: %v", err)
	}
	got, err := srvSess.DecryptFrame(ct)
	if err != nil || !bytes.Equal(got, []byte("secret-payload")) {
		t.Fatalf("DecryptFrame mismatch: %q err=%v", string(got), err)
	}

	// Tampered ciphertext MUST fail authentication.
	tampered := append([]byte(nil), ct...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := srvSess.DecryptFrame(tampered); err == nil {
		t.Fatalf("expected decryption error on tampered ciphertext")
	}

	// Replay of msg1 with wrong responder key MUST fail.
	wrongPub, wrongPriv, _ := ed25519.GenerateKey(rand.Reader)
	wrongID, _ := IdentityFromEd25519(wrongPriv, wrongPub)
	badResp := NewNoiseResponder(wrongID.X25519Priv, wrongID.X25519Pub)
	if _, _, err := badResp.ReadMessage1(msg1); err == nil {
		t.Fatalf("expected handshake failure with wrong server static key")
	}
}

func TestUnifiedPushNotifierZeroPayload(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wakeCount atomic.Int32
	var lastBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		lastBody.Store(string(b))
		wakeCount.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	n := NewNotifier(st, srv.URL, nil)
	n.Start(ctx)
	defer n.Stop()

	_, _ = st.AppendEvent(ctx, "approval.request", "thr-1", map[string]any{
		"tool_name": "gmail.send",
		"secret":    "TOP_SECRET_DO_NOT_PUSH",
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && wakeCount.Load() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if wakeCount.Load() != 1 {
		t.Fatalf("expected 1 wake webhook, got %d", wakeCount.Load())
	}
	body, _ := lastBody.Load().(string)
	if strings.Contains(body, "TOP_SECRET_DO_NOT_PUSH") || strings.Contains(body, "gmail.send") {
		t.Fatalf("zero-payload webhook violated: %q", body)
	}
}
