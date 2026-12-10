package federation

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// ErrUnreachable wraps failures to connect to a peer.
var ErrUnreachable = errors.New("federation: could not reach the server")

var ErrPeerURL = errors.New("federation: peer URL must be an https URL of a garage server, like https://shop.example.com")

// AllowList names hosts (host or host:port, as in the URL) that may be
// plain http and may resolve to loopback or private addresses: for tests
// and for garages on one private network. Empty in normal deployments.
type AllowList []string

func (a AllowList) allows(hostport string) bool {
	hostport = strings.ToLower(hostport)
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	for _, x := range a {
		x = strings.ToLower(strings.TrimSpace(x))
		if x != "" && (x == hostport || x == host) {
			return true
		}
	}
	return false
}

// CanonicalURL is how a peer server is named and stored: scheme and host
// in lower case, no trailing slash, path kept (a server may live under
// one), nothing else.
func (a AllowList) CanonicalURL(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", ErrPeerURL
	}
	u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && a.allows(u.Host):
	default:
		return "", ErrPeerURL
	}
	return u.String(), nil
}

// publicAddr reports whether ip is a public unicast address.
func publicAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

// NewClient returns the HTTP client for calls to peers. It checks the
// address it actually connects to, so a name that resolves (or is
// re-resolved) to an internal address is refused, unless the host is on
// the allow list. Redirects are not followed.
func NewClient(allow AllowList, timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := &net.Dialer{Timeout: 10 * time.Second}
		if !allow.allows(addr) { // addr is the URL's host:port, before resolution
			d.Control = func(_, address string, _ syscall.RawConn) error {
				ap, err := netip.ParseAddrPort(address)
				if err != nil || !publicAddr(ap.Addr()) {
					return fmt.Errorf("federation: refusing to connect to non-public address %s", address)
				}
				return nil
			}
		}
		return d.DialContext(ctx, network, addr)
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Identity is a server's /.well-known/freebeamer federation identity.
type Identity struct {
	ServerURL     string `json:"server_url"`
	GarageName    string `json:"garage_name"`
	FederationAPI string `json:"federation_api"`
	Transfers     string `json:"transfers"` // accepting | disabled
	Keys          []struct {
		ID        string `json:"id"`
		PublicKey string `json:"ed25519_public_key"`
	} `json:"keys"`
	// Endorsements of each new key by the one before, for rotations.
	Endorsements []Endorsement `json:"endorsements,omitempty"`
}

// Key returns the published key with that ID.
func (id Identity) Key(keyID string) (ed25519.PublicKey, bool) {
	for _, k := range id.Keys {
		raw, err := base64.StdEncoding.DecodeString(k.PublicKey)
		if err == nil && len(raw) == ed25519.PublicKeySize && k.ID == keyID && KeyID(raw) == keyID {
			return ed25519.PublicKey(raw), true
		}
	}
	return nil, false
}

// FirstKey returns the first well-formed published key.
func (id Identity) FirstKey() (string, ed25519.PublicKey, bool) {
	for _, k := range id.Keys {
		if pub, ok := id.Key(k.ID); ok {
			return k.ID, pub, true
		}
	}
	return "", nil, false
}

var ErrNotFederated = errors.New("federation: that server doesn't take part in vehicle history transfers")

// FetchIdentity reads serverURL's /.well-known/freebeamer. The document
// must name serverURL itself and publish a key and a federation API
// that is also an acceptable peer URL.
func FetchIdentity(ctx context.Context, client *http.Client, allow AllowList, serverURL string) (Identity, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, serverURL+"/.well-known/freebeamer", nil)
	if err != nil {
		return Identity{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return Identity{}, fmt.Errorf("%w %s: %w", ErrUnreachable, serverURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Identity{}, fmt.Errorf("%w (status %d)", ErrNotFederated, resp.StatusCode)
	}
	var id Identity
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&id); err != nil {
		return Identity{}, fmt.Errorf("%w: unreadable discovery document", ErrNotFederated)
	}
	if id.ServerURL == "" || id.FederationAPI == "" {
		return Identity{}, ErrNotFederated
	}
	if self, err := allow.CanonicalURL(id.ServerURL); err != nil || self != serverURL {
		return Identity{}, fmt.Errorf("%w: it names itself %q", ErrNotFederated, id.ServerURL)
	}
	if id.FederationAPI, err = allow.CanonicalURL(id.FederationAPI); err != nil {
		return Identity{}, fmt.Errorf("%w: bad federation_api", ErrNotFederated)
	}
	if _, _, ok := id.FirstKey(); !ok {
		return Identity{}, fmt.Errorf("%w: it publishes no server key", ErrNotFederated)
	}
	if len(id.Endorsements) > 64 {
		return Identity{}, fmt.Errorf("%w: too many key endorsements", ErrNotFederated)
	}
	if len(id.GarageName) > 200 {
		id.GarageName = id.GarageName[:200]
	}
	return id, nil
}
