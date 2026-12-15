# rqlite-web-dns-on-vps

A sample setup that makes rqlite redundant across several VPSes, starting from a single
host and adding hosts later. Each host runs the app (behind DNS round robin), an
authoritative DNS server and rqlite. One host can carry several apps and several clusters.

> **Status**: this setup was tested on 3 VPSes. Everything starts through systemd.
> Example values: IPs are `192.0.2.x` (documentation addresses), the domain is `example.org`,
> the hosts are `host1`–`host3`. Replace them with your own. Some scripts are marked
> `(test version)`. Test in your own environment before running it in production.

## Main idea: carry node-to-node traffic (4002) over 443, check peers by public key

rqlite's node-to-node traffic (raft, tcp/4002) never leaves the host as port 4002.
It is received on **port 443**, the same port as the web, and each side is checked by
a **per-host public key (Ed25519)**.

- The only open port is 443, the same as the web. 4002 is not exposed, so the firewall gets no new holes.
- No CA is involved. Each host makes its own key and keeps a list of the other hosts'
  "IP and public key" (`/etc/rqrelay/peers`). Hosts not on the list cannot connect.
  This works like ssh's `authorized_keys` (and `known_hosts`): each side trusts exactly the keys
  listed for it, in both directions, with no CA in between.
- rqlite itself is unmodified. From rqlite's point of view it just connects to the peer's `IP:4002`.

### How it works

```
 host A                                                   host B
┌───────────────────────────────┐                ┌───────────────────────────────┐
│ pod (no network)              │                │ pod (no network)              │
│  rqlite ─→ connects to B:4002 │                │  rqlite 127.0.0.1:4002        │
│     │ nft to 127.0.0.1:14002   │                │     ↑                         │
│     ↓                          │                │     │ helper connects in pod  │
│  14002 (listener from helper)  │                │                               │
└─────┼─────────────────────────┘                └─────┼─────────────────────────┘
      │ listener handed to relay over a unix socket      │ connection handed to relay over a unix socket
   relay (normal user) ── TLS (443), key checked ──→ nginx (443) → relay (127.0.0.1:14080)
```

1. **pod**: rqlite runs in a pod without a network (`--network none`). It cannot reach the host's network directly.
2. **helper (root)**: for each pod, it sets up inside the pod:
   - an nft rule and a route that send outgoing tcp/4002 to 127.0.0.1:14002 inside the pod
   - a listening socket on 14002
   The listener is handed to the relay as a file descriptor over a unix socket (`/run/rqrelay/helper.sock`).
   On the receiving side, at the relay's request, it connects to 127.0.0.1:4002 inside the pod and hands that connection to the relay.
   The helper never touches the data.
3. **relay (normal user)**: from the original destination of each connection (`SO_ORIGINAL_DST`) it learns
   the peer's IP and connects to that IP's 443 with TLS.
   - It presents a self-signed certificate of its own key as the client certificate.
   - It checks that the public key of the peer's server certificate matches the key listed for that IP.
   - With `GET /rqrelay/<cluster>` and HTTP Upgrade, it asks the peer to connect it to the peer's relay.
4. **the peer's nginx (443)**: terminates TLS and passes the client certificate (not CA-verified) and the
   source address in headers (`X-Rqrelay-Cert`, `X-Rqrelay-Addr`) to the relay on 127.0.0.1:14080.
5. **the peer's relay**: accepts the connection only when the client certificate's key matches the key
   listed for the source IP, then connects it to 4002 inside the pod through the helper.

443 is shared with the web. nginx tells relay traffic from web traffic by the TLS SNI (default `rqrelay`).

### Recovers without depending on anything outside

The keys and certificates used between rqlite nodes do not depend on an outside CA (Let's Encrypt etc.).
Each host only checks the keys it made against the "IP and public key" list.

So although DNS zones and the web certificates are distributed through rqlite (the sys cluster),
rqlite's own replication does not depend on them. Even if DNS does not resolve or the web
certificate has expired, **as long as IP traffic flows between the hosts** rqlite replicates,
and the zones and certificates it distributes return to the correct state.

## Layout

```
rqrelay/    Go program that carries rqlite's raft traffic (4002) between hosts (standard library only)
systemd/    systemd units (rqlite is rqlite@<cluster>, one per cluster)
scripts/    DNS, certificate, peers and rqguard scripts (see the table)
examples/   nginx and configuration file examples
tests/      integration tests against real hosts (see tests/README.md)
wiolte/     device sample (Wio LTE, through SORACOM Beam)
c20rec/     device sample (shared-key encryption over plain HTTP)
```

| File | Role |
|---|---|
| `rqrelay/` | Two processes, `helper` (root) and `relay` (normal user). See "Interfaces" below |
| `scripts/mkpod.sh` | Starts one rqlite node in a pod without a network (`--network none`) |
| `scripts/rqsys` | Calls the sys cluster's HTTP API (4001 inside the pod) as root on the host |
| `scripts/rqzone-export` | Generates named zone files and a zone list from the sys cluster's `zone` and `rr` tables (every 60 s) |
| `scripts/rqacme-hook` | certbot DNS-01 hooks. Writes the TXT to the sys cluster and waits until the name servers serve it. Stores the issued certificate in table `cert` |
| `scripts/rqcert-renew` | Renews certificates close to expiry on one host that has certbot (one host is chosen by a lease in the sys cluster; does not depend on any host's `/etc/letsencrypt`) |
| `scripts/rqcert-export` | Writes the certificates in table `cert` to `/etc/rqcert/<name>/` on each host and runs `RELOAD` when they change |
| `scripts/rqpeers-export` | (optional, off by default) Writes the relay's peers from the sys cluster's `peer` table, only when its serial is newer (every 30 s) |
| `scripts/rqpeers` | Edits the sys cluster's `peer` table (`list`, `add`, `del`) |
| `scripts/rqguard` | While an app cluster (e.g. t1) is unhealthy, answers new connections to the web ports with RST, so that clients (browsers etc.) try the next IP |
| `wiolte/` | Sample that writes to t1 from a Wio LTE through SORACOM Beam (device sketch and server side). See `wiolte/README.md` |
| `c20rec/` | Sample that writes to t1 from devices that cannot use TLS (PIC32MX and WROOM-02) with shared-key encryption (server side). See `c20rec/README.md` |
| `examples/` | nginx configuration examples (`nginx-rqrelay.conf`, `nginx-app.conf`) and examples of each configuration file (`env-files.txt`) |
| `scripts/rstserver.py` | For tests. A server that sends RST at various stages of a connection |

## Interfaces (per rqlite node)

rqlite listens only inside its pod and publishes no port, neither outside nor on the host.

| Port or socket | Where | Used by |
|---|---|---|
| 4001 (HTTP API) | 127.0.0.1 inside the pod | root on the host, entering the pod with `nsenter` (`rqsys` etc.) |
| 4002 (raft) | 127.0.0.1 inside the pod (advertised as `<host's public IP>:4002`) | rqlite nodes |
| 14002 | inside the pod | outgoing tcp/4002 from the pod is sent here by nft. The helper makes the listener and hands it to the relay |
| `/run/rqrelay/helper.sock` | host (unix socket) | between helper and relay. Passes file descriptors of listeners and connections; no data flows through it |
| 443 | the host's nginx | the path between relays. HTTP Upgrade after TLS. Peers are checked by per-host Ed25519 key (pinned, no CA) and source IP |
| 127.0.0.1:14080 | host | handover from nginx to the relay (plain HTTP). Must not be reachable from anything but nginx |

Traffic:

```
between nodes:  rqlite in pod ─(4002 sent to 14002 by nft)→ relay ─443/TLS→ peer's nginx → peer's relay
                → through the helper to 127.0.0.1:4002 in the peer's pod
from the host:  root ─nsenter→ 127.0.0.1:4001 in the pod
```

## Clusters

| Cluster | Use |
|---|---|
| sys | DNS zones (`zone`, `rr`) and certificates (`cert`). Every host joins |
| app (e.g. t1) | App data. rqguard watches this cluster |

### With several clusters

One host can carry nodes of several clusters (sys, t1 and demo in the tests).

- **One pod per cluster**: each cluster's node runs in its own pod (`rq-<cluster>`).
  rqlite listens on 4001 and 4002 in every pod, but the network namespaces are separate, so the ports do not collide.
- **One rqrelay per host**: helper and relay are shared by all clusters. Every 2 seconds the helper looks for pods labelled `rqcluster=<cluster>`
  and sets up forwarding inside each one it finds. Adding a cluster needs no rqrelay changes.
- **One unix socket for all clusters**: `/run/rqrelay/helper.sock`, used between helper and relay, stays one socket however many clusters there are.
  Clusters are told apart not by the socket but by the cluster name in the messages sent over it (`DIAL <cluster>` etc.).
  Cluster names must therefore be unique on a host. Allowed: lowercase letters, digits and `-`, up to 32 characters.
  Running two rqrelays on one host is not planned (if you must, give the helper's `-sock` and the relay's `-helper` a different socket, and make sure the two never handle pods with the same cluster name).
- **Traffic is routed by cluster name**: to a peer host the relay sends `GET /rqrelay/<cluster>` over 443. The peer's relay connects to 4002 in the pod of that name.
  If the peer has no pod for that cluster, only that cluster's connection fails; other clusters are not affected.
- **Authentication is per host**: a host listed in `/etc/rqrelay/peers` can connect to **any cluster** on this host. To separate peers per cluster, use separate hosts (or keys).
- **Each cluster has its own majority**: every cluster runs on the majority of its own nodes. When one cluster stops, the others keep running.
  Hosts may join different sets of clusters (e.g. sys on every host, an app cluster on some hosts only).
- **Started per cluster**: enable `rqlite@<cluster>` for each cluster. Its settings are in `/etc/rqlite/<cluster>.env`.
- **rqguard**: watches the app clusters listed in `CLUSTERS`. If **any one** of them has no leader, it RSTs the host's web ports.
  rqguard currently runs once per host and cannot stop apps separately (when one app's cluster stops, the whole web of that host gets RST).

### What the sys cluster distributes and what it does not

| Information | Distributed by | Applied on each host |
|---|---|---|
| DNS zones | sys cluster (tables `zone`, `rr`) | `rqzone-export` writes the zone files and named's zone list (every 60 s) |
| Certificates | sys cluster (table `cert`) | `rqcert-export` writes them to `/etc/rqcert/<name>/` and reloads the web server |
| "IP and public key" list (`/etc/rqrelay/peers`) | **Default: written by hand and copied to every host (ssh, MCP, ...)**. Optional: sys cluster (table `peer` and a serial) | The relay notices the file changed and reloads it. With the option, `rqpeers-export` compares serials and writes the file (every 30 s) |

#### Distributing peers

**Default (recommended, about 3–5 hosts)**: write `/etc/rqrelay/peers` by hand and copy the same file to every host with ssh or MCP.
Raise the leading `# serial N` (`YYYYMMDDnn`) on every change, so you can see which host has the newest file.

**Optional: distribute through the sys cluster**: on each host run `touch /etc/rqrelay/peers-from-db` and keep `rqpeers-export` running.
Without that file, `rqpeers-export` logs "disabled" and exits at once. The rest of this section describes this option.


The source of truth is the sys cluster's `peer` table (`ip`, `pubkey`, `sni`, `note`) and serial (`peer_serial`).
`rqpeers add/del` changes the table and increments the serial in one transaction.
The serial has the same `YYYYMMDDnn` form as a zone serial.

Each host's `/etc/rqrelay/peers` starts with `# serial N`, and `rqpeers-export` treats it as follows.

| Situation | Action |
|---|---|
| table serial > file serial | rewrite the file from the table |
| table serial ≤ file serial | nothing |
| sys cluster does not answer (node stopped, no leader) | nothing |

- **When the database is not running**, write by hand what you would put in the table.
  With the same serial as the table, the file is overwritten automatically at the next table change.
  With a larger serial, the hand-written content is kept until the table's serial exceeds it
  (for recovery when a wrong table has cut hosts off).
- Nothing is written while the table is empty.
- If the table lists a key other than the host's own for the host's IP, a warning is logged
  (the other hosts will refuse this host).

The sys cluster's own node-to-node traffic is checked against peers, so a new host
can join only after it is listed in the other hosts' peers.

Adding a new host N (tested):

1. Make a key on N (`rqrelay keygen /etc/rqrelay/node.key`; for the web side, `rqrelay cert`).
2. Write N's `/etc/rqrelay/peers` by hand, with the lines of the existing hosts and the same serial as the table.
3. Start N's rqlite with `-join <existing host>:4002`, with plenty of join attempts
   (e.g. `-join-attempts 100000 -join-interval 5s`).
   The existing hosts do not know N yet, so N cannot join and its web stays RST.
4. On an existing host run `rqpeers add <N's IP> <N's public key> <SNI>`.
   Once this reaches the existing hosts, N joins and catches up, and N's file is overwritten from the table.

Removing a host (tested):

1. Stop that host's rqlite (its web gets RST from rqguard).
2. On the remaining hosts, remove it from each cluster (`/remove`), and delete it from the table with `rqpeers del <IP>`.

Test results (3 hosts):

| Step | Result |
|---|---|
| Stop host3's rqlite | host3's web returns RST. sys and t1 keep running on host1 and host2 |
| On host1, remove host3 from each cluster and from the table | host3 disappeared from host1's and host2's peers in about 20 s (serial 01) |
| Re-initialise host3 with a new key and start it with hand-written peers listing only host1 and host2 | host1 refused host3, host3 could not join and stayed RST. host3's hand-written file was not rewritten |
| On host2, register host3's new key in the table | In about 5 s it reached host1 and host2, host3 joined and caught up, and host3's peers was overwritten from the table (serial 02). All nodes healthy, host3's web returned 200 |

During the test, restarting host3's nginx container for the relay changed the container's IP.
The firewall rule letting the container reach the relay still had the old IP, and traffic stopped for a while.
(A problem of the test setup, not of peers. The rule must not depend on the IP; see `rqrelay-nft` below.)

## Starting rqlite nodes (systemd)

Put `systemd/rqlite@.service` in `/etc/systemd/system/`, write `/etc/rqlite/<cluster>.env`
for each cluster (example: `systemd/rqlite-example.env`) and start it with
`systemctl enable --now rqlite@<cluster>`. Data lives in the named volume `rq-<cluster>-data`.

- `-join` is **always** given, except for the first node of a new cluster. Join requests repeat every 10 s without limit.
  - A node that has already joined keeps running raft while it repeats join requests, so it rejoins by itself when a partition heals.
  - A new node waits until it can join and never creates a cluster of its own.
- systemd restarts the process only when it exits abnormally (starting at 5 s, up to 5 minutes).

Tested (3 hosts):

| Test | Before (few join attempts, no automatic restart) | After |
|---|---|---|
| Partition all hosts, restart rqlite on all of them during the partition, heal it after about 1 minute | Nodes with `-join` failed to join and exited, and stayed down after the partition healed | All kept running; all nodes healthy within 25 s of healing |
| Partition one host, wipe its data and start it as a new node, heal after about 1 minute | (not tested) | Kept trying to join every 10 s; joined and caught up 8 s after healing |

**Note (what happened during the test)**: at first the rule was "no `-join` if there is data".
But the first, failed start created an empty raft state, and the second start took that as "already joined".
rqlite started without `-join` formed a cluster of its own and became its leader (split brain).
That host's rqguard then saw the cluster as "healthy" and unblocked the web.
So instead of exiting and restarting with growing intervals, `-join` is always given and retried without limit.

## Other services (systemd)

Put the units in `systemd/` into `/etc/systemd/system/` and enable them with `systemctl enable --now`.

| Unit | Role | Configuration |
|---|---|---|
| `rqrelay-helper` | Points 4002 to the relay inside each rqlite pod (root) | none |
| `rqrelay-relay` | Connects hosts over 443 (user rqrelay). Restarts together with the helper | `/etc/rqrelay/relay.env`: `SELF=<this host's IP>`, `LISTEN=127.0.0.1:14080` |
| `rqguard` | While an app cluster has no leader, returns RST on the web ports (Claude's MCP addresses always pass; change with `MCP4`/`MCP6`) | `/etc/rqguard.env`: `ALLOW="<peer IPs>, <admin addresses>"` |
| `rqzone-export` | Writes zone files from the sys cluster | `/etc/rqlite/rqzone-export.env` (optional) |
| `rqcert-export` | Writes certificates from the sys cluster and runs `RELOAD` when they change | `/etc/rqlite/rqcert-export.env`: `RELOAD="systemctl reload nginx"` |
| `rqcert-renew` (timer) | Twice a day. Among the hosts with certbot, the one that takes the lease renews certificates with less than 30 days left. On every host it fails when a certificate has less than 14 days left (shows in `systemctl --failed`) | `/etc/rqlite/rqcert-renew.env` (optional): `EMAIL=`, `RENEW_DAYS=30`, `WARN_DAYS=14`, `LEASE=3600` |
| `rqpeers-export` | (optional) Writes peers from the sys cluster. Does not start without `/etc/rqrelay/peers-from-db` | none |
| `rqrelay-nft` | (only when needed) see below | `/etc/rqrelay/nft.env` |

**When nginx runs in a container and the firewall drops by default** (`rqrelay-nft`):
rules are needed to let nginx reach the relay (`LISTEN`) and to let user rqrelay reach the peers' 443.
The container's address changes when it is recreated, so every 10 s `rqrelay-nft` checks the container's
address and peers and replaces the rules when they differ (`TABLE="inet filter"`, `WEB=<container name>`, `LISTEN_IP=<bridge address>`).
Not needed when the host's nginx passes to `127.0.0.1:14080`.

Set web containers to `podman update --restart always <container name>` and enable `podman-restart.service` so they come back at boot.

Test (3 hosts): after moving everything to this form, **all 3 hosts were rebooted at the same time**. Without any manual step,
in about 2 minutes all sys and t1 nodes were healthy and HTTPS returned 200 for the round-robin name and each node's name (3).

## DNS and certificates (sys cluster)

The authoritative DNS (named) zones and the web certificates are kept in the sys cluster and written out on each host.

Tables (sys cluster; `cert` and `peer` are created by the scripts):

```sql
CREATE TABLE zone (name TEXT PRIMARY KEY, serial INTEGER NOT NULL, ttl INTEGER NOT NULL,
  mname TEXT NOT NULL, rname TEXT NOT NULL, refresh INTEGER NOT NULL, retry INTEGER NOT NULL,
  expire INTEGER NOT NULL, minimum INTEGER NOT NULL);
CREATE TABLE rr (id INTEGER PRIMARY KEY, zone TEXT NOT NULL REFERENCES zone(name),
  name TEXT NOT NULL, type TEXT NOT NULL, ttl INTEGER, data TEXT NOT NULL);
```

Example zone (insert with `rqsys execute '[...]'`):

```sql
INSERT INTO zone VALUES ('example.org', 2026010101, 300, 'ns1.example.org.', 'hostmaster.example.org.', 3600, 600, 604800, 60);
INSERT INTO rr (zone, name, type, data) VALUES
  ('example.org', '@', 'NS', 'ns1.example.org.'), ('example.org', '@', 'NS', 'ns2.example.org.'),
  ('example.org', '@', 'NS', 'ns3.example.org.'),
  ('example.org', 'ns1', 'A', '192.0.2.1'), ('example.org', 'ns2', 'A', '192.0.2.2'), ('example.org', 'ns3', 'A', '192.0.2.3'),
  ('example.org', 'app', 'A', '192.0.2.1'), ('example.org', 'app', 'A', '192.0.2.2'), ('example.org', 'app', 'A', '192.0.2.3'),
  ('example.org', 'n0', 'A', '192.0.2.1'), ('example.org', 'n1', 'A', '192.0.2.2'), ('example.org', 'n2', 'A', '192.0.2.3');
```

- When you change `rr`, raise `zone.serial` in the same transaction (for secondaries).
- `rqzone-export` writes zone files to `/var/named/rq/` and the zone list to `/etc/named/rqzones.conf`.
  Add `include "/etc/named/rqzones.conf";` to named.conf. Zones that fail `named-checkzone` are left out of the list.
- Keep the TTL of `app` short (e.g. 30–60 s), so removing a stopped host takes effect quickly.

Certificates (Let's Encrypt, DNS-01): run certbot on any one host. The TXT reaches every host's named through the sys cluster.

```sh
certbot certonly --manual --preferred-challenges dns \
  --manual-auth-hook '/usr/local/sbin/rqacme-hook auth' \
  --manual-cleanup-hook '/usr/local/sbin/rqacme-hook cleanup' \
  --deploy-hook '/usr/local/sbin/rqacme-hook deploy' \
  --cert-name app.example.org -d app.example.org -d n0.example.org -d n1.example.org -d n2.example.org
```

The issued certificate and key go into table `cert`; each host's `rqcert-export` writes them to `/etc/rqcert/app.example.org/` and reloads nginx.

### Renewing certificates (`rqcert-renew`)

Renewal is done by `rqcert-renew.timer`, not by certbot's `renew` or its timer. Enable it on every host.

```sh
systemctl enable --now rqcert-renew.timer
rqcert-renew --dry-run                         # on a host with certbot: try against the staging server
```

- A host with certbot that finds a certificate due takes one row (the lease) in the sys cluster's `cert_lease` table.
  Only the host holding it renews; the others skip. Writing needs the majority, so two hosts never hold it at once.
- After renewing, the host releases the lease. If it stops halfway, the lease expires after `LEASE` seconds (default 1 hour) and another host takes it.
- Hosts without certbot do nothing. Renewal happens as long as one host with certbot is running. Which host is the sys leader does not matter.
- The names to renew are read from the certificate in table `cert`, and a certbot account is created on the spot if missing.
  So renewal continues even after the host that first issued the certificate is removed. Install certbot on two or more hosts if you can.
- `rqcert-renew` issues with `--no-autorenew`. Leave the OS's `certbot-renew.timer` running (it renews the host's own certificate, e.g. vps-mcp's). That timer does not touch `rqcert-renew`'s certificates.
- When a certificate gets close to expiry, `rqcert-renew.service` fails on every host, so a stalled renewal gets noticed.
- The DNS-01 hook (`rqacme-hook auth`) waits until every name server that answers serves the TXT. It does not wait for a stopped name server that does not answer.

**Tests (3 hosts, one without certbot)**:
- On a host other than the one that first issued the certificate, with no certbot state, both `--dry-run` and a real renewal succeeded. The new certificate reached all 3 hosts through the table.
- With the certbot-less host as sys leader, running `--dry-run` on all 3 hosts at once: one host took the lease and renewed, another printed `lease held by ...: skipping`, and the host without certbot did nothing.
- With a stopped host left holding the lease, another host waited until it expired, then took the lease and renewed.
On a host with about 512MB of memory, `dnf install certbot` from EPEL sometimes stalled for lack of memory.

For nginx, see `examples/nginx-rqrelay.conf` (between hosts) and `examples/nginx-app.conf` (app).

## Start from one host, add hosts

In this example the hosts are `192.0.2.1`, `192.0.2.2` and `192.0.2.3`.

### 1. Install on a host (the same on every host)

```sh
# as root. podman, golang and git from the OS packages
git clone https://github.com/paijp/rqlite-web-dns-on-vps /usr/local/src/rqlite-web-dns-on-vps
cd /usr/local/src/rqlite-web-dns-on-vps
(cd rqrelay && go build -o /usr/local/bin/rqrelay .)
install -m 0755 scripts/rqsys scripts/rqguard scripts/rqzone-export scripts/rqcert-export \
  scripts/rqcert-renew scripts/rqacme-hook scripts/rqpeers scripts/rqpeers-export scripts/rqrelay-nft /usr/local/sbin/
install -m 0644 systemd/*.service systemd/*.timer /etc/systemd/system/
useradd -r -s /sbin/nologin rqrelay
install -d -m 0750 -g rqrelay /etc/rqrelay
install -d /etc/rqlite
cd /etc/rqrelay
/usr/local/bin/rqrelay keygen node.key      # note the public key it prints
/usr/local/bin/rqrelay cert node.key > node.crt
chgrp rqrelay node.key node.crt && chmod 0640 node.key node.crt
```

- `node.key` and `node.crt` are also the relay nginx's `ssl_certificate_key` and `ssl_certificate` (the peers pin this key).
- Give `/etc/rqrelay` and `node.key` the group rqrelay so the relay (user rqrelay) can read the key.
  **In a test, forgetting this made the relay fail to start with `permission denied`.**
- With `sudo`, `/usr/local/bin` may not be in the path. The example above uses full paths.

Then write `/etc/rqrelay/relay.env`, `/etc/rqguard.env` and `/etc/rqlite/rqcert-export.env` (and `/etc/rqrelay/nft.env` if needed); see "Other services".

### 2. First host: create the cluster

Put only this host's line in `/etc/rqrelay/peers`, leave `JOIN` **empty** and start the node.

```sh
cat > /etc/rqlite/sys.env <<E
NODE_ID=host1
ADV=192.0.2.1
JOIN=
IMAGE=docker.io/rqlite/rqlite@sha256:...
E
systemctl enable --now rqrelay-helper rqrelay-relay rqlite@sys
```

An empty `JOIN` is only for creating the first node of a cluster (started with empty data, it creates a one-node cluster).
After adding more hosts, put the other nodes into the first host's `JOIN` as well.

### 3. More hosts: add a host

1. On the new host, do "1. Install" and note its public key.
2. Add the new host's line (`IP public-key [SNI]`) to `/etc/rqrelay/peers` on **every host**, and put the same file on the new host.
   The relay reloads it by itself.
3. On the new host, put existing nodes in `JOIN` and start it (`JOIN=192.0.2.1:4002,192.0.2.2:4002`).

### On the same host as vps-mcp (full edition)

This was installed on a host running the full edition of [vps-mcp](https://github.com/paijp/vps-mcp) (Rocky Linux 10, 450MB of memory), which joined the two existing hosts.
The full edition's nginx, BIND and certbot are used as they are. Note the following.

- **Additional packages**: `dnf install -y podman bind-utils` (Go and certbot come with the full edition).
- **nginx**: putting `examples/nginx-rqrelay.conf` into `/etc/nginx/conf.d/` is enough.
  By file name order, `rqrelay.conf` is read before `vps-mcp.conf` and becomes the default server for connections without SNI (MCP uses SNI, so it is not affected).
- **BIND**: add `include "/etc/named/rqzones.conf";` at the end of `/etc/named.conf`.
  Running the full edition's `make …setupdone` again rewrites `named.conf`; add it again then.
  Zones distributed by the sys cluster must have names other than the full edition's own zone (if both serve the same name, named does not start).
- **certbot**: the full edition renews its own certificate with `certbot-renew.timer`. Do not stop that timer.
  `rqcert-renew` issues with `--no-autorenew`, so the two do not interfere (both `certbot renew --dry-run` for the full edition's certificate and `rqcert-renew --dry-run` succeeded).
- **rqguard and MCP**: rqguard RSTs all of 443, but always lets Claude's addresses through (the ranges Anthropic publishes,
  `MCP4=160.79.104.0/21`, `MCP6=2607:6bc0::/48`). MCP keeps working while rqguard blocks.
  Test: with a test client's address in `MCP4`, MCP stayed reachable while blocking. With the default ranges, connections from outside them were cut and came back afterwards.
  If the published ranges change, override `MCP4`/`MCP6` in `/etc/rqguard.env`.
- **Weekly reboot** (`vps-mcp-reboot.timer`, Sunday 4:00 ± 10 minutes): if all hosts reboot at once, the majority is lost for a few minutes.
  Stagger `OnCalendar` per host with `systemctl edit vps-mcp-reboot.timer` (e.g. Sunday on the first host, Monday on the second).
- **Memory**: with two clusters (sys and t1), about 220MB was used plus a little of the swap the full edition creates (about 1.2GB).
  It gets tight while dnf runs. 1GB or more is recommended.

### 4. Remove or reinstall a host

1. On a remaining host, remove the node from the cluster: `DELETE /remove` inside the pod, body `{"id":"<NODE_ID>"}`.
2. Delete the host's line from every host's peers (when reinstalling, replace it with the new public key).
3. When reinstalling, delete the data (the `rq-<cluster>-data` volume) and start it as in step 3.

### Tests (3 hosts)

**Checking the peer (key pinning)**: from one host, these connections were tried against another host's relay.

| Connection | Result |
|---|---|
| Own certificate (correct pair) | 101 (connected) |
| No client certificate | 403 |
| **Another node's certificate and key**, from own address | 403 (relay logs `refused`) |
| A fresh key not in peers | 403 |
| Fresh key + forged `X-Rqrelay-Cert` header | 403 (nginx overwrites the header) |
| Correct certificate from an address not in peers | 403 |
| Outgoing: peer's key in peers replaced by another node's | no connection (`peer key mismatch`) |


| Test | Result |
|---|---|
| Create a new cluster demo on host2 alone and write to it | Became leader alone and accepted writes |
| Add host3 (2 hosts) | Joined and caught up. Writes to host3 (follower) were forwarded to the leader |
| Stop host3 of the two | Writes fail (`leader not found`). Confirms that 2 hosts tolerate no stop |
| Add host1 (3 hosts). Change the first host2's `JOIN` to the other two, then stop host2 | Writes succeeded. Restarted host2 caught up |
| Remove host2 from sys, t1 and demo, delete rqrelay, scripts, units, keys, data and the user, and reinstall from the public repository (new key, peers copied by hand) | All 3 clusters joined and caught up (sys's 29 rr rows matched), and the web returned 200. Restarting the relay container changed its address, and `rqrelay-nft` fixed the rules by itself |

## Future work

- **Removing a stopped host from DNS**: done by hand in `rr` for now.
  When a client hits a stopped host, it tries another address (browsers) or resends (the device samples).
  SORACOM Beam does not try another address on a stopped host; it returns 502. Either way, removing the host means it is not hit at all.
  To remove hosts automatically, the decision must be made in one place (e.g. the sys cluster's leader) and limited so a majority stays, so that everything is never removed by mistake.
- **When a host breaks**: first take it out of `app` in `rr` (out of the round robin), then stop rqguard on that host with ssh, and log in with MCP to fix it.
  On a network partition, neither MCP nor ssh is likely to get through; ssh is the last resort.
- **Backups**: the plan is to add a non-voting node and take backups there. It does not vote, so stopping it does not affect the majority.
- **Certificate private keys are in the database**: table `cert` holds the web certificates' private keys.
  Every node of the sys cluster, and its backups, hold the keys.
  Only let hosts and backup locations that may hold the keys join sys.
  The path between hosts (rqrelay) is encrypted, but the data on each host's disk is not.
- **rqguard works per host**: when one app's cluster stops, the whole web of that host gets RST. Separating it per app is future work.
