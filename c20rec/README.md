# Writing from devices with a shared key

A sample for small devices that cannot use TLS (PIC32MX with WROOM-02, for example) to write to the app cluster (t1) over plain HTTP (port 80).
The body is encrypted with ChaCha20-Poly1305 using a shared key, which also detects tampering.
The device side is `sample-32mx-wroom02` of [paijp/single-file-chacha20poly1305](https://github.com/paijp/single-file-chacha20poly1305).

| File | Role |
|---|---|
| `c20rec` | Server side (Python, standard library only; the cipher is implemented in Python too). Runs on each host and is reached from nginx over a unix socket |
| `c20rec.service` | systemd unit for `c20rec` |

## How it works

The device sends `GET /wifi0/?id=<ID>&key0c20=<hex>`. The hex is `nonce(12) + ciphertext + tag(16)`.

- The nonce only ever grows over the device's life. It is made of a value that grows at each boot (stored in flash) and a value that grows at each send.
  The last bit marks "no reply needed".
- For each device the server keeps, in t1, the key, the last nonce received and its reply (`c20_dev`).

| Nonce received | Server's view | Action |
|---|---|---|
| same as the last nonce | resend | Writes nothing and returns the previous reply as it was |
| larger than the last nonce | new | In one transaction, if the last nonce is still what was read, writes the record (`c20_rec`) and updates the nonce and reply |
| anything else | replay, or a late request | Returns nothing |

- If the same request reaches two servers at once, the transaction's condition lets only one write; the other returns the stored reply.
- On failure (cannot connect, no reply, nonce or tag mismatch) the device resends **the same nonce and content**.
  Even when DNS round robin sends it to another server, it is not written twice.
- The key itself is the authentication. Unlike the Wio LTE sample (`wiolte/`), this also prevents impersonation and replay.
- The sample's reply is the received content plus `r` and the replying server's name (`NAME`), to show which server answered.

## Server setup

```sh
install -m 0755 c20rec/c20rec /usr/local/sbin/
install -m 0644 c20rec/c20rec.service /etc/systemd/system/
cat > /etc/c20rec.env <<X
SOCK=/run/c20rec/c20rec.sock
CLUSTER=t1
NAME=host1
X
systemctl enable --now c20rec
CLUSTER=t1 /usr/local/sbin/c20rec init      # creates the tables (once, on any host)
```

nginx (in the port 80 `server` block; see `examples/nginx-app.conf`):

```nginx
location /wifi0/ { proxy_pass http://unix:/run/c20rec/c20rec.sock:; }
```

Register a device (the key is 32 random bytes, the ID 4–32 alphanumeric characters).

```sh
id=$(openssl rand -hex 8); key=$(openssl rand -hex 32)
# in t1: INSERT INTO c20_dev (id, key) VALUES ('<id>', '<key>')
echo "C20P:K:$key;U:http://app.example.org/wifi0/?id=$id&key0c20=;;"   # settings for the device to read
```

Reflashing the device resets the per-boot value to 0.
Then also clear the server's last nonce with `UPDATE c20_dev SET last_nonce = '', last_resp = '' WHERE id = '<id>'`
(otherwise the device's requests keep being ignored as old nonces).

## Tests (3 hosts, real device)

The device sent about every 3 s while parts of the servers were stopped.

| Test | Result |
|---|---|
| All hosts up | WROOM-02 resolves the name on every connection, and almost every request reached a different server |
| Stop the receiver on one host (nginx 502) | The resend reached another server |
| Stop the web on one host (cannot connect) | Timed out in 10 s; the resend reached another server |
| Stop t1 on one host (receiver 503) | The resend reached another server |
| 41 sends during the three steps above | All 41 recorded exactly once. Nothing lost or doubled |
| The same test with a version without resends | 6 of 31 lost (none doubled) |
| Send a request with the same nonce to another server | The previous reply came back; written only once |
| After a reboot | The nonce was larger than before and was accepted |

During the tests these device-side bugs were found and fixed in the repository above:

- The flash values were read from a `const ... = {0}` array, so the compiler replaced the reads with 0 and the nonce started from 0 at every boot.
- With no `key0c20=` in the reply, the device kept waiting and hung.
- When it could not connect, it stopped there. Resending on failure was added.
