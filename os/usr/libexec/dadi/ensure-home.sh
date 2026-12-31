#!/bin/bash
# Lay out the owner's home and the dadi account's home on every boot (dadi-home.service) and when
# Nas creates the owner (dadi users set), adding only what is missing and putting back the modes below.
#
# The owner (DADI_OWNER=ankur, /etc/dadi/owner.env) has his tree as his home, DADI_OWNER_HOME
# (/var/home/ankur): the six home folders that Nas, SMB, terminals and file:// links serve, and his dotfiles.
# dadi, the agents' account, gets in through membership of the owner's group, which this grants. The top of the home is <owner>:<group> 2750 with no ACL: the group may enter and read but never
# create, rename or replace anything there, since a dotfile there (.bashrc, .gitconfig) runs as the owner,
# who has sudo. The six folders are 2775, setgid, with the default ACL
# g:<group>:rwX, so what either account makes inside them stays group-owned and writable by both whatever
# the umask. .trash (the explorer's) is the same plus the sticky bit, so dadi can trash into it but not
# rename or replace what the owner trashed. Before the owner account exists (a fresh install, until
# `dadi users set <owner>`) the home is root:dadi so Nas and its helpers can start. SSH keys live in
# /etc/ssh/authorized_keys.d, never in a home.
#
# This runs as root, and dadi's processes may be running beside it (its user services start at boot), so
# root never acts on a path dadi could have swapped for a link: it changes only the top of the owner's home and
# the folders named there, which dadi cannot create, rename or replace, never anything inside the six folders
# (Nas makes Inbox/Downloads itself, as dadi), and it seeds dadi's home as dadi.
#
# dadi's home is /var/home/dadi (0700 dadi:dadi), for its dotfiles, rootless Docker, toolchains, credentials
# and the helpers' cache (~/.cache/dadi-helpers, which Nas makes). Its shells start in the owner's home.
set -euo pipefail

SKEL=/etc/skel
DADI_HOME=/var/home/dadi
HOME_FOLDERS=(Inbox School Projects Documents Photos Videos)
# Nas's own folder at the top of the owner's home: the explorer's trash.
NAS_FOLDERS=(.trash)
OWNER="" OWNER_HOME=""
[ -f /etc/dadi/owner.env ] && . /etc/dadi/owner.env && OWNER="${DADI_OWNER:-}" OWNER_HOME="${DADI_OWNER_HOME:-}"
[ -n "$OWNER" ] && [ -n "$OWNER_HOME" ] || { echo "DADI_OWNER and DADI_OWNER_HOME must be set in /etc/dadi/owner.env" >&2; exit 1; }

# seed copies skel files missing from home $1, which only root or its owner can write, and gives what it copies to $2.
seed() {
  [ -d "$SKEL" ] || return 0
  local src dest
  while IFS= read -r -d '' src; do
    dest="$1/${src#"$SKEL"/}"
    if [ ! -e "$dest" ] && [ ! -L "$dest" ]; then
      cp -a "$src" "$dest"
      chown -R "$2" "$dest"
    fi
  done < <(find "$SKEL" -mindepth 1 -maxdepth 1 -print0)
}

# seed_dadi copies skel files missing from dadi's home as dadi itself, so a link dadi puts in the way is followed
# with dadi's rights and never root's. A copy that fails is dadi's own doing and does not stop the boot.
seed_dadi() {
  [ -d "$SKEL" ] || return 0
  local src dest
  while IFS= read -r -d '' src; do
    dest="$DADI_HOME/${src#"$SKEL"/}"
    if [ ! -e "$dest" ] && [ ! -L "$dest" ]; then
      setpriv --reuid=dadi --regid=dadi --init-groups cp -a --no-preserve=ownership "$src" "$dest" ||
        echo "ensure-home: could not seed $dest" >&2
    fi
  done < <(find "$SKEL" -mindepth 1 -maxdepth 1 -print0)
}

install -d -m 0700 -o dadi -g dadi "$DADI_HOME"
seed_dadi
chown dadi:dadi "$DADI_HOME"
chmod 0700 "$DADI_HOME"

# The tty1 console autologins dadi with no password. SSH is DenyUsers dadi.
if passwd -S dadi | awk '{exit !($2 == "L")}'; then
  passwd -d dadi
fi

user=root group=dadi
if getent passwd "$OWNER" >/dev/null; then
  user="$OWNER"
  group="$(id -gn "$OWNER")"
  id -nG dadi | tr ' ' '\n' | grep -qx "$group" || usermod -aG "$group" dadi
fi

# tree makes folder $1 of the owner's home (when missing), group-owned, setgid and with the default ACL;
# a folder Nas or an earlier boot made as root goes to the owner, and dadi's pre-owner grant is dropped.
tree() {
  if [ -L "$1" ]; then
    echo "ensure-home: $1 is a link, not a folder of the home; left alone" >&2
    return 0
  fi
  if [ ! -d "$1" ]; then
    install -d -o "$user" -g "$group" -m 2775 "$1"
    if selinuxenabled; then restorecon "$1"; fi
  fi
  if [ "$(stat -c %u "$1")" = 0 ]; then chown "$user" "$1"; fi
  chgrp "$group" "$1"
  chmod g+rwxs "$1"
  setfacl -m "g:$group:rwX,d:g:$group:rwX,d:m::rwX" "$1"
  if [ "$group" != dadi ]; then
    if getfacl -cp "$1" | grep -q '^group:dadi:'; then setfacl -x g:dadi "$1"; fi
    if getfacl -cp "$1" | grep -q '^default:group:dadi:'; then setfacl -x d:g:dadi "$1"; fi
  fi
}

if [ ! -d "$OWNER_HOME" ]; then
  install -d -o "$user" -g "$group" -m 2750 "$OWNER_HOME"
  if selinuxenabled; then restorecon "$OWNER_HOME"; fi
fi
setfacl -b "$OWNER_HOME"
chown "$user:$group" "$OWNER_HOME"
chmod 2750 "$OWNER_HOME"
if [ "$user" != root ] && [ "$(realpath -m "$(getent passwd "$OWNER" | cut -d: -f6)")" = "$(realpath -m "$OWNER_HOME")" ]; then
  seed "$OWNER_HOME" "$user:$group"
fi
for folder in "${HOME_FOLDERS[@]}" "${NAS_FOLDERS[@]}"; do
  tree "$OWNER_HOME/$folder"
done
chmod +t "$OWNER_HOME/.trash"
ln -sfn /etc/samba/dadi-share-home.conf /run/dadi-share.conf
