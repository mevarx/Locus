package transport

import (
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"
)

const NoiseProtocolName = "Noise_IK_25519_ChaChaPoly_SHA256"

var (
	curveP = func() *big.Int {
		// p = 2^255 - 19
		p := new(big.Int).Lsh(big.NewInt(1), 255)
		return p.Sub(p, big.NewInt(19))
	}()
	oneBig = big.NewInt(1)
)

// VMIdentity holds the daemon's long-term Ed25519 identity keypair and derived X25519 static keypair.
type VMIdentity struct {
	Ed25519Pub  ed25519.PublicKey
	Ed25519Priv ed25519.PrivateKey
	X25519Pub   [32]byte
	X25519Priv  [32]byte
}

func (id *VMIdentity) PubkeyBase64() string {
	return base64.StdEncoding.EncodeToString(id.Ed25519Pub)
}

func LoadOrCreateVMIdentity(path string) (*VMIdentity, error) {
	if raw, err := os.ReadFile(path); err == nil {
		var saved struct {
			Pub  string `json:"ed25519_pubkey"`
			Priv string `json:"ed25519_privkey"`
		}
		if err := json.Unmarshal(raw, &saved); err != nil {
			return nil, fmt.Errorf("parse vm identity: %w", err)
		}
		privBytes, err := base64.StdEncoding.DecodeString(saved.Priv)
		if err != nil || len(privBytes) != ed25519.PrivateKeySize {
			return nil, errors.New("corrupt ed25519_privkey in vm_identity.json")
		}
		priv := ed25519.PrivateKey(privBytes)
		pub := priv.Public().(ed25519.PublicKey)
		return IdentityFromEd25519(priv, pub)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read vm identity: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("mkdir vm identity dir: %w", err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate vm ed25519 key: %w", err)
	}
	raw, _ := json.MarshalIndent(map[string]any{
		"ed25519_pubkey":  base64.StdEncoding.EncodeToString(pub),
		"ed25519_privkey": base64.StdEncoding.EncodeToString(priv),
		"created_at":      time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return nil, fmt.Errorf("write vm identity: %w", err)
	}
	return IdentityFromEd25519(priv, pub)
}

func IdentityFromEd25519(priv ed25519.PrivateKey, pub ed25519.PublicKey) (*VMIdentity, error) {
	xPriv := Ed25519SeedToX25519(priv.Seed())
	xPubBytes, err := curve25519.X25519(xPriv[:], curve25519.Basepoint)
	if err != nil {
		return nil, fmt.Errorf("derive x25519 pubkey: %w", err)
	}
	var xPub [32]byte
	copy(xPub[:], xPubBytes)
	return &VMIdentity{
		Ed25519Pub:  pub,
		Ed25519Priv: priv,
		X25519Pub:   xPub,
		X25519Priv:  xPriv,
	}, nil
}

// Ed25519SeedToX25519 converts a 32-byte Ed25519 seed to an X25519 scalar (RFC 8032 / RFC 7748).
func Ed25519SeedToX25519(seed []byte) [32]byte {
	h := sha512.Sum512(seed)
	h[0] &= 248
	h[31] &= 127
	h[31] |= 64
	var out [32]byte
	copy(out[:], h[:32])
	return out
}

// Ed25519PubToX25519 converts an Ed25519 public key to its Curve25519/X25519 Montgomery u-coordinate:
// u = (1 + y) * (1 - y)^(-1) mod (2^255 - 19).
func Ed25519PubToX25519(edPub []byte) ([32]byte, error) {
	var out [32]byte
	if len(edPub) != ed25519.PublicKeySize {
		return out, errors.New("invalid ed25519 public key length")
	}
	// Little-endian bytes -> big-endian for math/big; clear sign bit (MSB of byte 31).
	var be [32]byte
	for i := 0; i < 32; i++ {
		be[31-i] = edPub[i]
	}
	be[0] &= 0x7f
	y := new(big.Int).SetBytes(be[:])

	num := new(big.Int).Add(oneBig, y)
	num.Mod(num, curveP)
	den := new(big.Int).Sub(oneBig, y)
	den.Mod(den, curveP)
	denInv := new(big.Int).ModInverse(den, curveP)
	if denInv == nil {
		return out, errors.New("degenerate ed25519 public key (y == 1)")
	}
	u := new(big.Int).Mul(num, denInv)
	u.Mod(u, curveP)

	uBE := u.Bytes()
	// Convert big-endian uBE back into little-endian 32-byte array.
	for i := 0; i < len(uBE) && i < 32; i++ {
		out[i] = uBE[len(uBE)-1-i]
	}
	return out, nil
}

func generateX25519Keypair() (priv [32]byte, pub [32]byte, err error) {
	if _, err = rand.Read(priv[:]); err != nil {
		return priv, pub, err
	}
	priv[0] &= 248
	priv[31] &= 127
	priv[31] |= 64
	p, err := curve25519.X25519(priv[:], curve25519.Basepoint)
	if err != nil {
		return priv, pub, err
	}
	copy(pub[:], p)
	return priv, pub, nil
}

func x25519DH(priv, pub [32]byte) ([]byte, error) {
	return curve25519.X25519(priv[:], pub[:])
}

func hmacSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

func hkdf2(chainingKey, ikm []byte) (ck, k [32]byte) {
	temp := hmacSHA256(chainingKey, ikm)
	out1 := hmacSHA256(temp, []byte{0x01})
	buf := make([]byte, len(out1)+1)
	copy(buf, out1)
	buf[len(out1)] = 0x02
	out2 := hmacSHA256(temp, buf)
	copy(ck[:], out1)
	copy(k[:], out2)
	return ck, k
}

// CipherState manages sequential ChaCha20-Poly1305 AEAD encryption/decryption with 64-bit LE nonces.
type CipherState struct {
	mu     sync.Mutex
	aead   cipher.AEAD
	hasKey bool
	nonce  uint64
}

func newCipherState(key [32]byte) (*CipherState, error) {
	aead, err := chacha20poly1305.New(key[:])
	if err != nil {
		return nil, err
	}
	return &CipherState{aead: aead, hasKey: true}, nil
}

func noiseNonce(n uint64) []byte {
	var nonce [12]byte
	binary.LittleEndian.PutUint64(nonce[4:], n)
	return nonce[:]
}

func (c *CipherState) Encrypt(ad, plaintext []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasKey {
		return append([]byte(nil), plaintext...), nil
	}
	if c.nonce == ^uint64(0) {
		return nil, errors.New("noise: nonce exhausted")
	}
	ct := c.aead.Seal(nil, noiseNonce(c.nonce), plaintext, ad)
	c.nonce++
	return ct, nil
}

func (c *CipherState) Decrypt(ad, ciphertext []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasKey {
		return append([]byte(nil), ciphertext...), nil
	}
	if c.nonce == ^uint64(0) {
		return nil, errors.New("noise: nonce exhausted")
	}
	pt, err := c.aead.Open(nil, noiseNonce(c.nonce), ciphertext, ad)
	if err != nil {
		return nil, fmt.Errorf("noise: decrypt failed: %w", err)
	}
	c.nonce++
	return pt, nil
}

type symmetricState struct {
	ck     [32]byte
	h      [32]byte
	cipher CipherState
}

func newSymmetricState(protocolName string) *symmetricState {
	var h [32]byte
	if len(protocolName) <= 32 {
		copy(h[:], protocolName)
	} else {
		h = sha256.Sum256([]byte(protocolName))
	}
	return &symmetricState{ck: h, h: h}
}

func (ss *symmetricState) mixHash(data []byte) {
	hasher := sha256.New()
	hasher.Write(ss.h[:])
	hasher.Write(data)
	copy(ss.h[:], hasher.Sum(nil))
}

func (ss *symmetricState) mixKey(ikm []byte) error {
	ck, k := hkdf2(ss.ck[:], ikm)
	ss.ck = ck
	aead, err := chacha20poly1305.New(k[:])
	if err != nil {
		return err
	}
	ss.cipher = CipherState{aead: aead, hasKey: true, nonce: 0}
	return nil
}

func (ss *symmetricState) encryptAndHash(plaintext []byte) ([]byte, error) {
	ct, err := ss.cipher.Encrypt(ss.h[:], plaintext)
	if err != nil {
		return nil, err
	}
	ss.mixHash(ct)
	return ct, nil
}

func (ss *symmetricState) decryptAndHash(ciphertext []byte) ([]byte, error) {
	pt, err := ss.cipher.Decrypt(ss.h[:], ciphertext)
	if err != nil {
		return nil, err
	}
	ss.mixHash(ciphertext)
	return pt, nil
}

func (ss *symmetricState) split() (c1, c2 *CipherState, err error) {
	k1, k2 := hkdf2(ss.ck[:], nil)
	c1, err = newCipherState(k1)
	if err != nil {
		return nil, nil, err
	}
	c2, err = newCipherState(k2)
	if err != nil {
		return nil, nil, err
	}
	return c1, c2, nil
}

// NoiseSession holds the bidirectional transport CipherStates produced by Noise_IK.
type NoiseSession struct {
	send *CipherState
	recv *CipherState
}

func (ns *NoiseSession) EncryptFrame(plaintext []byte) ([]byte, error) {
	return ns.send.Encrypt(nil, plaintext)
}

func (ns *NoiseSession) DecryptFrame(ciphertext []byte) ([]byte, error) {
	return ns.recv.Decrypt(nil, ciphertext)
}

// NoiseInitiator executes the client side of Noise_IK_25519_ChaChaPoly_SHA256.
type NoiseInitiator struct {
	ss     *symmetricState
	sPriv  [32]byte
	sPub   [32]byte
	ePriv  [32]byte
	rsPub  [32]byte
}

func NewNoiseInitiator(clientPriv, clientPub, serverPub [32]byte) *NoiseInitiator {
	ss := newSymmetricState(NoiseProtocolName)
	ss.mixHash(nil)
	ss.mixHash(serverPub[:])
	return &NoiseInitiator{
		ss:    ss,
		sPriv: clientPriv,
		sPub:  clientPub,
		rsPub: serverPub,
	}
}

// WriteMessage1 builds `-> e, es, s, ss` plus encrypted payload.
func (ni *NoiseInitiator) WriteMessage1(payload []byte) ([]byte, error) {
	ePriv, ePub, err := generateX25519Keypair()
	if err != nil {
		return nil, err
	}
	ni.ePriv = ePriv
	ni.ss.mixHash(ePub[:])

	es, err := x25519DH(ePriv, ni.rsPub)
	if err != nil {
		return nil, err
	}
	if err := ni.ss.mixKey(es); err != nil {
		return nil, err
	}

	encS, err := ni.ss.encryptAndHash(ni.sPub[:])
	if err != nil {
		return nil, err
	}

	ssVal, err := x25519DH(ni.sPriv, ni.rsPub)
	if err != nil {
		return nil, err
	}
	if err := ni.ss.mixKey(ssVal); err != nil {
		return nil, err
	}

	encPayload, err := ni.ss.encryptAndHash(payload)
	if err != nil {
		return nil, err
	}

	out := make([]byte, 0, 32+len(encS)+len(encPayload))
	out = append(out, ePub[:]...)
	out = append(out, encS...)
	out = append(out, encPayload...)
	return out, nil
}

// ReadMessage2 processes `<- e, ee, se` and returns the decrypted server payload and transport session.
func (ni *NoiseInitiator) ReadMessage2(msg []byte) ([]byte, *NoiseSession, error) {
	if len(msg) < 32+16 {
		return nil, nil, errors.New("noise: message 2 too short")
	}
	var rePub [32]byte
	copy(rePub[:], msg[:32])
	ni.ss.mixHash(rePub[:])

	ee, err := x25519DH(ni.ePriv, rePub)
	if err != nil {
		return nil, nil, err
	}
	if err := ni.ss.mixKey(ee); err != nil {
		return nil, nil, err
	}

	se, err := x25519DH(ni.sPriv, rePub)
	if err != nil {
		return nil, nil, err
	}
	if err := ni.ss.mixKey(se); err != nil {
		return nil, nil, err
	}

	payload, err := ni.ss.decryptAndHash(msg[32:])
	if err != nil {
		return nil, nil, err
	}

	send, recv, err := ni.ss.split()
	if err != nil {
		return nil, nil, err
	}
	return payload, &NoiseSession{send: send, recv: recv}, nil
}

// NoiseResponder executes the server side of Noise_IK_25519_ChaChaPoly_SHA256.
type NoiseResponder struct {
	ss    *symmetricState
	sPriv [32]byte
	rePub [32]byte
	rsPub [32]byte // initiator static key recovered from msg1
}

func NewNoiseResponder(serverPriv, serverPub [32]byte) *NoiseResponder {
	ss := newSymmetricState(NoiseProtocolName)
	ss.mixHash(nil)
	ss.mixHash(serverPub[:])
	return &NoiseResponder{
		ss:    ss,
		sPriv: serverPriv,
	}
}

// ReadMessage1 processes `-> e, es, s, ss` and returns initiator payload and static X25519 pubkey.
func (nr *NoiseResponder) ReadMessage1(msg []byte) ([]byte, [32]byte, error) {
	var zero [32]byte
	if len(msg) < 32+48+16 {
		return nil, zero, errors.New("noise: message 1 too short")
	}
	copy(nr.rePub[:], msg[:32])
	nr.ss.mixHash(nr.rePub[:])

	es, err := x25519DH(nr.sPriv, nr.rePub)
	if err != nil {
		return nil, zero, err
	}
	if err := nr.ss.mixKey(es); err != nil {
		return nil, zero, err
	}

	clientSPubBytes, err := nr.ss.decryptAndHash(msg[32:80])
	if err != nil || len(clientSPubBytes) != 32 {
		return nil, zero, errors.New("noise: failed to decrypt initiator static key")
	}
	copy(nr.rsPub[:], clientSPubBytes)

	ssVal, err := x25519DH(nr.sPriv, nr.rsPub)
	if err != nil {
		return nil, zero, err
	}
	if err := nr.ss.mixKey(ssVal); err != nil {
		return nil, zero, err
	}

	payload, err := nr.ss.decryptAndHash(msg[80:])
	if err != nil {
		return nil, zero, err
	}
	return payload, nr.rsPub, nil
}

// WriteMessage2 builds `<- e, ee, se` and returns the wire bytes and transport session.
func (nr *NoiseResponder) WriteMessage2(payload []byte) ([]byte, *NoiseSession, error) {
	ePriv, ePub, err := generateX25519Keypair()
	if err != nil {
		return nil, nil, err
	}
	nr.ss.mixHash(ePub[:])

	ee, err := x25519DH(ePriv, nr.rePub)
	if err != nil {
		return nil, nil, err
	}
	if err := nr.ss.mixKey(ee); err != nil {
		return nil, nil, err
	}

	se, err := x25519DH(ePriv, nr.rsPub)
	if err != nil {
		return nil, nil, err
	}
	if err := nr.ss.mixKey(se); err != nil {
		return nil, nil, err
	}

	encPayload, err := nr.ss.encryptAndHash(payload)
	if err != nil {
		return nil, nil, err
	}

	c1, c2, err := nr.ss.split()
	if err != nil {
		return nil, nil, err
	}
	out := make([]byte, 0, 32+len(encPayload))
	out = append(out, ePub[:]...)
	out = append(out, encPayload...)
	// Responder sends with c2 and receives with c1.
	return out, &NoiseSession{send: c2, recv: c1}, nil
}
