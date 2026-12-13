#!/usr/bin/python3
# rstserver: answer HTTP(S) on a port, or reset the connection at a chosen point.
# usage: rstserver.py PORT MODEFILE [CERT KEY]
# MODEFILE holds one word, reread for each connection:
#   ok       answer normally
#   accept   reset right after the TCP handshake (accept, then RST)
#   tls      reset right after the TLS handshake (only with CERT KEY)
#   request  read the HTTP request, then reset
# The reset is a close with SO_LINGER {on, 0}, which sends RST instead of FIN.
import socket, ssl, struct, sys, threading, time

port, modefile = int(sys.argv[1]), sys.argv[2]
ctx = None
if len(sys.argv) == 5:
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(sys.argv[3], sys.argv[4])
name = socket.gethostname().split(".")[0]

def log(*a): print(time.strftime("%T"), *a, flush=True)

def reset(s):
    s.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
    s.close()

def handle(c, peer):
    mode = open(modefile).read().strip()
    try:
        if mode == "accept":
            log(peer, "RST after accept"); return reset(c)
        if ctx:
            c = ctx.wrap_socket(c, server_side=True)
            if mode == "tls":
                log(peer, "RST after TLS handshake"); return reset(c)
        c.settimeout(5)
        req = b""
        while b"\r\n\r\n" not in req:
            d = c.recv(4096)
            if not d: return c.close()
            req += d
        if mode == "request":
            log(peer, "RST after request:", req.split(b"\r\n")[0].decode()); return reset(c)
        body = f"hello from {name} (mode {mode})\n".encode()
        c.sendall(b"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nConnection: close\r\n"
                  b"Content-Length: %d\r\n\r\n" % len(body) + body)
        log(peer, "200")
        c.close()
    except Exception as e:
        log(peer, "error:", e)

l = socket.socket(); l.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
l.bind(("0.0.0.0", port)); l.listen(64)
log(f"listening on {port} tls={bool(ctx)}")
while True:
    c, a = l.accept()
    threading.Thread(target=handle, args=(c, a[0]), daemon=True).start()
