package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func newKey(t *testing.T) (ed25519.PrivateKey, tls.Certificate, string) {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c, err := selfCert(k)
	if err != nil {
		t.Fatal(err)
	}
	return k, c, pubString(k.Public().(ed25519.PublicKey))
}

// escaped returns the certificate as nginx's $ssl_client_escaped_cert does.
func escaped(c tls.Certificate) string {
	return url.QueryEscape(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]})))
}

func writePeers(t *testing.T, body string) *peers {
	t.Helper()
	p := &peers{path: filepath.Join(t.TempDir(), "peers")}
	if err := os.WriteFile(p.path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	p.reload()
	return p
}

func TestPeersFile(t *testing.T) {
	_, _, a := newKey(t)
	_, _, b := newKey(t)
	p := writePeers(t, "# serial 1\n"+
		"192.0.2.1 "+a+"\n"+
		"192.0.2.2 "+b+" rqrelay.example.org  # comment\n"+
		"#192.0.2.3 "+b+"\n"+ // commented out
		"192.0.2.4\n"+ // no key
		"not-an-ip "+a+"\n"+
		"192.0.2.5 short-key\n"+
		"192.0.2.6 "+a+" sni extra\n")
	if g := p.get("192.0.2.1"); g.key != a || g.sni != "rqrelay" {
		t.Errorf("192.0.2.1: got %+v", g)
	}
	if g := p.get("192.0.2.2"); g.key != b || g.sni != "rqrelay.example.org" {
		t.Errorf("192.0.2.2: got %+v", g)
	}
	for _, ip := range []string{"192.0.2.3", "192.0.2.4", "192.0.2.5", "192.0.2.6", "198.51.100.1"} {
		if g := p.get(ip); g.key != "" {
			t.Errorf("%s: should not be a peer, got %+v", ip, g)
		}
	}
}

func TestPinned(t *testing.T) {
	_, ca, a := newKey(t)
	_, cb, _ := newKey(t)
	if err := pinned(a)(ca.Certificate, nil); err != nil {
		t.Errorf("own key refused: %v", err)
	}
	if err := pinned(a)(cb.Certificate, nil); err == nil {
		t.Error("another node's key accepted")
	}
	if err := pinned("")(ca.Certificate, nil); err == nil {
		t.Error("accepted a host that is not in peers")
	}
	if err := pinned(a)(nil, nil); err == nil {
		t.Error("accepted a peer without a certificate")
	}
}

func TestCertKey(t *testing.T) {
	_, c, a := newKey(t)
	if got, err := certKey(escaped(c)); err != nil || got != a {
		t.Errorf("certKey = %q, %v; want %q", got, err, a)
	}
	if _, err := certKey(""); err == nil {
		t.Error("empty header accepted")
	}
	if _, err := certKey(url.QueryEscape("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n")); err == nil {
		t.Error("broken certificate accepted")
	}
	// An RSA/ECDSA certificate is not a node key.
	ec := httptest.NewUnstartedServer(nil)
	ec.StartTLS()
	defer ec.Close()
	der := ec.Certificate().Raw
	if _, err := x509.ParseCertificate(der); err != nil {
		t.Fatal(err)
	}
	if _, err := certKey(url.QueryEscape(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))); err == nil {
		t.Error("non-Ed25519 certificate accepted")
	}
}

// TestInbound checks what nginx hands over: only the key listed for the source
// address gets past the check (and then fails to reach the helper: 503).
func TestInbound(t *testing.T) {
	_, ca, a := newKey(t)
	_, cb, b := newKey(t)
	_, cx, _ := newKey(t)
	r := &relay{
		peers:  writePeers(t, "192.0.2.1 "+a+"\n192.0.2.2 "+b+"\n"),
		helper: filepath.Join(t.TempDir(), "no-helper.sock"),
	}
	cases := []struct {
		name, addr, cert, path, upgrade string
		want                            int
	}{
		{"own certificate", "192.0.2.1", escaped(ca), "/rqrelay/t1", "rqrelay", 503},
		{"another node's certificate", "192.0.2.1", escaped(cb), "/rqrelay/t1", "rqrelay", 403},
		{"key not in peers", "192.0.2.1", escaped(cx), "/rqrelay/t1", "rqrelay", 403},
		{"no certificate", "192.0.2.1", "", "/rqrelay/t1", "rqrelay", 403},
		{"address not in peers", "198.51.100.1", escaped(ca), "/rqrelay/t1", "rqrelay", 403},
		{"bad cluster name", "192.0.2.1", escaped(ca), "/rqrelay/T1;x", "rqrelay", 400},
		{"no upgrade", "192.0.2.1", escaped(ca), "/rqrelay/t1", "", 400},
		{"no source address", "", escaped(ca), "/rqrelay/t1", "rqrelay", 400},
	}
	for _, c := range cases {
		req := httptest.NewRequest("GET", c.path, nil)
		req.Header.Set("Upgrade", c.upgrade)
		req.Header.Set("X-Rqrelay-Addr", c.addr)
		req.Header.Set("X-Rqrelay-Cert", c.cert)
		w := httptest.NewRecorder()
		r.inbound(w, req)
		if w.Code != c.want {
			t.Errorf("%s: got %d, want %d", c.name, w.Code, c.want)
		}
	}
}
