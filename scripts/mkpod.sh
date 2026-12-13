# usage: mkpod.sh CLUSTER NODE SELFIP [JOINIP]   (test only)
# One rqlite node of CLUSTER in a --network none pod; rqrelay carries 4002.
I=docker.io/rqlite/rqlite@sha256:4a22c81a9602f0fb3fa4db0d2048b9524a64ca23f0c6c254318c88b0205b33a7
sudo podman pod create --network none --label rqcluster=$1 --name rq-$1 >/dev/null
J=""; [ -n "$4" ] && J="-join $4:4002"
sudo podman run -d --pod rq-$1 --name rq-$1-db $I -node-id $2 -http-addr 127.0.0.1:4001 -raft-addr 127.0.0.1:4002 -raft-adv-addr $3:4002 $J >/dev/null
