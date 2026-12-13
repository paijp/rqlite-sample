// rqrelay: transport for rqlite raft traffic (port 4002) between hosts.
//
// Each rqlite node runs in a podman pod with --network none and the label
// rqcluster=<name>. Two processes run on the host:
//
//	rqrelay helper  (root)  watches the pods; inside each pod's network
//	                        namespace it installs a route and an nft rule that
//	                        redirects outgoing tcp/4002 to 127.0.0.1:14002,
//	                        creates the listening socket there, and hands it to
//	                        the relay over a unix socket. It also opens
//	                        connections to 127.0.0.1:4002 inside a pod on
//	                        request. It never touches the payload.
//	rqrelay relay   (user)  accepts the redirected connections, reads the
//	                        original destination (SO_ORIGINAL_DST), and carries
//	                        the stream to the peer host's nginx on 443 (TLS,
//	                        then an HTTP Upgrade to the relay there). Each host
//	                        has its own Ed25519 key; peers are pinned by public
//	                        key and source IP, not by a CA. nginx passes the
//	                        client certificate and address in headers.
//
// Standard library only.
package main

import (
	"fmt"
	"os"
	"regexp"
)

const (
	redirectPort = 14002 // listener inside each pod
	raftPort     = 4002  // rqlite raft/mux port inside each pod
)

var clusterName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`)

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  rqrelay keygen <keyfile>         create an Ed25519 key, print the public key
  rqrelay pubkey <keyfile>         print the public key
  rqrelay cert <keyfile>           print a certificate for the key (for nginx)
  rqrelay helper [flags]           root side (pods, namespaces, sockets)
  rqrelay relay  [flags]           user side (TLS transport between hosts)`)
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "keygen":
		err = cmdKeygen(os.Args[2:])
	case "cert":
		err = cmdCert(os.Args[2:])
	case "pubkey":
		err = cmdPubkey(os.Args[2:])
	case "helper":
		err = runHelper(os.Args[2:])
	case "relay":
		err = runRelay(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "rqrelay:", err)
		os.Exit(1)
	}
}
