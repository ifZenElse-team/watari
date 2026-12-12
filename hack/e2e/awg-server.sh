#!/bin/sh
# awg-server.sh: inside the amneziavpn/amneziawg-go container, the awg0
# interface with obfuscation (as Amnezia sets it up), NAT to the internet and
# a bannin agent in pinned mode — in mixed mode while a client CA is
# installed at /etc/bannin/tls/client-ca.crt (the ca step of hack/e2e-k3d.sh:
# a controller with a client certificate from a CA, registered by -uri).
# Arguments: <endpoint address for the instances> <fingerprint>@<cluster>...:
# the clients (controllers) the agent allows slots of their cluster. The
# config also reads clients.d, where `bannin client add` writes (the limits
# step registers its client that way).
set -eu
ENDPOINT="$1"
shift
D=/opt/amnezia/awg
mkdir -p $D /etc/bannin/tls /etc/bannin/clients.d /var/lib/bannin
if [ ! -f $D/awg0.conf ]; then
  PRIV=$(awg genkey)
  umask 077
  cat > $D/awg0.conf <<CONF
[Interface]
PrivateKey = $PRIV
Address = 10.8.1.0/24
ListenPort = 33355
Jc = 4
Jmin = 10
Jmax = 50
S1 = 72
S2 = 56
H1 = 1234567-1234600
H2 = 2345678-2345700
H3 = 3456789-3456800
H4 = 4567890-4567900

CONF
  echo '[]' > $D/clientsTable
  chmod 644 $D/clientsTable
  awg-quick up $D/awg0.conf >/dev/null 2>&1
  iptables -t nat -A POSTROUTING -s 10.8.1.0/24 ! -o awg0 -j MASQUERADE
fi
MODE=pinned CA_LINE=
if [ -f /etc/bannin/tls/client-ca.crt ]; then
  MODE=mixed CA_LINE="  client_ca_file: /etc/bannin/tls/client-ca.crt"
fi
cat > /etc/bannin/config.yaml <<CFG
server: {name: e2e, endpoint: "$ENDPOINT"}
amnezia: {docker: /usr/local/bin/docker, container: e2e-awg}
state: {dir: /var/lib/bannin}
listen: {api: ":7443", local: "127.0.0.1:9201"}
tls:
  mode: $MODE
  cert_file: /etc/bannin/tls/agent.crt
  key_file: /etc/bannin/tls/agent.key
$CA_LINE
clients:
$(i=0; for c in "$@"; do i=$((i+1)); printf '  - name: controller-%s\n    public_key_sha256: ["%s"]\n    clusters: [%s]\n' $i "${c%@*}" "${c#*@}"; done)
allowed_sources: [10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16]
include: [clients.d/*.yaml]
CFG
pkill -f "bannin serve" 2>/dev/null || true
nohup /usr/local/bin/bannin serve -config /etc/bannin/config.yaml > /var/log/peers.log 2>&1 &
sleep 1
