#!/bin/bash
# Lay out the owner's home and the dadi account's state folder on every boot (dadi-home.service) and when
# Nas creates the owner (dadi users set), adding only what is missing and putting back the modes below.
#
# The owner (DADI_OWNER, /etc/dadi/owner.env) is a person whose home, DADI_OWNER_HOME (/var/home/<name>),
# is their tree: the six home folders that Nas, SMB, terminals and file:// links serve, and their dotfiles.
# dadi, the agents' account, is a guest: access is membership of the owner's private group, which this
# grants. The top of the home is <owner>:<group> 2750 with no ACL: the group may enter and read but never
# create, rename or replace anything there, since a dotfile there (.bashrc, .gitconfig) runs as the owner,
# who has sudo. The six folders (and Inbox/Downloads inside) are 2775, setgid, with the default ACL
# g:<group>:rwX, so what either account makes inside them stays group-owned and writable by both whatever
# the umask. .trash (the explorer's) is the same plus the sticky bit, so a guest can trash into it but not
# rename or replace what the owner trashed. Before the owner account exists (a fresh install, until
# `dadi users set <owner>`) the home is root:dadi so Nas and its helpers can start. SSH keys live in
# /etc/ssh/authorized_keys.d, never in a home.
#
# dadi has no home under /var/home: its home is DADI_STATE (/var/lib/dadi-agent, 0700) on the system
# disk, for its dotfiles, rootless Docker, toolchains, credentials and the helpers' cache
# (~/.cache/dadi-helpers, which Nas makes).
set -euo pipefail

SKEL=/etc/skel
DADI_STATE=/var/lib/dadi-agent
HOME_FOLDERS=(Inbox School Projects Documents Photos Videos)
# Nas's own folders in the owner's home: the browser helper's downloads, the explorer's trash.
NAS_FOLDERS=(Inbox/Downloads .trash)
OWNER="" OWNER_HOME=""
[ -f /etc/dadi/owner.env ] && . /etc/dadi/owner.env && OWNER="${DADI_OWNER:-}" OWNER_HOME="${DADI_OWNER_HOME:-}"
[ -n "$OWNER" ] && [ -n "$OWNER_HOME" ] || { echo "DADI_OWNER and DADI_OWNER_HOME must be set in /etc/dadi/owner.env" >&2; exit 1; }
# BRIDGE: the communal tree of the layout before per-person homes, served while it still holds the six
# folders (until the live move in workspace-ide-spec-2026-12-24/migration-plan.md, "Per-person homes").
# Removal step: once no box has /var/home/box, delete LEGACY_TREE and its branch below,
# /etc/samba/dadi-share-box.conf, DADI_LEGACY_TREE in nas.service and Nas's legacyTree.
LEGACY_TREE=/var/home/box

# seed copies skel files missing from home $1 and gives what it copies to $2.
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

install -d -m 0700 -o dadi -g dadi "$DADI_STATE"
seed "$DADI_STATE" dadi:dadi
chown dadi:dadi "$DADI_STATE"
chmod 0700 "$DADI_STATE"

# The tty1 console autologins dadi with no password. SSH is DenyUsers dadi.
if passwd -S dadi | awk '{exit !($2 == "L")}'; then
  passwd -d dadi
fi

if [ -d "$LEGACY_TREE/Inbox" ] && [ ! -L "$LEGACY_TREE/Inbox" ]; then
  ln -sfn /etc/samba/dadi-share-box.conf /run/dadi-share.conf
  echo "the six folders are still in $LEGACY_TREE; $OWNER_HOME is left as it is until the live move (code=legacy_tree_served)"
  exit 0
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
