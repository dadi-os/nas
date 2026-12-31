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
for want in 'pubkeyauthentication yes' 'passwordauthentication yes' 'permitrootlogin no' 'strictmodes yes' 'authorizedkeysfile /etc/ssh/authorized_keys.d/%u .ssh/authorized_keys'; do
  grep -qx "$want" <<<"$eff" || fail "sshd -T lacks '$want'"
done
grep -qE '^allowusers( .*)? ankur( |$)' <<<"$eff" || fail "sshd -T does not allow ankur"
grep -qE '^denyusers( .*)? dadi( |$)' <<<"$eff" || fail "sshd -T does not deny dadi"

visudo -c -q || fail "visudo -c"
grep -qx '%wheel ALL=(ALL) NOPASSWD: ALL' /etc/sudoers.d/dadi-wheel || fail "wheel NOPASSWD rule missing"

! getent group box >/dev/null || fail "group box still exists"
[ "$(getent passwd dadi | cut -d: -f6)" = /var/home/dadi ] || fail "dadi's home is not /var/home/dadi"
systemd-tmpfiles --create --prefix=/etc/ssh/authorized_keys.d
[ "$(stat -c '%U %G %a' /etc/ssh/authorized_keys.d)" = 'root root 755' ] || fail "authorized_keys.d is not root:root 0755"
dadi_sudo="$(sudo -n -l -U dadi 2>/dev/null || true)"
! grep -q 'may run' <<<"$dadi_sudo" || fail "dadi has sudo"

ln -sfn /etc/samba/dadi-share-home.conf /run/dadi-share.conf
testparm -s --section-name=dadi /etc/samba/smb.conf >"$work/smb.home" 2>/dev/null || fail "testparm rejects the home share"
[ ! -e /etc/samba/dadi-share-box.conf ] || fail "the communal tree's share is back"
grep -q 'path = /var/home/ankur' "$work/smb.home" || fail "home share path"
grep -q 'force group = ankur' "$work/smb.home" || fail "home share force group"
! grep -q 'force user' "$work/smb.home" || fail "home share forces a user"

[ "$(git config --system --get safe.directory)" = '/var/home/ankur/*' ] || fail "system safe.directory"
command -v setfacl >/dev/null || fail "setfacl missing (ensure-home.sh)"
[ ! -e /etc/profile.d/dadi-box.sh ] || fail "the login cd hack is back"
grep -qx 'DADI_OWNER=ankur' /etc/dadi/owner.env || fail "owner.env owner"
grep -qx 'DADI_OWNER_HOME=/var/home/ankur' /etc/dadi/owner.env || fail "owner.env home"

# ensure-home.sh through the box's layouts: a fresh disk before the owner account exists, and after
# `dadi users set ankur`.
mkdir -p /var/lib/dadi
rm -rf /var/home/box /var/home/ankur /var/home/dadi
/usr/libexec/dadi/ensure-home.sh >/dev/null
[ "$(stat -c '%U %G %a' /var/home/dadi)" = 'dadi dadi 700' ] || fail "dadi's home is not dadi 0700"
[ -f /var/home/dadi/.bashrc ] || fail "dadi's home is not seeded"
[ ! -e /var/home/box ] || fail "ensure-home made /var/home/box"
[ "$(stat -c '%U %G %a' /var/home/ankur)" = 'root dadi 2750' ] || fail "before the owner exists the home is not root:dadi 2750"
for folder in Inbox School Projects Documents Photos Videos .trash; do
  [ -d "/var/home/ankur/$folder" ] || fail "the owner's home lacks $folder"
done
[ "$(stat -c '%U' /var/home/dadi/.bashrc)" = dadi ] || fail "dadi's seeded files are not dadi's"
[ "$(readlink /run/dadi-share.conf)" = /etc/samba/dadi-share-home.conf ] || fail "the owner's home does not get the home share"

useradd --create-home --groups wheel --shell /bin/bash ankur 2>/dev/null
/usr/libexec/dadi/ensure-home.sh >/dev/null
/usr/libexec/dadi/ensure-home.sh >/dev/null
[ "$(stat -c '%U %G %a' /var/home/ankur)" = 'ankur ankur 2750' ] || fail "the owner's home is not ankur:ankur 2750"
[ -z "$(getfacl -cps /var/home/ankur)" ] || fail "the top of the owner's home has an ACL"
[ ! -e /var/home/ankur/.cache ] || fail "ensure-home made .cache in the owner's home"
[ "$(stat -c '%a' /var/home/ankur/.trash)" = 3775 ] || fail ".trash is not 3775"
[ "$(stat -c '%U %G' /var/home/ankur/School)" = 'ankur ankur' ] || fail "School did not go to the owner"
[ -f /var/home/ankur/.bashrc ] || fail "the owner's home is not seeded from skel"
id -nG dadi | tr ' ' '\n' | grep -qx ankur || fail "dadi was not granted the owner's group"
! getfacl -cp /var/home/ankur/School | grep -q 'group:dadi:' || fail "dadi's pre-owner grant is left on School"
runuser -u dadi -- sh -c 'umask 022; mkdir /var/home/ankur/School/course; touch /var/home/ankur/School/course/notes.md'
[ "$(stat -c '%G' /var/home/ankur/School/course/notes.md)" = ankur ] || fail "a file dadi makes is not group ankur"
getfacl -cp /var/home/ankur/School/course/notes.md | grep -qx 'mask::rw-' || fail "a file dadi makes is not group-writable under umask 022"
[ "$(stat -c '%a' /var/home/ankur/School/course)" = 2775 ] || fail "a folder dadi makes is not 2775"
runuser -u ankur -- sh -c 'umask 022; echo more >> /var/home/ankur/School/course/notes.md; touch /var/home/ankur/School/mine.md'
runuser -u dadi -- sh -c 'echo edit >> /var/home/ankur/School/mine.md' || fail "dadi cannot edit what the owner made"
# The top of the home is the owner's alone to change: dadi may not create, rename or replace anything there.
! runuser -u dadi -- sh -c 'echo x > /var/home/ankur/.probe-rc' 2>/dev/null || fail "dadi created a dotfile at the top of the owner's home"
runuser -u ankur -- sh -c 'umask 022; echo x > /var/home/ankur/.probe-rc' || fail "the owner cannot create at the top of his home"
! runuser -u dadi -- sh -c 'echo x >> /var/home/ankur/.probe-rc' 2>/dev/null || fail "dadi can write a new dotfile of the owner"
! runuser -u dadi -- sh -c 'mv /var/home/ankur/.bashrc /var/home/ankur/.bashrc.x' 2>/dev/null || fail "dadi renamed the owner's .bashrc"
! runuser -u dadi -- sh -c 'mkdir /var/home/ankur/.probe-dir' 2>/dev/null || fail "dadi made a folder at the top of the owner's home"
! runuser -u dadi -- sh -c 'mv /var/home/ankur/School /var/home/ankur/School.x' 2>/dev/null || fail "dadi renamed a home folder"
runuser -u ankur -- sh -c 'umask 022; echo mine > /var/home/ankur/.trash/trashed.md'
! runuser -u dadi -- sh -c 'mv /var/home/ankur/.trash/trashed.md /var/home/ankur/.trash/other.md' 2>/dev/null || fail "dadi renamed what the owner trashed"
runuser -u dadi -- sh -c 'touch /var/home/ankur/.trash/by-dadi.md' || fail "dadi cannot trash into .trash"
# Root never acts through a link dadi can place: not inside the six folders (Nas makes Inbox/Downloads as dadi), nor
# when seeding dadi's home.
runuser -u dadi -- sh -c 'mkdir /var/home/ankur/Inbox/Downloads' || fail "dadi cannot make Inbox/Downloads"
[ "$(stat -c '%G %a' /var/home/ankur/Inbox/Downloads)" = 'ankur 2775' ] || fail "Inbox/Downloads made by dadi is not ankur 2775"
mkdir -m 0755 /run/ensure-home-probe
runuser -u dadi -- sh -c 'rmdir /var/home/ankur/Inbox/Downloads && ln -s /run/ensure-home-probe /var/home/ankur/Inbox/Downloads && rm /var/home/dadi/.bashrc && ln -s /run/ensure-home-probe/rc /var/home/dadi/.bashrc'
/usr/libexec/dadi/ensure-home.sh >/dev/null 2>&1
[ "$(stat -c '%U %G %a' /run/ensure-home-probe)" = 'root root 755' ] || fail "ensure-home changed a folder through dadi's link"
[ ! -e /run/ensure-home-probe/rc ] || fail "ensure-home wrote through dadi's link as root"
echo "image-access: ok"
