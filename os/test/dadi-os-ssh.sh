#!/usr/bin/env bash
# The owner-access part of the post-upgrade health check (dadi-os ssh-check) against stubbed sshd, ss,
# systemctl, getent, visudo and sudo and a real key file tree, so each failure has its stable name and no
# key material is ever printed.
set -euo pipefail

root="$(cd "$(dirname "$0")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
stubs="$work/bin"
home="$work/home"
mkdir -p "$stubs" "$home/.ssh"
chmod 700 "$home" "$home/.ssh"
key='ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIKEYMATERIALNEVERPRINTED test'
printf '%s\n' "$key" >"$home/.ssh/authorized_keys"
chmod 600 "$home/.ssh/authorized_keys"
echo 'DADI_OWNER=ankur' >"$work/owner.env"

stub() { printf '#!/usr/bin/env bash\n%s\n' "$2" >"$stubs/$1"; chmod +x "$stubs/$1"; }
stub getent "[ \"\$2\" = ankur ] && echo \"ankur:x:$(id -u):$(id -g)::$home:/bin/bash\""
stub systemctl 'exit "$(cat '"$work"'/systemctl 2>/dev/null || echo 0)"'
stub ss 'cat '"$work"'/ss'
stub sshd 'cat '"$work"'/sshd_t'
stub visudo 'exit 0'
stub sudo 'cat '"$work"'/sudo_l'

healthy() {
  printf 'pubkeyauthentication yes\npermitrootlogin no\nallowusers ankur\ndenyusers dadi\ndenyusers setup\nauthorizedkeysfile .ssh/authorized_keys\n' >"$work/sshd_t"
  echo 'LISTEN 0 128 0.0.0.0:22 0.0.0.0:*' >"$work/ss"
  printf 'User ankur may run the following commands on os:\n    (ALL) ALL\n    (ALL) NOPASSWD: ALL\n' >"$work/sudo_l"
  rm -f "$work/systemctl"
  chmod 700 "$home" "$home/.ssh"
  printf '%s\n' "$key" >"$home/.ssh/authorized_keys"
  chmod 600 "$home/.ssh/authorized_keys"
}

fails=0
expect() {
  local name="$1" want="$2" got
  got="$(PATH="$stubs:$PATH" DADI_OWNER_ENV="$work/owner.env" bash "$root/os/usr/bin/dadi-os" ssh-check 2>"$work/stderr")"
  if [ "$got" != "$want" ]; then
    echo "FAIL $name: got [$got], want [$want]" >&2
    fails=1
  fi
  if grep -q KEYMATERIAL <<<"$got$(cat "$work/stderr")"; then
    echo "FAIL $name: key material printed" >&2
    fails=1
  fi
  healthy
}

healthy
expect healthy ""
sed -i.bak 's/pubkeyauthentication yes/pubkeyauthentication no/' "$work/sshd_t"
expect pubkey_off ssh_pubkey_disabled
sed -i.bak '/allowusers/d' "$work/sshd_t"
expect allowusers_missing ssh_allowusers
sed -i.bak 's/denyusers dadi/denyusers nobody/' "$work/sshd_t"
expect denyusers_missing ssh_denyusers
sed -i.bak 's/permitrootlogin no/permitrootlogin prohibit-password/' "$work/sshd_t"
expect root_login ssh_root_login
sed -i.bak 's#authorizedkeysfile .*#authorizedkeysfile /etc/ssh/none/%u .ssh/authorized_keys#' "$work/sshd_t"
expect second_key_file_used ""
chmod 664 "$home/.ssh/authorized_keys"
expect keys_group_writable ssh_keys_unreadable
chmod 770 "$home"
expect home_group_writable ssh_keys_unreadable
: >"$home/.ssh/authorized_keys"
expect keys_empty ssh_keys_unreadable
rm "$home/.ssh/authorized_keys"
expect keys_missing ssh_keys_unreadable
: >"$work/ss"
expect not_listening ssh_not_listening
echo 3 >"$work/systemctl"
expect sshd_inactive unit_inactive:sshd
printf '    (ALL) ALL\n' >"$work/sudo_l"
expect sudo_rule sudo_rule_missing
echo 'DADI_OWNER=nobody-here' >"$work/owner.env"
expect owner_missing ssh_owner_missing
echo 'DADI_OWNER=ankur' >"$work/owner.env"

[ "$fails" = 0 ] && echo "dadi-os ssh-check: ok"
exit "$fails"
