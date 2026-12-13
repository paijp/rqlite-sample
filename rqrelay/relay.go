package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ---- keys ----

func cmdKeygen(args []string) error {
	if len(args) != 1 {
		usage()
	}
	if _, err := os.Stat(args[0]); err == nil {
		return fmt.Errorf("%s exists", args[0])
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	der, _ := x509.MarshalPKCS8PrivateKey(priv)
	data := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := os.WriteFile(args[0], data, 0600); err != nil {
		return err
	}
	fmt.Println(pubString(priv.Public().(ed25519.PublicKey)))
	return nil
}

func cmdPubkey(args []string) error {
	if len(args) != 1 {
		usage()
	}
	k, err := loadKey(args[0])
	if err != nil {
		return err
	}
	fmt.Println(pubString(k.Public().(ed25519.PublicKey)))
	return nil
}

func loadKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	b, _ := pem.Decode(data)
	if b == nil {
		return nil, errors.New("no PEM block in " + path)
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, err
	}
	ek, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("not an Ed25519 key: " + path)
	}
	return ek, nil
}

// pubString is the text form of a public key: 43 characters, base64url.
func pubString(p ed25519.PublicKey) string {
	return base64.RawURLEncoding.EncodeToString(p)
}

// ---- peers ----

// peers maps an IP address to the public key allowed for it. The file has
// one "IP PUBKEY [SNI]" per line; # starts a comment. SNI is the name to send
// when connecting to that host's 443 (default "rqrelay"). The file is reread
// when it changes.
type peer struct{ key, sni string }

type peers struct {
	path  string
	mu    sync.RWMutex
	mtime time.Time
	byIP  map[string]peer
}

func (p *peers) reload() {
	st, err := os.Stat(p.path)
	if err != nil {
		log.Printf("relay: peers: %v", err)
		return
	}
	p.mu.RLock()
	same := st.ModTime().Equal(p.mtime)
	p.mu.RUnlock()
	if same {
		return
	}
	data, err := os.ReadFile(p.path)
	if err != nil {
		log.Printf("relay: peers: %v", err)
		return
	}
	m := map[string]peer{}
	for n, line := range strings.Split(string(data), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		ip := net.ParseIP(f[0])
		if len(f) < 2 || len(f) > 3 || ip == nil || len(f[1]) != 43 {
			log.Printf("relay: peers line %d ignored", n+1)
			continue
		}
		p := peer{key: f[1], sni: "rqrelay"}
		if len(f) == 3 {
			p.sni = f[2]
		}
		m[ip.String()] = p
	}
	p.mu.Lock()
	p.byIP, p.mtime = m, st.ModTime()
	p.mu.Unlock()
	log.Printf("relay: peers: %d entries", len(m))
}

func (p *peers) get(ip string) peer {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.byIP[ip]
}

// ---- relay ----

type relay struct {
	key      ed25519.PrivateKey
	cert     tls.Certificate
	peers    *peers
	helper   string
	self     string // this host's address, as the pods advertise it
	peerPort int

	mu   sync.Mutex
	lns  map[string]net.Listener // cluster -> listener inside its pod
	gens map[string]uint64
}

func runRelay(args []string) error {
	fs := flag.NewFlagSet("relay", flag.ExitOnError)
	keyPath := fs.String("key", "/etc/rqrelay/node.key", "Ed25519 private key")
	peersPath := fs.String("peers", "/etc/rqrelay/peers", "IP and public key of each peer host")
	helperSock := fs.String("helper", "/run/rqrelay/helper.sock", "helper socket")
	listen := fs.String("listen", "127.0.0.1:14080", "plain HTTP address that nginx proxies to (never expose it)")
	peerPort := fs.Int("peer-port", 443, "TLS port of the peers (their nginx)")
	self := fs.String("self", "", "this host's public IP (what the pods advertise)")
	fs.Parse(args)
	if net.ParseIP(*self) == nil {
		return errors.New("-self must be this host's IP")
	}
	k, err := loadKey(*keyPath)
	if err != nil {
		return err
	}
	cert, err := selfCert(k)
	if err != nil {
		return err
	}
	r := &relay{key: k, cert: cert, peers: &peers{path: *peersPath}, helper: *helperSock,
		self: net.ParseIP(*self).String(), peerPort: *peerPort,
		lns: map[string]net.Listener{}, gens: map[string]uint64{}}
	r.peers.reload()
	go func() {
		for range time.Tick(5 * time.Second) {
			r.peers.reload()
		}
	}()
	go r.watch()

	log.Printf("relay: %s listening on %s (behind nginx)", pubString(k.Public().(ed25519.PublicKey)), *listen)
	srv := &http.Server{Addr: *listen, Handler: http.HandlerFunc(r.inbound), ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}

// selfCert makes a throwaway certificate for the key. Nobody checks its
// fields: peers compare the public key only.
func selfCert(k ed25519.PrivateKey) (tls.Certificate, error) {
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(100 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Public(), k)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}, nil
}

// pinned returns a VerifyPeerCertificate that accepts only want.
func pinned(want string) func([][]byte, [][]*x509.Certificate) error {
	return func(raw [][]byte, _ [][]*x509.Certificate) error {
		if want == "" || len(raw) == 0 {
			return errors.New("peer not allowed")
		}
		c, err := x509.ParseCertificate(raw[0])
		if err != nil {
			return err
		}
		pk, ok := c.PublicKey.(ed25519.PublicKey)
		if !ok || pubString(pk) != want {
			return errors.New("peer key mismatch")
		}
		return nil
	}
}

// watch keeps a WATCH connection to the helper and serves every listener it
// hands over. On a broken connection it reconnects.
func (r *relay) watch() {
	for {
		err := r.watchOnce()
		log.Printf("relay: helper: %v; retrying", err)
		time.Sleep(2 * time.Second)
	}
}

func (r *relay) watchOnce() error {
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: r.helper, Net: "unixpacket"})
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.Write([]byte("WATCH\n")); err != nil {
		return err
	}
	for {
		msg, f, err := recvFD(c)
		if err != nil {
			return err
		}
		var m struct {
			Op      string
			Cluster string
			Netns   uint64
		}
		if json.Unmarshal(msg, &m) != nil || !clusterName.MatchString(m.Cluster) {
			if f != nil {
				f.Close()
			}
			continue
		}
		switch m.Op {
		case "listen":
			if f == nil {
				continue
			}
			ln, err := net.FileListener(f)
			f.Close()
			if err != nil {
				log.Printf("relay: %s: %v", m.Cluster, err)
				continue
			}
			r.mu.Lock()
			if old := r.lns[m.Cluster]; old != nil {
				old.Close()
			}
			r.lns[m.Cluster] = ln
			r.gens[m.Cluster] = m.Netns
			r.mu.Unlock()
			log.Printf("relay: %s: listener for netns %d", m.Cluster, m.Netns)
			go r.serveCluster(m.Cluster, ln)
		case "gone":
			r.mu.Lock()
			if old := r.lns[m.Cluster]; old != nil {
				old.Close()
				delete(r.lns, m.Cluster)
			}
			r.mu.Unlock()
			log.Printf("relay: %s: gone", m.Cluster)
		}
	}
}

func recvFD(c *net.UnixConn) ([]byte, *os.File, error) {
	buf := make([]byte, 4096)
	oob := make([]byte, syscall.CmsgSpace(4))
	n, oobn, _, _, err := c.ReadMsgUnix(buf, oob)
	if err != nil {
		return nil, nil, err
	}
	if n == 0 {
		return nil, nil, io.EOF
	}
	var f *os.File
	if msgs, err := syscall.ParseSocketControlMessage(oob[:oobn]); err == nil {
		for _, m := range msgs {
			if fds, err := syscall.ParseUnixRights(&m); err == nil {
				for i, fd := range fds {
					if i == 0 {
						f = os.NewFile(uintptr(fd), "fd")
					} else {
						syscall.Close(fd)
					}
				}
			}
		}
	}
	return buf[:n], f, nil
}

// serveCluster accepts the connections rqlite in the pod makes to its peers.
func (r *relay) serveCluster(cluster string, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return // closed: replaced or gone
		}
		go r.outbound(cluster, c.(*net.TCPConn))
	}
}

func origDst(c *net.TCPConn) (string, int, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return "", 0, err
	}
	var ip string
	var port int
	var gerr error
	raw.Control(func(fd uintptr) {
		// SO_ORIGINAL_DST returns a sockaddr_in; IPv6Mreq is a 20-byte
		// buffer, large enough to receive it.
		m, err := syscall.GetsockoptIPv6Mreq(int(fd), syscall.SOL_IP, 80)
		if err != nil {
			gerr = err
			return
		}
		b := m.Multiaddr
		port = int(binary.BigEndian.Uint16(b[2:4]))
		ip = net.IPv4(b[4], b[5], b[6], b[7]).String()
	})
	return ip, port, gerr
}

func (r *relay) outbound(cluster string, c *net.TCPConn) {
	defer c.Close()
	ip, port, err := origDst(c)
	if err != nil {
		log.Printf("relay: %s: original destination: %v", cluster, err)
		return
	}
	if port != raftPort {
		log.Printf("relay: %s: unexpected port %s:%d", cluster, ip, port)
		return
	}
	var up net.Conn
	if ip == r.self {
		up, err = r.dialLocal(cluster)
	} else {
		up, err = r.dialPeer(cluster, ip)
	}
	if err != nil {
		log.Printf("relay: %s: -> %s: %v", cluster, ip, err)
		return
	}
	defer up.Close()
	t := time.Now()
	out, in := pipe(c, up)
	if debug {
		log.Printf("relay: %s: -> %s: closed after %v, sent %d, received %d", cluster, ip, time.Since(t).Round(time.Millisecond), out, in)
	}
}

func (r *relay) dialPeer(cluster, ip string) (net.Conn, error) {
	pe := r.peers.get(ip)
	want := pe.key
	if want == "" {
		return nil, errors.New("not in peers")
	}
	cfg := &tls.Config{
		MinVersion:            tls.VersionTLS13,
		Certificates:          []tls.Certificate{r.cert},
		InsecureSkipVerify:    true, // replaced by the pinned key check
		VerifyPeerCertificate: pinned(want),
		ServerName:            pe.sni,
	}
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 15 * time.Second}, Config: cfg}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, fmt.Sprint(r.peerPort)))
	if err != nil {
		return nil, err
	}
	// Ask the peer's nginx to hand the connection to its relay.
	c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(c, "GET %s%s HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n",
		upgradePath, cluster, pe.sni, upgradeProto)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		c.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		c.Close()
		return nil, fmt.Errorf("peer answered %s", resp.Status)
	}
	c.SetDeadline(time.Time{})
	return &bufConn{c, br}, nil
}

// dialLocal asks the helper for a connection to rqlite in the local pod.
func (r *relay) dialLocal(cluster string) (net.Conn, error) {
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: r.helper, Net: "unixpacket"})
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if _, err := fmt.Fprintf(c, "DIAL %s\n", cluster); err != nil {
		return nil, err
	}
	msg, f, err := recvFD(c)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, fmt.Errorf("helper: %s", strings.TrimSpace(string(msg)))
	}
	defer f.Close()
	return net.FileConn(f)
}

const (
	upgradePath  = "/rqrelay/"
	upgradeProto = "rqrelay"
)

// inbound handles a connection from a peer, as handed over by the local
// nginx. nginx has done the TLS handshake; it passes the client certificate
// and the client address in headers, which is why this listener must be
// reachable from nginx only.
func (r *relay) inbound(w http.ResponseWriter, req *http.Request) {
	host := net.ParseIP(req.Header.Get("X-Rqrelay-Addr"))
	cluster := strings.TrimPrefix(req.URL.Path, upgradePath)
	if host == nil || !strings.HasPrefix(req.URL.Path, upgradePath) || !clusterName.MatchString(cluster) ||
		!strings.EqualFold(req.Header.Get("Upgrade"), upgradeProto) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	want := r.peers.get(host.String()).key
	got, err := certKey(req.Header.Get("X-Rqrelay-Cert"))
	if err != nil || want == "" || got != want {
		log.Printf("relay: from %s: refused (%v)", host, err)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	up, err := r.dialLocal(cluster)
	if err != nil {
		log.Printf("relay: from %s: %s: %v", host, cluster, err)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	defer up.Close()
	hj, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	c, brw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer c.Close()
	fmt.Fprintf(brw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", upgradeProto)
	if err := brw.Flush(); err != nil {
		return
	}
	t := time.Now()
	in, out := pipe(&bufConn{c, brw.Reader}, up)
	if debug {
		log.Printf("relay: from %s: %s: closed after %v, received %d, sent %d", host, cluster, time.Since(t).Round(time.Millisecond), in, out)
	}
}

// certKey returns the Ed25519 public key of a URL-escaped PEM certificate
// ($ssl_client_escaped_cert in nginx).
func certKey(escaped string) (string, error) {
	p, err := url.QueryUnescape(escaped)
	if err != nil {
		return "", err
	}
	b, _ := pem.Decode([]byte(p))
	if b == nil {
		return "", errors.New("no client certificate")
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return "", err
	}
	pk, ok := c.PublicKey.(ed25519.PublicKey)
	if !ok {
		return "", errors.New("client key is not Ed25519")
	}
	return pubString(pk), nil
}

// cmdCert prints a certificate for the key, for nginx's ssl_certificate.
func cmdCert(args []string) error {
	if len(args) != 1 {
		usage()
	}
	k, err := loadKey(args[0])
	if err != nil {
		return err
	}
	c, err := selfCert(k)
	if err != nil {
		return err
	}
	return pem.Encode(os.Stdout, &pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]})
}

type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// pipe copies both ways until both directions finish, passing half-closes on.
// It returns the bytes copied a->b and b->a.
func pipe(a, b net.Conn) (int64, int64) {
	var wg sync.WaitGroup
	var ab, ba int64
	cp := func(dst, src net.Conn, n *int64) {
		defer wg.Done()
		*n, _ = io.Copy(dst, src)
		closeWrite(dst)
	}
	wg.Add(2)
	go cp(b, a, &ab)
	go cp(a, b, &ba)
	wg.Wait()
	return ab, ba
}

var debug = os.Getenv("RQRELAY_DEBUG") != ""

func closeWrite(c net.Conn) {
	switch x := c.(type) {
	case *net.TCPConn:
		x.CloseWrite()
	case *tls.Conn:
		x.CloseWrite()
	case *bufConn:
		closeWrite(x.Conn)
	default:
		c.Close()
	}
}
