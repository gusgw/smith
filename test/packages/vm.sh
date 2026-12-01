#!/bin/bash
# Fresh test machines for the packages and the installation tests, each a
# layer over its distribution's cloud image, checked against the published
# checksum, set up by cloud-init from files served on the host's loopback, and
# reached by ssh on 127.0.0.1 with a key of its own. Run as yourself on a
# machine with QEMU and KVM:
#
#   test/packages/vm.sh DISTRO start|ssh [COMMAND]|copy FILE|stop|destroy
#
# DISTRO is arch, debian, ubuntu or fedora. Everything is kept under
# $VMS (~/.cache/test-vms unless set); destroy removes the machine but
# keeps the downloaded image.
set -euo pipefail
distro=${1:?DISTRO}
action=${2:?ACTION}
shift 2
VMS=${VMS:-$HOME/.cache/test-vms}
case $distro in
arch)
    url=https://geo.mirror.pkgbuild.com/images/latest/Arch-Linux-x86_64-cloudimg.qcow2
    sums=https://geo.mirror.pkgbuild.com/images/latest/Arch-Linux-x86_64-cloudimg.qcow2.SHA256 sum=sha256sum
    port=2234 admin=wheel ;;
debian)
    url=https://cloud.debian.org/images/cloud/trixie/latest/debian-13-genericcloud-amd64.qcow2
    sums=https://cloud.debian.org/images/cloud/trixie/latest/SHA512SUMS sum=sha512sum
    port=2231 admin=sudo ;;
ubuntu)
    url=https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img
    sums=https://cloud-images.ubuntu.com/noble/current/SHA256SUMS sum=sha256sum
    port=2232 admin=sudo ;;
fedora)
    url=https://dl.fedoraproject.org/pub/fedora/linux/releases/45/Cloud/x86_64/images/Fedora-Cloud-Base-Generic-45-1.4.x86_64.qcow2
    sums=https://dl.fedoraproject.org/pub/fedora/linux/releases/45/Cloud/x86_64/images/Fedora-Cloud-45-1.4-x86_64-CHECKSUM sum=sha256sum
    port=2233 admin=wheel ;;
*) echo "DISTRO is arch, debian, ubuntu or fedora" >&2; exit 2 ;;
esac
seedport=$((port + 45000))
image=$VMS/images/$(basename "$url")
dir=$VMS/$distro
ssh_vm() { ssh -q -i "$dir/id_vm" -o UserKnownHostsFile="$dir/known_hosts" -o StrictHostKeyChecking=accept-new \
    -o ConnectTimeout=5 -p "$port" tester@127.0.0.1 "$@"; }

case $action in
start)
    mkdir -p "$VMS/images" "$dir/seed"
    if [ ! -f "$image" ]; then
        curl -fsSL -o "$image.part" "$url"
        want=$(curl -fsSL "$sums" | grep -E "[ *(]$(basename "$url")\)?( |$)" | grep -oE '[0-9a-f]{64,128}' | head -1)
        got=$($sum "$image.part" | cut -d' ' -f1)
        [ -n "$want" ] && [ "$want" = "$got" ] || { echo "the image's checksum does not match" >&2; rm -f "$image.part"; exit 1; }
        mv "$image.part" "$image"
    fi
    cd "$dir"
    [ -f id_vm ] || ssh-keygen -q -t ed25519 -N '' -C "test-$distro" -f id_vm
    [ -f disk.qcow2 ] || qemu-img create -q -f qcow2 -b "$image" -F qcow2 disk.qcow2 16G
    printf 'instance-id: test-%s-1\nlocal-hostname: test-%s\n' "$distro" "$distro" > seed/meta-data
    cat > seed/user-data <<UD
#cloud-config
users:
  - name: tester
    groups: [$admin]
    sudo: "ALL=(ALL) NOPASSWD:ALL"
    shell: /bin/bash
    ssh_authorized_keys: [$(cat id_vm.pub)]
UD
    if [ -f vm.pid ] && kill -0 "$(cat vm.pid)" 2>/dev/null; then echo "already running"; exit 0; fi
    [ -f seed.pid ] && kill "$(cat seed.pid)" 2>/dev/null || true
    nohup python3 -m http.server "$seedport" --bind 127.0.0.1 --directory seed > seed.log 2>&1 &
    echo $! > seed.pid
    qemu-system-x86_64 -name "test-$distro" -enable-kvm -cpu host -m 2048 -smp 2 \
        -drive file=disk.qcow2,if=virtio -netdev user,id=n0,hostfwd=tcp:127.0.0.1:$port-:22 \
        -device virtio-net-pci,netdev=n0 -smbios "type=1,serial=ds=nocloud;s=http://10.0.2.2:$seedport/" \
        -display none -serial file:serial.log -daemonize -pidfile vm.pid
    for _ in $(seq 60); do ssh_vm true 2>/dev/null && { echo "test-$distro is up on port $port"; exit 0; }; sleep 5; done
    echo "test-$distro did not answer ssh within five minutes; see $dir/serial.log" >&2; exit 1 ;;
ssh) ssh_vm "$@" ;;
copy) scp -q -i "$dir/id_vm" -o UserKnownHostsFile="$dir/known_hosts" -P "$port" "$@" tester@127.0.0.1: ;;
stop)
    cd "$dir"
    [ -f vm.pid ] && kill "$(cat vm.pid)" 2>/dev/null || true
    [ -f seed.pid ] && kill "$(cat seed.pid)" 2>/dev/null || true
    rm -f vm.pid seed.pid ;;
destroy)
    "$0" "$distro" stop
    rm -rf "$dir" ;;
*) echo "ACTION is start, ssh, copy, stop or destroy" >&2; exit 2 ;;
esac
