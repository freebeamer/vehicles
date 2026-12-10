package federation

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func newSigner(t *testing.T, now time.Time) *Signer {
	t.Helper()
	pemKey, _, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key, err := ParseKey(pemKey)
	if err != nil {
		t.Fatal(err)
	}
	return &Signer{ServerURL: "https://b.example", Key: key, Now: func() time.Time { return now }}
}

func signedRequest(t *testing.T, s *Signer, method, url string, body []byte) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, url, bytes.NewReader(body))
	req.Host = ""
	if err := s.Sign(req, body); err != nil {
		t.Fatal(err)
	}
	return req
}

func TestSignAndVerify(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := newSigner(t, now)
	pub := s.Key.Public().(ed25519.PublicKey)
	body := []byte(`{"vin":"WBAFR7C5XDC123456"}`)
	req := signedRequest(t, s, http.MethodPost, "https://a.example/federation/v1/transfer-requests", body)

	signed, err := Parse(req, body, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if signed.ServerURL != "https://b.example" || signed.KeyID != KeyID(pub) || signed.Nonce == "" {
		t.Fatalf("parsed %+v", signed)
	}
	if err := signed.Verify(req, "a.example", req.URL.EscapedPath(), pub); err != nil {
		t.Fatal(err)
	}

	// Sent to another server: the authority differs.
	if err := signed.Verify(req, "c.example", req.URL.EscapedPath(), pub); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("other authority: %v", err)
	}
	// Another key.
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	if err := signed.Verify(req, "a.example", req.URL.EscapedPath(), other); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("other key: %v", err)
	}
	// Tampered body.
	if _, err := Parse(req, []byte(`{"vin":"WBAFR7C5XDC999999"}`), now); !errors.Is(err, ErrBadDigest) {
		t.Fatalf("tampered body: %v", err)
	}
	// Too old, and from the future.
	for _, at := range []time.Time{now.Add(6 * time.Minute), now.Add(-6 * time.Minute)} {
		if _, err := Parse(req, body, at); !errors.Is(err, ErrStale) {
			t.Fatalf("skew %v: %v", at.Sub(now), err)
		}
	}
	// Behind a proxy that strips a prefix the signer addressed.
	prefixed := signedRequest(t, s, http.MethodPost, "https://a.example/vehicles/federation/v1/transfer-requests", body)
	prefixed.URL.Path = "/federation/v1/transfer-requests"
	if got, err := Parse(prefixed, body, now); err != nil || got.Verify(prefixed, "a.example", "/vehicles"+prefixed.URL.EscapedPath(), pub) != nil {
		t.Fatalf("prefixed path: %v", err)
	}
	// A different path or method, and a swapped server header.
	for name, mutate := range map[string]func(*http.Request){
		"path":   func(r *http.Request) { r.URL.Path = "/federation/v1/bundles/x/manifest" },
		"method": func(r *http.Request) { r.Method = http.MethodPut },
		"server": func(r *http.Request) { r.Header.Set(ServerHeader, "https://evil.example") },
	} {
		r := req.Clone(context.Background())
		mutate(r)
		got, err := Parse(r, body, now)
		if err == nil {
			err = got.Verify(r, "a.example", r.URL.EscapedPath(), pub)
		}
		if !errors.Is(err, ErrBadSignature) {
			t.Fatalf("%s changed: %v", name, err)
		}
	}
	// Unsigned, and a signature over fewer components.
	plain := httptest.NewRequest(http.MethodPost, "https://a.example/x", nil)
	if _, err := Parse(plain, nil, now); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("unsigned: %v", err)
	}
	r := req.Clone(context.Background())
	r.Header.Set("Signature-Input", strings.Replace(r.Header.Get("Signature-Input"), ` "date"`, "", 1))
	if _, err := Parse(r, body, now); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("fewer components: %v", err)
	}
}

func TestEmptyBodyGET(t *testing.T) {
	now := time.Now()
	s := newSigner(t, now)
	req := signedRequest(t, s, http.MethodGet, "https://a.example/federation/v1/bundles/1/manifest", nil)
	signed, err := Parse(req, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := signed.Verify(req, "a.example", req.URL.EscapedPath(), s.Key.Public().(ed25519.PublicKey)); err != nil {
		t.Fatal(err)
	}
}

func TestManifestSignature(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	pub := key.Public().(ed25519.PublicKey)
	manifest := []byte(`{"format":"freebeamer-vehicle-history","version":1}`)
	header := ManifestHeader(KeyID(pub), ManifestSignature(key, manifest))
	if err := VerifyManifest(header, KeyID(pub), pub, manifest); err != nil {
		t.Fatal(err)
	}
	if err := VerifyManifest(header, KeyID(pub), pub, append(manifest, ' ')); !errors.Is(err, ErrManifestSignature) {
		t.Fatalf("changed manifest: %v", err)
	}
	if err := VerifyManifest(header, "0000000000000000", pub, manifest); !errors.Is(err, ErrManifestSignature) {
		t.Fatalf("other key id: %v", err)
	}
}

func TestCanonicalURL(t *testing.T) {
	allow := AllowList{"127.0.0.1:8080"}
	for in, want := range map[string]string{
		"https://Shop.Example.com/":   "https://shop.example.com",
		"https://shop.example.com/fb": "https://shop.example.com/fb",
		"http://127.0.0.1:8080":       "http://127.0.0.1:8080",
	} {
		if got, err := allow.CanonicalURL(in); err != nil || got != want {
			t.Fatalf("%q: %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "shop.example.com", "http://shop.example.com", "ftp://x", "https://u:p@x", "https://x?a=1", "https://x#f", "http://127.0.0.1:9090"} {
		if _, err := allow.CanonicalURL(bad); !errors.Is(err, ErrPeerURL) {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2001:4860:4860::8888": true,
		"127.0.0.1": false, "10.1.2.3": false, "192.168.1.1": false, "172.16.0.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "::1": false, "fe80::1": false,
		"fc00::1": false, "0.0.0.0": false, "::ffff:127.0.0.1": false, "224.0.0.1": false,
	} {
		if got := publicAddr(netip.MustParseAddr(addr)); got != want {
			t.Fatalf("%s: %v", addr, got)
		}
	}
}

func TestClientRefusesInternalAddresses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	if _, err := NewClient(nil, 5*time.Second).Get(srv.URL); err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Fatalf("loopback reached: %v", err)
	}
	resp, err := NewClient(AllowList{host}, 5*time.Second).Get(srv.URL)
	if err != nil {
		t.Fatalf("allow-listed host refused: %v", err)
	}
	resp.Body.Close()
}

func TestFetchIdentity(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	pub := key.Public().(ed25519.PublicKey)
	var self string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"freebeamer": 1, "server_url": self, "garage_name": "Sofia Tuning",
			"federation_api": self + "/api", "transfers": "accepting",
			"keys": []map[string]string{{"id": KeyID(pub), "ed25519_public_key": base64.StdEncoding.EncodeToString(pub)}},
		})
	}))
	defer srv.Close()
	allow := AllowList{strings.TrimPrefix(srv.URL, "http://")}
	client := NewClient(allow, 5*time.Second)

	self = srv.URL
	id, err := FetchIdentity(context.Background(), client, allow, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if kid, got, ok := id.FirstKey(); !ok || kid != KeyID(pub) || !got.Equal(pub) || id.GarageName != "Sofia Tuning" {
		t.Fatalf("identity %+v", id)
	}
	// A document naming another server is refused.
	self = "https://elsewhere.example"
	if _, err := FetchIdentity(context.Background(), client, allow, srv.URL); !errors.Is(err, ErrNotFederated) {
		t.Fatalf("other server_url: %v", err)
	}
}

func TestKeyIDVector(t *testing.T) {
	// Shared test vector with the garage service's KeyID.
	if got := KeyID(make(ed25519.PublicKey, 32)); got != "66687aadf862bd77" {
		t.Fatalf("KeyID: %s", got)
	}
}

func TestRotationChain(t *testing.T) {
	_, k1, _ := ed25519.GenerateKey(rand.Reader)
	_, k2, _ := ed25519.GenerateKey(rand.Reader)
	_, k3, _ := ed25519.GenerateKey(rand.Reader)
	_, stranger, _ := ed25519.GenerateKey(rand.Reader)
	pub := func(k ed25519.PrivateKey) ed25519.PublicKey { return k.Public().(ed25519.PublicKey) }
	id1, id3 := KeyID(pub(k1)), KeyID(pub(k3))

	// Two rotations, published out of order; the chain is followed.
	id := Identity{Endorsements: []Endorsement{Endorse(k2, pub(k3)), Endorse(k1, pub(k2))}}
	if got, ok := id.Rotated(id1, pub(k1), id3); !ok || !got.Equal(pub(k3)) {
		t.Fatal("chain k1 -> k2 -> k3 not followed")
	}
	// The compact form survives a round trip.
	e, err := ParseEndorsement(Endorse(k1, pub(k2)).String())
	if err != nil || e != Endorse(k1, pub(k2)) {
		t.Fatalf("round trip: %v", err)
	}
	// An endorsement by a key that isn't pinned doesn't count …
	forged := Identity{Endorsements: []Endorsement{Endorse(stranger, pub(k3))}}
	if _, ok := forged.Rotated(id1, pub(k1), id3); ok {
		t.Fatal("followed an endorsement by an unknown key")
	}
	// … nor one claiming to be by the pinned key but signed by another.
	bad := Endorse(stranger, pub(k3))
	bad.By = id1
	if _, ok := (Identity{Endorsements: []Endorsement{bad}}).Rotated(id1, pub(k1), id3); ok {
		t.Fatal("followed a forged endorsement")
	}
	// Nor one whose key was swapped after signing.
	swapped := Endorse(k1, pub(k2))
	swapped.PublicKey, swapped.KeyID = base64.StdEncoding.EncodeToString(pub(stranger)), KeyID(pub(stranger))
	if _, ok := (Identity{Endorsements: []Endorsement{swapped}}).Rotated(id1, pub(k1), KeyID(pub(stranger))); ok {
		t.Fatal("followed an endorsement with a swapped key")
	}
	// Staying on the pinned key isn't a rotation.
	if _, ok := id.Rotated(id1, pub(k1), id1); ok {
		t.Fatal("no-op reported as a rotation")
	}
}
