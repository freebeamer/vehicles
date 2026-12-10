package federation

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Server-to-server calls are signed with RFC 9421 HTTP Message
// Signatures, algorithm ed25519, over a fixed set of components:
//
//	"@method" "@authority" "@path" "content-digest" "date" "freebeamer-server"
//
// with the parameters created, keyid, alg and nonce. Content-Digest is
// RFC 9530 sha-256 of the body (also for an empty body). The
// FreeBeamer-Server header names the signing server by its public URL, so
// the receiver knows whose pinned key to check against.

const (
	// ServerHeader names the server that signed a request.
	ServerHeader = "FreeBeamer-Server"
	// MaxSkew is how far created and Date may be from the receiver's clock.
	MaxSkew  = 5 * time.Minute
	sigLabel = "sig1"
)

var components = []string{"@method", "@authority", "@path", "content-digest", "date", "freebeamer-server"}

var (
	ErrUnsigned     = errors.New("federation: request is not signed")
	ErrBadSignature = errors.New("federation: signature does not verify")
	ErrStale        = errors.New("federation: signature is too old or from the future")
	ErrBadDigest    = errors.New("federation: content-digest does not match the body")
)

// Signer signs this server's outgoing calls.
type Signer struct {
	ServerURL string
	Key       ed25519.PrivateKey
	Now       func() time.Time
}

func (s *Signer) KeyID() string { return KeyID(s.Key.Public().(ed25519.PublicKey)) }

func (s *Signer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Sign adds Date, Content-Digest, FreeBeamer-Server, Signature-Input and
// Signature to req, whose body is body.
func (s *Signer) Sign(req *http.Request, body []byte) error {
	now := s.now().UTC()
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	req.Header.Set("Date", now.Format(http.TimeFormat))
	req.Header.Set("Content-Digest", ContentDigest(body))
	req.Header.Set(ServerHeader, s.ServerURL)
	params := fmt.Sprintf(`(%s);created=%d;keyid="%s";alg="ed25519";nonce="%s"`,
		quoteList(components), now.Unix(), s.KeyID(), base64.RawURLEncoding.EncodeToString(nonce))
	base, err := signatureBase(req.Method, authority(req), req.URL.EscapedPath(), req.Header, params)
	if err != nil {
		return err
	}
	sig := ed25519.Sign(s.Key, base)
	req.Header.Set("Signature-Input", sigLabel+"="+params)
	req.Header.Set("Signature", sigLabel+"=:"+base64.StdEncoding.EncodeToString(sig)+":")
	return nil
}

func authority(req *http.Request) string {
	if req.Host != "" {
		return strings.ToLower(req.Host)
	}
	return strings.ToLower(req.URL.Host)
}

// ContentDigest is the RFC 9530 Content-Digest header value for body.
func ContentDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
}

func quoteList(items []string) string {
	q := make([]string, len(items))
	for i, it := range items {
		q[i] = strconv.Quote(it)
	}
	return strings.Join(q, " ")
}

func signatureBase(method, authority, path string, h http.Header, params string) ([]byte, error) {
	var b bytes.Buffer
	for _, c := range components {
		var v string
		switch c {
		case "@method":
			v = strings.ToUpper(method)
		case "@authority":
			v = authority
		case "@path":
			v = path
			if v == "" {
				v = "/"
			}
		default:
			vals := h.Values(c)
			if len(vals) != 1 {
				return nil, fmt.Errorf("%w: needs exactly one %s header", ErrUnsigned, c)
			}
			v = strings.TrimSpace(vals[0])
		}
		if strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("%w: bad %s", ErrUnsigned, c)
		}
		fmt.Fprintf(&b, "%q: %s\n", c, v)
	}
	fmt.Fprintf(&b, "%q: %s", "@signature-params", params)
	return b.Bytes(), nil
}

// Signed is what a signed request claims, before its key is checked.
type Signed struct {
	ServerURL string
	KeyID     string
	Nonce     string
	Created   time.Time

	params string
	sig    []byte
}

// Parse reads a request's signature headers and checks their shape,
// clock skew and content digest. The caller then looks up the pinned key
// for ServerURL and calls Verify.
func Parse(r *http.Request, body []byte, now time.Time) (Signed, error) {
	input := r.Header.Get("Signature-Input")
	sigHeader := r.Header.Get("Signature")
	if input == "" || sigHeader == "" {
		return Signed{}, ErrUnsigned
	}
	params, ok := strings.CutPrefix(input, sigLabel+"=")
	if !ok {
		return Signed{}, fmt.Errorf("%w: expected one signature labelled %s", ErrUnsigned, sigLabel)
	}
	rawSig, ok := strings.CutPrefix(sigHeader, sigLabel+"=:")
	if !ok || !strings.HasSuffix(rawSig, ":") {
		return Signed{}, fmt.Errorf("%w: malformed Signature", ErrUnsigned)
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(rawSig, ":"))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return Signed{}, fmt.Errorf("%w: malformed Signature", ErrUnsigned)
	}
	want := "(" + quoteList(components) + ")"
	rest, ok := strings.CutPrefix(params, want)
	if !ok {
		return Signed{}, fmt.Errorf("%w: signature must cover %s", ErrUnsigned, want)
	}
	s := Signed{ServerURL: r.Header.Get(ServerHeader), params: params, sig: sig}
	var alg string
	var created int64 = -1
	for _, p := range strings.Split(strings.TrimPrefix(rest, ";"), ";") {
		k, v, ok := strings.Cut(p, "=")
		if !ok {
			return Signed{}, fmt.Errorf("%w: malformed Signature-Input", ErrUnsigned)
		}
		switch k {
		case "created":
			if created, err = strconv.ParseInt(v, 10, 64); err != nil {
				return Signed{}, fmt.Errorf("%w: malformed created", ErrUnsigned)
			}
		case "keyid", "alg", "nonce":
			uq, err := strconv.Unquote(v)
			if err != nil || uq == "" {
				return Signed{}, fmt.Errorf("%w: malformed %s", ErrUnsigned, k)
			}
			switch k {
			case "keyid":
				s.KeyID = uq
			case "alg":
				alg = uq
			case "nonce":
				s.Nonce = uq
			}
		default:
			return Signed{}, fmt.Errorf("%w: unexpected parameter %s", ErrUnsigned, k)
		}
	}
	if alg != "ed25519" || s.KeyID == "" || s.Nonce == "" || created < 0 || len(s.Nonce) > 64 || s.ServerURL == "" {
		return Signed{}, fmt.Errorf("%w: needs created, keyid, alg=ed25519, nonce and %s", ErrUnsigned, ServerHeader)
	}
	s.Created = time.Unix(created, 0)
	if d := now.Sub(s.Created); d > MaxSkew || d < -MaxSkew {
		return Signed{}, ErrStale
	}
	date, err := http.ParseTime(r.Header.Get("Date"))
	if err != nil {
		return Signed{}, fmt.Errorf("%w: missing or malformed Date", ErrUnsigned)
	}
	if d := now.Sub(date); d > MaxSkew || d < -MaxSkew {
		return Signed{}, ErrStale
	}
	if r.Header.Get("Content-Digest") != ContentDigest(body) {
		return Signed{}, ErrBadDigest
	}
	return s, nil
}

// Verify checks the signature with the signer's pinned key. authority
// and path are as the signer addressed this server (its public host, and
// any path prefix a reverse proxy strips, followed by the local path),
// not r.Host and r.URL, which a proxy may have rewritten.
func (s Signed) Verify(r *http.Request, authority, path string, key ed25519.PublicKey) error {
	base, err := signatureBase(r.Method, strings.ToLower(authority), path, r.Header, s.params)
	if err != nil {
		return err
	}
	if !ed25519.Verify(key, base, s.sig) {
		return ErrBadSignature
	}
	return nil
}
