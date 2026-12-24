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

# ensure-home.sh through the box's three layouts: today's (folders in the dadi home), after the live
# move (folders in the box tree, compat symlinks in the dadi home), and a fresh disk.
rm -rf /var/home/box /var/home/dadi
mkdir -p /var/home/dadi/Inbox
/usr/libexec/dadi/ensure-home.sh >/dev/null
[ ! -e /var/home/box ] || fail "ensure-home made the box tree on the legacy layout"
[ "$(readlink /run/dadi-share.conf)" = /etc/samba/dadi-share-legacy.conf ] || fail "legacy layout does not get the legacy share"
[ "$(stat -c '%U %a' /var/home/dadi)" = 'dadi 700' ] || fail "legacy dadi home is not dadi 0700"

mkdir -m 2775 /var/home/box
chgrp box /var/home/box
mv /var/home/dadi/Inbox /var/home/box/Inbox
ln -s /var/home/box/Inbox /var/home/dadi/Inbox
/usr/libexec/dadi/ensure-home.sh >/dev/null
[ "$(stat -c '%U %G %a' /var/home/box)" = 'root box 2775' ] || fail "box tree is not root:box 2775"
for folder in Inbox School Projects Documents Photos Videos; do
  [ -d "/var/home/box/$folder" ] || fail "box tree lacks $folder"
done
[ "$(readlink /run/dadi-share.conf)" = /etc/samba/dadi-share-box.conf ] || fail "box layout does not get the box share"
[ "$(stat -c '%a' /var/home/dadi)" = 711 ] || fail "dadi home is not traversable for the compat symlinks"
runuser -u dadi -- sh -c 'umask 022; mkdir /var/home/box/School/course; touch /var/home/box/School/course/notes.md'
[ "$(stat -c '%G' /var/home/box/School/course/notes.md)" = box ] || fail "a file dadi makes in the tree is not group box"
getfacl -cp /var/home/box/School/course/notes.md | grep -qx 'mask::rw-' || fail "a file dadi makes in the tree is not group-writable under umask 022"
[ "$(stat -c '%a' /var/home/box/School/course)" = 2775 ] || fail "a folder dadi makes in the tree is not 2775"

rm -rf /var/home/box /var/home/dadi
/usr/libexec/dadi/ensure-home.sh >/dev/null
[ -d /var/home/box/Inbox ] && [ ! -e /var/home/dadi/Inbox ] || fail "a fresh disk does not get the box tree"
echo "image-access: ok"
