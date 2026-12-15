# Tests

Integration tests that run against real hosts, plus Go unit tests for rqrelay.

## Unit tests (rqrelay)

```sh
cd rqrelay && go test ./...
```

They check the peers file parsing, the key pinning on the outgoing side (`pinned`), reading the
client certificate nginx hands over (`certKey`), and the incoming check (`inbound`): only the key
listed for the source address is accepted; another node's key, an unknown key, no certificate or
an address not in peers get 403.

## Integration tests

Run them on an admin machine that can `ssh <host> sudo ...` to every host.
Copy `config.example` to `config` and fill in your hosts (keep `config` out of the repository).

| Script | What it checks | Changes made during the test |
|---|---|---|
| `pinning.sh A B C` | From A to B's relay: own certificate 101; no certificate, C's certificate, a fresh key, forged `X-Rqrelay-*` headers, A's certificate from another address: 403. Outgoing: A refuses B when its peers list C's key for B (`peer key mismatch`) | C's private key is copied to A and removed; A's peers is changed and restored; A's app cluster node is restarted |
| `failover.sh` | Writes numbered rows to the app cluster while stopping each host in turn. Every host must hold exactly rows 1..N | Stops and starts each host's app cluster node; creates and drops table `failover_test` |
| `rqguard.sh H` | While H's app cluster is down: others are refused on 443, an address in `MCP4` still gets through; it answers again afterwards | Stops and starts H's app cluster node; changes and restores `/etc/rqguard.env` |
| `renew-lease.sh` | `rqcert-renew --dry-run` on all hosts at once: exactly one renews. A lease left by a stopped host is waited for, then taken over | Writes `cert_lease`; uses Let's Encrypt staging (no real certificate) |

Each script prints `ok` / `FAIL` lines and exits non-zero if anything failed.
They stop one node at a time; do not run them while another host is down (the majority would be lost).

`renew-lease.sh` depends on Let's Encrypt's staging server; a `rateLimited` / "Service busy" answer
from it is a failure of the server, not of the lease. Run it again later.

## Results (3 hosts, one of them a vps-mcp full host)

| Script | Result |
|---|---|
| `go test` | ok |
| `pinning.sh` | passed 9 |
| `failover.sh` | passed 3 (45 rows on every host, no gap, no duplicate) |
| `rqguard.sh` | passed 4 |
| `renew-lease.sh` | passed 3 (the first run failed once on the staging server's "Service busy"; passed on the next run) |
