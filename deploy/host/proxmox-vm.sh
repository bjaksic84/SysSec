#!/usr/bin/env bash
# proxmox-vm.sh VMID STORAGE IP/PREFIX SSH_PUBKEY_FILE      (as root, on the Proxmox host)
#
# Makes the production VM "glas-prod": Debian 13 (the official genericcloud
# image, checked against Debian's SHA512SUMS), 2 vCPU, 4 GiB RAM, a 20 GiB
# disk, on the vmbr0 bridge with a static address in the LAN, and cloud-init
# user "bojan" with your Mac's SSH public key (no password).
#   ./proxmox-vm.sh 9100 local-lvm 192.168.100.50/24 /root/mac.pub
# STORAGE: a storage for VM disks (see: pvesm status). The gateway is this
# host's default gateway. Remove the VM later with: qm stop VMID; qm destroy VMID
set -Eeuo pipefail

vmid=${1:?usage: proxmox-vm.sh VMID STORAGE IP/PREFIX SSH_PUBKEY_FILE}
storage=${2:?usage}
ip=${3:?usage}
pubkey=${4:?usage}
base=https://cloud.debian.org/images/cloud/trixie/latest
img=debian-13-genericcloud-amd64.qcow2
dir=/var/lib/vz/template/glas
gw=$(ip -4 route show default | awk '{print $3; exit}')

[ -s "$pubkey" ] || {
	echo "no public key at $pubkey"
	exit 1
}
if qm status "$vmid" >/dev/null 2>&1; then
	echo "VM $vmid already exists"
	exit 1
fi

mkdir -p "$dir"
cd "$dir"
curl -fsSLO "$base/$img"
curl -fsSLO "$base/SHA512SUMS"
grep " $img\$" SHA512SUMS | sha512sum -c -

qm create "$vmid" --name glas-prod --ostype l26 --cpu host --cores 2 --memory 4096 \
	--net0 virtio,bridge=vmbr0 --scsihw virtio-scsi-pci --serial0 socket --vga serial0
qm set "$vmid" --scsi0 "$storage:0,import-from=$dir/$img"
qm resize "$vmid" scsi0 20G
qm set "$vmid" --ide2 "$storage:cloudinit" --boot order=scsi0
qm set "$vmid" --ciuser bojan --sshkeys "$pubkey" --ipconfig0 "ip=$ip,gw=$gw"
qm start "$vmid"
echo "glas-prod (VM $vmid) is starting at ${ip%/*}; in a minute: ssh bojan@${ip%/*}"
