#!/bin/bash
# Root's timer: the publish route is an owner route, so it goes through Nas's admin socket.
set -euo pipefail
exec curl -sS -f -m 30 -X POST --unix-socket /run/dadi/nas/admin.sock http://nas/headscale/publish
