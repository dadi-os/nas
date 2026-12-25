#!/usr/bin/env bash
# The owner-access part of the post-upgrade health check (dadi-os ssh-check) against stubbed sshd, ss,
# systemctl, getent, visudo and sudo and a real key file tree (the system key folder stands in for
# /etc/ssh/authorized_keys.d), so each failure has its stable name and no key material is ever printed.
set -euo pipefail

root="$(cd "$(dirname "$0")/../.." && pwd)"
# The system key file must pass sshd's StrictModes walk up to /, which refuses any group- or world-writable
# folder on the way, so the fixture cannot live under /tmp (1777): it lives under $HOME.
work="$(mktemp -d "$HOME/.dadi-os-ssh.XXXXXX")"
trap 'rm -rf "$work"' EXIT
p="$(cd "$work" && pwd -P)"
while [ "$p" != / ]; do
  p="$(dirname "$p")"
  if [ -n "$(find "$p" -maxdepth 0 \( -perm -020 -o -perm -002 \))" ]; then
    echo "dadi-os-ssh: $p is group- or world-writable, so no key file under it can pass; run with a HOME whose folders are not" >&2
    exit 1
  fi
done
stubs="$work/bin"
home="$work/home"
keys="$work/keys.d"
mkdir -p "$stubs" "$home/.ssh" "$keys"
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
  printf 'pubkeyauthentication yes\npermitrootlogin no\nallowusers ankur\ndenyusers dadi\ndenyusers setup\nauthorizedkeysfile %s/%%u .ssh/authorized_keys\n' "$keys" >"$work/sshd_t"
  echo 'LISTEN 0 128 0.0.0.0:22 0.0.0.0:*' >"$work/ss"
  printf 'User ankur may run the following commands on os:\n    (ALL) ALL\n    (ALL) NOPASSWD: ALL\n' >"$work/sudo_l"
  rm -f "$work/systemctl"
  mkdir -p "$home/.ssh"
  chmod 755 "$work" "$keys"
  chmod 2775 "$home"
  chmod 700 "$home/.ssh"
  printf '%s\n' "$key" >"$keys/ankur"
  chmod 644 "$keys/ankur"
  printf '%s\n' "$key" >"$home/.ssh/authorized_keys"
  chmod 600 "$home/.ssh/authorized_keys"
}

fails=0
expect() {
  local name="$1" want="$2" got
  got="$(PATH="$stubs:$PATH" DADI_OWNER_ENV="$work/owner.env" DADI_SSH_KEYS_DIR="$keys" DADI_SSH_KEYS_UID="$(id -u)" bash "$root/os/usr/bin/dadi-os" ssh-check 2>"$work/stderr")"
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
chmod 664 "$keys/ankur"
expect system_keys_writable_home_group_writable ssh_keys_unreadable
chmod 664 "$keys/ankur"
chmod 755 "$home"
expect system_keys_writable_home_keys_used ""
grep -q ssh_keys_unreadable "$work/stderr" && grep -q ssh_keys_home_only "$work/stderr" || { echo "FAIL home_keys_used: no warning" >&2; fails=1; }
: >"$keys/ankur"
expect system_keys_empty_home_group_writable ssh_keys_unreadable
rm "$keys/ankur"
expect system_keys_missing_home_group_writable ssh_keys_unreadable
rm "$keys/ankur"
chmod 755 "$home"
expect system_keys_missing_home_keys_used ""
rm "$home/.ssh/authorized_keys"
expect group_writable_home_system_keys_only ""
grep -q ssh_keys_unreadable "$work/stderr" && { echo "FAIL system_keys_only: warned" >&2; fails=1; }
rm -rf "$home"
expect home_missing ssh_home_missing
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
