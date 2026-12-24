#!/usr/bin/env bash
# Inside the nas image (CI nas-smoke): the shipped sshd, sudo, Samba, group and git policy parse and say what
# the box relies on. A throwaway host key and the AllowUsers drop-in Nas writes stand in for box state.
set -euo pipefail

fail() { echo "image-access: FAIL: $*" >&2; exit 1; }
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

ssh-keygen -q -t ed25519 -N '' -f "$work/host_key"
echo 'AllowUsers ankur' >/etc/ssh/sshd_config.d/20-dadi-allow.conf
mkdir -p /run/sshd
sshd -t -h "$work/host_key" || fail "sshd -t rejects the shipped config"
eff="$(sshd -T -h "$work/host_key" -C user=ankur,host=localhost,addr=127.0.0.1)"
for want in 'pubkeyauthentication yes' 'passwordauthentication yes' 'permitrootlogin no' 'authorizedkeysfile .ssh/authorized_keys'; do
  grep -qx "$want" <<<"$eff" || fail "sshd -T lacks '$want'"
done
grep -qE '^allowusers( .*)? ankur( |$)' <<<"$eff" || fail "sshd -T does not allow ankur"
grep -qE '^denyusers( .*)? dadi( |$)' <<<"$eff" || fail "sshd -T does not deny dadi"

visudo -c -q || fail "visudo -c"
grep -qx '%wheel ALL=(ALL) NOPASSWD: ALL' /etc/sudoers.d/dadi-wheel || fail "wheel NOPASSWD rule missing"

[ "$(getent group box | cut -d: -f3)" = 2000 ] || fail "group box is not gid 2000"
getent group box | cut -d: -f4 | tr , '\n' | grep -qx dadi || fail "dadi is not in group box"
id -nG dadi | tr ' ' '\n' | grep -qx box || fail "id dadi lacks box"
! sudo -n -l -U dadi 2>/dev/null | grep -q 'may run' || fail "dadi has sudo"

for share in box legacy; do
  ln -sfn "/etc/samba/dadi-share-$share.conf" /run/dadi-share.conf
  testparm -s --section-name=dadi /etc/samba/smb.conf >"$work/smb.$share" 2>/dev/null || fail "testparm rejects the $share share"
done
grep -q 'path = /var/home/box' "$work/smb.box" || fail "box share path"
grep -q 'force group = box' "$work/smb.box" || fail "box share force group"
! grep -q 'force user' "$work/smb.box" || fail "box share forces a user"
grep -q 'path = /var/home/dadi' "$work/smb.legacy" || fail "legacy share path"

[ "$(git config --system --get safe.directory)" = '/var/home/box/*' ] || fail "system safe.directory"
command -v setfacl >/dev/null || fail "setfacl missing (ensure-home.sh)"
bash -n /usr/libexec/dadi/ensure-home.sh || fail "ensure-home.sh does not parse"
sh -n /etc/profile.d/dadi-box.sh || fail "dadi-box.sh does not parse"
grep -qx 'DADI_OWNER=ankur' /etc/dadi/owner.env || fail "owner.env"
echo "image-access: ok"
