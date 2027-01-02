#!/usr/bin/env bash
# Inside the nas image (CI nas-smoke): the pinned language servers are the versions the Containerfile
# names, each answers a hover over its standard streams with the command and environment Nas gives it
# (service/code.go), and what they add to the image and use in memory stays inside the budget.
# With --sandbox (on a box, as root) each runs in the transient unit Nas starts it in.
set -euo pipefail

fail() { echo "language-servers: FAIL: $*" >&2; exit 1; }
here="$(cd "$(dirname "$0")" && pwd)"
dir="${LANGUAGE_DIR:-/usr/libexec/dadi/language}"
sandbox=0
[ "${1:-}" != "--sandbox" ] || sandbox=1
# Not under /tmp or /var/tmp, which a sandboxed server does not see.
work="$(mktemp -d /var/lib/dadi-language-test.XXXXXX)"
trap 'rm -rf "$work"' EXIT
chmod 0755 "$work"

[ "$("$dir/typescript/tsc" --version)" = "Version ${TYPESCRIPT_VERSION:-7.1.2}" ] || fail "tsc is not the pinned version"
[ "$("$dir/node/bin/node" --version)" = "v${NODE_VERSION:-24.24.0}" ] || fail "node is not the pinned version"
grep -q "\"version\": \"${PYRIGHT_VERSION:-1.1.414}\"" "$dir/pyright/package.json" || fail "pyright is not the pinned version"
"$dir/gopls" version | grep -q "gopls ${GOPLS_VERSION:-v0.25.0}\$" || fail "gopls is not the pinned version"
[ "$("$dir/go/bin/go" env GOVERSION)" = "go${GO_VERSION:-1.27.5}" ] || fail "go is not the pinned version"
[ -x /usr/bin/python3 ] || fail "the image has no /usr/bin/python3 for pyright"
if [ "$sandbox" = 1 ]; then
  [ "$(systemctl show dadi-language.slice -p MemoryMax --value)" = 2147483648 ] || fail "dadi-language.slice is not capped at 2G on this box"
else
  grep -qx 'MemoryMax=2G' /etc/systemd/system/dadi-language.slice || fail "dadi-language.slice is not capped at 2G"
fi
for name in node tsc gopls go pyright; do
  ! command -v "$name" >/dev/null || fail "$name is on the PATH: the servers are Nas's to start, not a shell's"
done

mkdir -p "$work/web/src" "$work/tool" "$work/svc/cmd"
echo '{ "compilerOptions": { "strict": true } }' >"$work/web/tsconfig.json"
printf '/** Adds two numbers. */\nexport function add(a: number, b: number): number {\n  return a + b;\n}\n' >"$work/web/src/sum.ts"
printf 'import { add } from "./sum";\nexport const total = add(1, 2);\nexport const parts = [1, 2].map(String);\n' >"$work/web/src/app.ts"
printf 'import os\n\ndef add(a: int, b: int) -> int:\n    """Adds two numbers."""\n    return a + b\n\ntotal = add(1, 2)\nhere = os.getcwd()\n' >"$work/tool/app.py"
printf 'module example.test/svc\n\ngo 1.27\n' >"$work/svc/go.mod"
printf 'package main\n\nimport "strings"\n\n// Add adds two numbers.\nfunc Add(a, b int) int { return a + b }\n\nfunc main() {\n\t_ = Add(1, 2)\n\t_ = strings.ToUpper("x")\n}\n' >"$work/svc/cmd/main.go"
chmod -R a+rX "$work"

n=0
# hover ROOT FILE LINE CHARACTER LANGUAGE_ID EXPECT ENV... -- ARGV...
hover() {
  local head=("${@:1:6}"); shift 6
  local env=(PATH=/usr/bin:/bin HOME=/var/cache/dadi-language XDG_CACHE_HOME=/var/cache/dadi-language LANG=C.UTF-8)
  while [ "$1" != "--" ]; do env+=("$1"); shift; done
  shift
  if [ "$sandbox" = 1 ]; then
    n=$((n + 1))
    local unit="dadi-language-test-$$-$n.service" sets=()
    for kv in "${env[@]}"; do sets+=("--setenv=$kv"); done
    python3 -I "$here/language-hover.py" "${head[@]}" --unit "$unit" -- \
      systemd-run --pipe --wait --quiet --collect --service-type=exec "--unit=$unit" --slice=dadi-language.slice "--working-directory=${head[0]}" \
      -p User=dadi -p CacheDirectory=dadi-language -p PrivateNetwork=yes -p ProtectSystem=strict -p ProtectHome=read-only -p PrivateTmp=yes -p PrivateDevices=yes \
      -p NoNewPrivileges=yes -p RestrictSUIDSGID=yes -p ProtectKernelTunables=yes -p ProtectControlGroups=yes -p OOMPolicy=kill \
      "${sets[@]}" -- "$@"
  else
    mkdir -p /var/cache/dadi-language
    env -i "${env[@]}" python3 -I "$here/language-hover.py" "${head[@]}" -- "$@"
  fi
}
go_env=(PATH="$dir/go/bin:/usr/bin:/bin" GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off CGO_ENABLED=0 GOTELEMETRY=off)

# A symbol of the file, one of another file of the project, and one of the language's own library.
hover "$work/web" "$work/web/src/app.ts" 1 22 typescript 'Adds two numbers' -- "$dir/typescript/tsc" --lsp --stdio
hover "$work/web" "$work/web/src/app.ts" 2 30 typescript 'map' -- "$dir/typescript/tsc" --lsp --stdio
hover "$work/tool" "$work/tool/app.py" 6 9 python 'Adds two numbers' -- "$dir/node/bin/node" --max-old-space-size=1024 "$dir/pyright/langserver.index.js" --stdio
hover "$work/tool" "$work/tool/app.py" 7 11 python 'getcwd' -- "$dir/node/bin/node" --max-old-space-size=1024 "$dir/pyright/langserver.index.js" --stdio
hover "$work/svc" "$work/svc/cmd/main.go" 8 6 go 'Add adds two numbers' "${go_env[@]}" -- "$dir/gopls" serve
hover "$work/svc" "$work/svc/cmd/main.go" 9 14 go 'ToUpper' "${go_env[@]}" -- "$dir/gopls" serve

echo "what the servers add to the image, MiB on disk:"
du -sm "$dir"/* | sed 's/^/  /'
total="$(du -sm "$dir" | cut -f1)"
echo "  total $total"
[ "$total" -le "${LANGUAGE_BUDGET_MB:-700}" ] || fail "the language servers take $total MiB, over the ${LANGUAGE_BUDGET_MB:-700} MiB budget"
echo "language-servers: ok"
