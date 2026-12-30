#!/usr/bin/env bash
#
# Build the deep-inspection helper ISO: a tiny Alpine that boots into RAM,
# reads this run's TLS material from guestinfo, and serves every attached disk
# read-only over NBD with mutual TLS. Serving is forklift's nbd-orchestrator
# with nbdkit from CentOS Stream 9, the same guest service MTV's copy
# appliance runs.
#
# The whole root filesystem is the initramfs, so nothing is ever written to a
# disk and the kernel and its modules come from the same apk install.
#
# Prerequisites: root, curl, cpio, gzip, genisoimage or mkisofs, and dnf with
#   the CentOS Stream 9 BaseOS + AppStream repos (see agent/Containerfile).
# Input:  NBD_ORCHESTRATOR  static linux/amd64 build of
#                           github.com/kubev2v/forklift/cmd/nbd-orchestrator
# Output: $HELPER_OUTPUT_DIR/inspection-helper.iso (not gzipped: its initrd already is)
#
# Boot test (scripts/test-inspection-helper-iso.sh) unless SKIP_BOOT_TEST=1.
#

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
OUTPUT_DIR="${HELPER_OUTPUT_DIR:-$REPO_ROOT/pkg/vmware/assets}"
ORCHESTRATOR="${NBD_ORCHESTRATOR:?set NBD_ORCHESTRATOR to a linux/amd64 nbd-orchestrator binary}"
WORK_DIR=$(mktemp -d)
trap 'umount "$WORK_DIR/root/proc" 2>/dev/null || true; rm -rf "$WORK_DIR"' EXIT

ALPINE_VERSION="3.21"
MIRROR="https://dl-cdn.alpinelinux.org/alpine/v${ALPINE_VERSION}"
ROOT="$WORK_DIR/root"
NBDKIT_ROOT="/opt/oma-helper/root"
ISO_DIR="$WORK_DIR/iso"

MKISO=$(command -v genisoimage || command -v mkisofs || true)
for cmd in curl cpio gzip dnf "$MKISO"; do
    command -v "$cmd" &>/dev/null || { echo "ERROR: ${cmd:-genisoimage or mkisofs} required"; exit 1; }
done
[[ $(id -u) == 0 ]] || { echo "ERROR: run as root (apk and dnf install into a root)"; exit 1; }

# ── Step 1: Alpine root ──────────────────────────────────────
echo "=== Step 1: Installing Alpine ${ALPINE_VERSION} into the root ==="
pkg=$(curl -fsSL "$MIRROR/main/x86_64/" | grep -oE '"apk-tools-static-[0-9][^"]+\.apk"' | tr -d '"' | head -1)
curl -fsSL "$MIRROR/main/x86_64/$pkg" | tar -xz -C "$WORK_DIR" sbin/apk.static 2>/dev/null
# Package scripts run chrooted. Under emulation (Rosetta) they need /proc;
# native builds don't, and unprivileged ones can't mount it.
mkdir -p "$ROOT/proc"
mount -t proc proc "$ROOT/proc" 2>/dev/null || true
APK=("$WORK_DIR/sbin/apk.static" --root "$ROOT" --arch x86_64 --no-cache
     -X "$MIRROR/main" -X "$MIRROR/community")
# Only the keys come over plain HTTPS; every other package is verified with them.
"${APK[@]}" --initdb --allow-untrusted add alpine-keys
# eudev provides scsi_id, which nbd-orchestrator uses to read each disk's WWID.
"${APK[@]}" add alpine-base linux-virt eudev lsblk open-vm-tools open-vm-tools-guestinfo
"${APK[@]}" fetch -o "$WORK_DIR" syslinux

# ── Step 2: nbdkit from CentOS Stream 9 ──────────────────────
echo ""
echo "=== Step 2: Installing nbdkit into ${NBDKIT_ROOT} ==="
dnf install -y --installroot="$ROOT$NBDKIT_ROOT" --releasever=9 --nodocs \
    --setopt=install_weak_deps=False nbdkit-server nbdkit-basic-plugins
dnf --installroot="$ROOT$NBDKIT_ROOT" clean all
rm -rf "$ROOT$NBDKIT_ROOT"/{var/cache,var/lib/dnf,var/lib/rpm,var/log,usr/share/{doc,man,info,locale}}

# Forklift's loader wrapper (bake-appliance-tarball.sh). Alpine has no
# /etc/crypto-policies, so point gnutls at the root's policy or every TLS
# session fails with "failed to set TLS session priority".
cat > "$ROOT/usr/local/bin/nbdkit" << EOF
#!/bin/sh
root=$NBDKIT_ROOT
export GNUTLS_SYSTEM_PRIORITY_FILE="\$root/usr/share/crypto-policies/DEFAULT/gnutls.txt"
exec "\$root/usr/lib64/ld-linux-x86-64.so.2" --library-path "\$root/usr/lib64" "\$root/usr/sbin/nbdkit" "\$@"
EOF
chmod 755 "$ROOT/usr/local/bin/nbdkit"
# nbdkit resolves the short plugin name "file" in its compiled-in plugin dir.
plugin=/usr/lib64/nbdkit/plugins/nbdkit-file-plugin.so
test -f "$ROOT$NBDKIT_ROOT$plugin"
mkdir -p "$ROOT$(dirname "$plugin")"
ln -s "$NBDKIT_ROOT$plugin" "$ROOT$plugin"

install -m 755 "$ORCHESTRATOR" "$ROOT/usr/local/bin/nbd-orchestrator"

# ── Step 3: Boot configuration ───────────────────────────────
echo ""
echo "=== Step 3: Configuring the root ==="
echo "oma-helper" > "$ROOT/etc/hostname"
cat > "$ROOT/etc/network/interfaces" << 'EOF'
auto lo
iface lo inet loopback

auto eth0
iface eth0 inet dhcp
EOF
# Nobody logs in: the console is reachable by anyone who can open it in vCenter.
sed -i 's/^root:[^:]*:/root:*:/' "$ROOT/etc/shadow"

# VMware Tools reports the IP to vCenter on its guestinfo poll (default 30 s),
# and the agent waits on that IP. Edit the [guestinfo] section in place.
sed -i '/^\[guestinfo\]/,/^\[/ s/^#poll-interval=30$/poll-interval=5/' "$ROOT/etc/vmware-tools/tools.conf"
grep -q '^poll-interval=5$' "$ROOT/etc/vmware-tools/tools.conf" ||
    echo "WARNING: tools.conf layout changed; the helper reports its IP on the default 30 s poll" >&2

cat > "$ROOT/etc/local.d/oma-helper.start" << 'EOF'
#!/bin/sh
# Install this run's TLS material from guestinfo, then serve every attached disk.
# Nobody can log in, so everything goes to the console (vSphere's, or serial).
exec > /dev/console 2>&1
certs=/etc/pki/nbd
get() {
    vmware-rpctool "info-get guestinfo.oma.$1" 2>/dev/null && return
    # Boot test under qemu passes the same values with -fw_cfg.
    modprobe qemu_fw_cfg 2>/dev/null
    cat "/sys/firmware/qemu_fw_cfg/by_name/opt/oma/$1/raw" 2>/dev/null
}
umask 077
mkdir -p "$certs"
(
# The agent sends these once the helper has an IP, which the server certificate names.
# The agent gives up on a helper about 8 min after creating it (helperIPTimeout plus
# exportWaitLimit in pkg/vmware), so after about 10 min nobody is coming.
echo "oma-helper: waiting for TLS material from guestinfo.oma.{ca,cert,key}"
waited=0
until ca=$(get ca) && cert=$(get cert) && key=$(get key) &&
    [ -n "$ca" ] && [ -n "$cert" ] && [ -n "$key" ]; do
    if [ "$waited" -ge 600 ]; then
        echo "oma-helper: FATAL: no TLS material after ${waited}s; not serving disks"
        exit 1
    fi
    [ "$waited" -gt 0 ] && [ $((waited % 30)) -eq 0 ] &&
        echo "oma-helper: still waiting for TLS material (${waited}s)"
    sleep 1
    waited=$((waited + 1))
done
if ! { echo "$ca" | base64 -d > "$certs/ca-cert.pem" &&
    echo "$cert" | base64 -d > "$certs/server-cert.pem" &&
    echo "$key" | base64 -d > "$certs/server-key.pem"; }; then
    echo "oma-helper: FATAL: TLS material in guestinfo.oma.* is not valid base64"
    exit 1
fi
vmware-rpctool "info-set guestinfo.oma.key ''" >/dev/null 2>&1
echo "oma-helper: TLS material installed; serving disks"
while :; do
    /usr/local/bin/nbd-orchestrator -certs-dir="$certs" -tls=true
    sleep 2
done
) &
EOF
chmod 755 "$ROOT/etc/local.d/oma-helper.start"

enable() { local level=$1; shift; for svc; do ln -sf "/etc/init.d/$svc" "$ROOT/etc/runlevels/$level/"; done; }
enable sysinit devfs dmesg udev udev-trigger udev-settle
enable boot modules sysctl hostname bootmisc syslog networking
enable default open-vm-tools local
enable shutdown killprocs mount-ro savecache

# The root is the initramfs: the kernel runs /init and needs a console node.
umount "$ROOT/proc" 2>/dev/null || true
ln -sf /sbin/init "$ROOT/init"
mknod -m 600 "$ROOT/dev/console" c 5 1 2>/dev/null || true

# ── Step 4: ISO ──────────────────────────────────────────────
echo ""
echo "=== Step 4: Building the ISO ==="
mkdir -p "$ISO_DIR/boot" "$ISO_DIR/isolinux" "$WORK_DIR/syslinux"
mv "$ROOT/boot/vmlinuz-virt" "$ISO_DIR/boot/vmlinuz"
rm -rf "$ROOT/boot"
tar -xzf "$WORK_DIR"/syslinux-*.apk -C "$WORK_DIR/syslinux" usr/share/syslinux 2>/dev/null
cp "$WORK_DIR/syslinux/usr/share/syslinux/"{isolinux.bin,ldlinux.c32} "$ISO_DIR/isolinux/"
# net.ifnames=0 keeps eth0, which /etc/network/interfaces names.
cat > "$ISO_DIR/isolinux/isolinux.cfg" << 'EOF'
DEFAULT helper
PROMPT 0
TIMEOUT 1
LABEL helper
  KERNEL /boot/vmlinuz
  INITRD /boot/initrd.gz
  APPEND console=tty0 console=ttyS0 net.ifnames=0 quiet
EOF
# Prune /proc's contents in case the umount above failed; keep the mountpoint.
(cd "$ROOT" && find . -path './proc/*' -prune -o -print | cpio -o -H newc --quiet | gzip -9) > "$ISO_DIR/boot/initrd.gz"
mkdir -p "$OUTPUT_DIR"
"$MKISO" -quiet -o "$OUTPUT_DIR/inspection-helper.iso" -V OMA_HELPER -J -R \
    -b isolinux/isolinux.bin -c isolinux/boot.cat \
    -no-emul-boot -boot-load-size 4 -boot-info-table "$ISO_DIR"
echo "Output: $OUTPUT_DIR/inspection-helper.iso ($(du -h "$OUTPUT_DIR/inspection-helper.iso" | cut -f1))"

if [[ "${SKIP_BOOT_TEST:-}" != "1" ]]; then
    bash "$SCRIPT_DIR/test-inspection-helper-iso.sh" "$OUTPUT_DIR/inspection-helper.iso"
fi
