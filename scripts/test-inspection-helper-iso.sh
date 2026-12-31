#!/usr/bin/env bash
#
# Boot the inspection helper ISO in qemu with one extra disk, then check that
# it announces the disk over mutual TLS and serves it byte for byte over
# encrypted NBD, and that a client without a certificate is refused.
#
# Prerequisites: qemu-system-x86_64, qemu-img, openssl, curl, cmp
# Usage: test-inspection-helper-iso.sh path/to/inspection-helper.iso
#

set -euo pipefail

ISO="$(realpath "${1:?usage: $0 inspection-helper.iso}")"
WORK_DIR=$(mktemp -d)
QEMU_PID=""
trap '[[ -n "$QEMU_PID" ]] && kill "$QEMU_PID" 2>/dev/null; rm -rf "$WORK_DIR"' EXIT
cd "$WORK_DIR"

for cmd in qemu-system-x86_64 qemu-img openssl curl cmp; do
    command -v "$cmd" &>/dev/null || { echo "ERROR: $cmd required"; exit 1; }
done

echo "=== Boot test: minting test certificates ==="
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=test-ca \
    -keyout ca-key.pem -out ca-cert.pem 2>/dev/null
leaf() { # name, CN, extended key usage
    openssl req -newkey rsa:2048 -nodes -subj "/CN=$2" -keyout "$1-key.pem" -out "$1.csr" 2>/dev/null
    printf 'subjectAltName=DNS:%s\nextendedKeyUsage=%s\n' "$2" "$3" > "$1.ext"
    openssl x509 -req -days 1 -in "$1.csr" -CA ca-cert.pem -CAkey ca-key.pem -CAcreateserial \
        -extfile "$1.ext" -out "$1-cert.pem" 2>/dev/null
}
leaf server nbd-server serverAuth
leaf client client clientAuth
for f in ca:ca-cert cert:server-cert key:server-key; do
    base64 -w0 "${f#*:}.pem" > "${f%%:*}.b64"
done

qemu-img create -f raw disk.raw 16M >/dev/null
head -c 4M /dev/urandom | dd of=disk.raw conv=notrunc status=none

echo "=== Boot test: booting the helper ==="
KVM_ARG=""
[[ -r /dev/kvm && -w /dev/kvm ]] && KVM_ARG="-enable-kvm"
# EL9's nbdkit needs x86-64-v2 (any ESXi-supported CPU has it), and q35 has
# no floppy, which the orchestrator would otherwise try to serve.
# shellcheck disable=SC2086
qemu-system-x86_64 -machine q35 -cpu max -m 512 -nographic $KVM_ARG -cdrom "$ISO" -boot d \
    -drive file=disk.raw,format=raw,if=virtio \
    -netdev user,id=n0,hostfwd=tcp:127.0.0.1:18443-:8443,hostfwd=tcp:127.0.0.1:20809-:10809 \
    -device virtio-net-pci,netdev=n0 \
    -fw_cfg name=opt/oma/ca,file=ca.b64 -fw_cfg name=opt/oma/cert,file=cert.b64 \
    -fw_cfg name=opt/oma/key,file=key.b64 > console.log 2>&1 &
QEMU_PID=$!

NO_CERT=(curl -fsS --max-time 10 --resolve nbd-server:18443:127.0.0.1 --cacert ca-cert.pem)
CURL=("${NO_CERT[@]}" --cert client-cert.pem --key client-key.pem)
disks=""
for _ in $(seq 1 90); do
    disks=$("${CURL[@]}" https://nbd-server:18443/disks 2>/dev/null || true)
    [[ "$disks" == *'"port":10809'* ]] && break
    sleep 5
done
if [[ "$disks" != *'"port":10809'* ]]; then
    echo "FAIL: the helper never announced the disk"; tail -40 console.log; exit 1
fi
echo "Announced: $disks"

echo "=== Boot test: reading the export over TLS ==="
qemu-img convert -O raw \
    --object "tls-creds-x509,id=tls0,dir=$WORK_DIR,endpoint=client" \
    --image-opts "driver=nbd,host=127.0.0.1,port=20809,tls-creds=tls0,tls-hostname=nbd-server" \
    read.raw
cmp disk.raw read.raw || { echo "FAIL: the export differs from the disk"; exit 1; }
echo "Export matches the disk"

mkdir ca-only && cp ca-cert.pem ca-only/
if qemu-img info --object "tls-creds-x509,id=tls1,dir=$WORK_DIR/ca-only,endpoint=client" \
    --image-opts "driver=nbd,host=127.0.0.1,port=20809,tls-creds=tls1,tls-hostname=nbd-server" >/dev/null 2>&1; then
    echo "FAIL: the NBD server accepted a client without a certificate"; exit 1
fi

if "${NO_CERT[@]}" https://nbd-server:18443/disks >/dev/null 2>&1; then
    echo "FAIL: the helper answered a client without a certificate"; exit 1
fi
echo "=== Boot test passed ==="
