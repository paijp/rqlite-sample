# Writing from a Wio LTE

A sample that writes records from a Wio LTE (with a SORACOM SIM) through SORACOM Beam to the app cluster (t1).
If one server stops, the record goes to another server, and resending never writes it twice.

| File | Role |
|---|---|
| `OtaFailover.ino` | Device sketch, based on the WioOTA (OTA update) example of [paijp/wiolte](https://github.com/paijp/wiolte) |
| `WioOTA-timeout.patch` | Adds `setTimeout()` to WioOTA to set the reply timeout (apply to paijp/wiolte) |
| `wiorec` | Server side (Python, standard library only). Runs on each host and is reached from nginx over a unix socket |
| `wiorec.service` | systemd unit for `wiorec` |

For the build environment and how OTA works, see paijp/wiolte.

## Routing

The device does not know the real servers. It sends to a SORACOM Beam HTTP entry point, and the destination is set in the SORACOM console.
The sketch's `BEAT_SLOTS` chooses between two methods.

### One entry point (default, `BEAT_SLOTS 0`)

| Device sends to | Beam forwards to | DNS |
|---|---|---|
| `http://beam.soracom.io:8888/s` | `https://app.<zone>:443` | app → every host (round robin) |

- Beam picks one of the name's addresses for each request (measured: not in a fixed order, but varied).
- If the chosen server is down, Beam does not try another one; it returns 502 (about 0.2 s on RST).
  On anything but 2xx the device resends **the same value and content**, up to `BEAT_TRIES` (4) times. Each resend may hit another server.
- Writes are only possible while the majority of nodes run, so each attempt then hits a healthy server with a probability above 1/2
  (2/3 with 1 of 3 hosts down; about 1% for all 4 attempts to miss).
- Load spreads over the servers by itself. Removing a stopped server from DNS removes the misses altogether.

### Slots (`BEAT_SLOTS 3` etc.)

| Device sends to | Beam forwards to | DNS |
|---|---|---|
| `http://beam.soracom.io:8888/s0` | `https://n0.<zone>:443` | n0 → host1 |
| `http://beam.soracom.io:8888/s1` | `https://n1.<zone>:443` | n1 → host2 |
| `http://beam.soracom.io:8888/s2` | `https://n2.<zone>:443` | n2 → host3 |

- The first slot is `IMEI % BEAT_SLOTS` (to spread devices over the servers).
- The device keeps using a slot that returned 2xx. On anything else (Beam's 400, 5xx, a failed connection, a reply timeout) it moves to the next slot.
- While powered, it never moves back to its original slot by itself. This avoids all devices moving back at once and piling load on one server when a failure ends.
- It leaves a stopped server reliably, without relying on how Beam picks addresses. A slot can be pointed at another server from the console alone.
- Put the `nN` names into each server's certificate too.

### Both

- The reply timeout is 5 s (change with `tmo <seconds>`). When a server stops silently, the device moves on to the next send in about 15 s, including the time to close the socket.
- Browsers and other clients use the round-robin name (e.g. `app.<zone>`).

## Idempotency (no double writes on resends or late arrivals)

The server keeps an **ever-increasing value** (a counter) per device. The device only sends back the value it last got from the server (no clock, no storage needed).

The device sends `<value> <IMEI> <content>` with `POST /`.

| Value received | Server's view | Action and reply |
|---|---|---|
| `0` | Hello (content `boot` or `resync`). Carries no data | **Writes nothing**. Reads the current value and returns `<current value> hello` (1 for a device that never wrote). Fixed content such as setup instructions can be returned here if needed |
| current value | new | In one transaction, writes the record and increments the value only if the value still matches. `<next value> ok <record number>` |
| current value − 1, with the same content as last time | resend | Writes nothing and returns the previous reply as it was |
| anything else (old value, value too far ahead, different content) | a late request, or another device using the same IMEI | Writes nothing, 409 |

- After boot, the device first gets the value with `0` (`boot`). Data that got no 2xx is resent **with the same value and content** (also when it reaches another server).
- On 409, it gets the value again with `0` (`resync`) and resends the pending content. 409 means "not written", so nothing is doubled.
- `0` only reads, so repeated or late `0`s change nothing. Only writing data advances the value.
- The value is never reset. However late a request arrives, its value is old and it is not written.
- If the same request reaches two servers at once, the transaction's condition lets only one write; the other sees it as a resend.
- The reply to `0` may carry the current state (settings, instructions) as well as fixed content. As long as the server changes nothing, `0` is harmless whenever and however often it arrives.
  But `0` may be resent, and the device may receive the same instruction, or a slightly old state, more than once. Make the device handle that safely
  (e.g. "set this setting to X" is fine to repeat; avoid things like "add 1 to a count" whose result changes each time).
- This mechanism handles resends and delays of a well-behaved device; **it is not authentication**. Anyone using the same IMEI can get the value with `0` and write (confirmed in the tests below).
  To prevent impersonation and replay, use Beam's signature or shared-key authentication in addition.

The IMEI is taken from the `X-Soracom-Imei` header when Beam is set to add it, otherwise from the body.
In real use, prevent impersonation, for example by checking Beam's signature header.

## Server setup

```sh
install -m 0755 wiolte/wiorec /usr/local/sbin/
install -m 0644 wiolte/wiorec.service /etc/systemd/system/
cat > /etc/wiorec.env <<X
SOCK=/run/wiorec/wiorec.sock
CLUSTER=t1
NAME=host1
X
systemctl enable --now wiorec
```

nginx (in the app's `server` block):

```nginx
location = / { proxy_pass http://unix:/run/wiorec/wiorec.sock:/; }
```

When nginx runs in a container, put the socket in a directory mounted into the container (e.g. `SOCK=/etc/rqapp/wiorec/wiorec.sock`).
If a single configuration file is mounted, replacing it (e.g. with `sed -i`) leaves the container seeing the old content.
Restart the container after editing.

Tables (created at first start): `wio_dev` (per device: current value, previous reply and content), `wio_rec` (written records).

## Tests (3 hosts, real device)

For the tests, the server can be made to fail through the file named in `FAULT` (`500`, `500after`, `drop`, `slow <seconds>`).

One entry point (a send every 10 s):

| Test | Result |
|---|---|
| All hosts up | Beam picked a server per request (e.g. host1, host1, host2, host3, host1, host2, ...) |
| Stop t1 on one host for about 100 s | 2 of the 11 sends in that time hit that host and got 502; the resend with the same content was written on another host. Values contiguous, nothing lost or doubled |

Slots:

| Test | Result |
|---|---|
| All 3 return 500 (before writing) | All 3 attempts resent the same value and content. Written exactly once after the fault was removed |
| Only the server in use returns 500after (500 after writing) | Moved to the next slot and resent the same value; seen as a resend and got the previous reply. Nothing doubled |
| Only the server in use drops (disconnects without a reply) | nginx 502; written exactly once on the next slot |
| Only the server in use is slow 30 (waits 30 s before processing) | Timed out in about 15 s, written on the next slot. The late request arrived after the value had advanced and got 409; not written |
| Stop t1 on the server in use | rqguard RSTs that host's web and Beam returns 502. Written exactly once on the next slot |
| Send the same request to all 3 at once (curl, 3 times) | Each time only one host wrote; the other two saw a resend |
| Repeated `0`, old value, value too far ahead (curl) | `0` only returns the value without changing it. Old and too-far-ahead values get 409 |
| Another sender writes first with the device's IMEI and value | The device's request had different content and got 409; it resynced with `resync` and wrote. Both were recorded once |

Methods tried before, and what happened:

- **Alternating kinds 0→1→2→1→2**: with a 20 s delay, a late request was written afterwards, causing a double write and the loss of the next request.
  With only two kinds, a request one round late cannot be told apart.
- **Counter, resend judged by the value only**: when different content was written first with the same value, the device's content was taken as a resend and not recorded.
  Fixed by also comparing the content.
- With the current method (table above), no test produced a double write or a loss.
