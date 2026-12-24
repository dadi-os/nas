#!/bin/bash
# Make the box tree and the dadi account's private home on every boot, adding only what is missing.
# The box tree (/var/home/box, root:box 2775, default ACL group box rwX) holds the six home folders
# and is what Nas, SMB, terminals and file:// links serve. Each account keeps its own home for its
# dotfiles (keys, tokens, history, toolchains); no user content lives there.
# SSH admins are created with `dadi users set`.
set -euo pipefail

SKEL=/etc/skel
BOX=/var/home/box
DADI_HOME=/var/home/dadi
HOME_FOLDERS=(Inbox School Projects Documents Photos Videos)

mkdir -p "$DADI_HOME"
if [ -d "$SKEL" ]; then
  while IFS= read -r -d '' src; do
    rel="${src#"$SKEL"/}"
    dest="$DADI_HOME/$rel"
    if [ -d "$src" ]; then
      mkdir -p "$dest"
      chown dadi:dadi "$dest"
    elif [ ! -e "$dest" ] && [ ! -L "$dest" ]; then
      mkdir -p "$(dirname "$dest")"
      cp -a "$src" "$dest"
      chown dadi:dadi "$dest"
    fi
  done < <(find "$SKEL" -mindepth 1 -print0)
fi
chown dadi:dadi "$DADI_HOME"
chmod 0700 "$DADI_HOME"

# The tty1 console autologins dadi with no password. SSH is DenyUsers dadi.
if passwd -S dadi | awk '{exit !($2 == "L")}'; then
  passwd -d dadi
fi

# BRIDGE: a box whose six folders still sit in the dadi home (the layout before the box tree) keeps
# that layout and its [dadi] share as dadi until the live move in
# workspace-ide-spec-2026-12-24/migration-plan.md ("Box identity: communal tree") creates $BOX.
# Removal step: once no box has a real $DADI_HOME/Inbox folder, delete this branch,
# /etc/samba/dadi-share-legacy.conf and the include indirection in smb.conf.
if [ ! -e "$BOX" ] && [ -d "$DADI_HOME/Inbox" ] && [ ! -L "$DADI_HOME/Inbox" ]; then
  for folder in "${HOME_FOLDERS[@]}"; do
    mkdir -p "$DADI_HOME/$folder"
    chown dadi:dadi "$DADI_HOME/$folder"
  done
  ln -sfn /etc/samba/dadi-share-legacy.conf /run/dadi-share.conf
  echo "box tree $BOX is missing and $DADI_HOME holds the home folders; serving the legacy layout (code=box_tree_missing)"
  exit 0
fi

mkdir -p "$BOX"
chown root:box "$BOX"
chmod 2775 "$BOX"
setfacl -m g:box:rwX,d:g:box:rwX,d:m::rwX "$BOX"
for folder in "${HOME_FOLDERS[@]}"; do
  if [ ! -e "$BOX/$folder" ]; then
    mkdir "$BOX/$folder"
    chgrp box "$BOX/$folder"
    chmod 2775 "$BOX/$folder"
  fi
done
ln -sfn /etc/samba/dadi-share-box.conf /run/dadi-share.conf

# BRIDGE: after the live move, links stored as file:///var/home/dadi/<folder>/... reach the box tree
# through symlinks in the dadi home, which the owner's /fs and shells must pass through (traverse
# only: nothing in the dadi home is listable). Removal step: when the migration plan removes those
# symlinks, delete this block.
if [ -L "$DADI_HOME/Inbox" ]; then
  chmod 0711 "$DADI_HOME"
fi
