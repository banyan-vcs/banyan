#!/usr/bin/env bash
# banyan cluster demo (docs/storage/ha.md) — one command walkthrough:
# scattered multi-replica placement, node failure with continuous reads and
# writes, automatic replica recovery, dynamic per-repo replica adjustment.
#
# Requirements: docker (compose v2), git, curl. Run from the repo root:
#   bash demo/cluster-demo.sh
# A network that cannot reach proxy.golang.org points the build at a mirror:
#   GOPROXY=https://mirrors.aliyun.com/goproxy/ bash demo/cluster-demo.sh
#
# Verified end to end on Docker 29.x (push scatter → node kill → writes during
# failure → automatic recovery → rejoin → dynamic R). The same flows are
# pinned in-process by T23-T26. Safe to run again on the cluster it left
# behind: step 2 puts the demo repo back at R=3 first.
set -euo pipefail
cd "$(dirname "$0")/.."

COMPOSE="docker compose -f docker-compose.cluster.yml"
GW=http://localhost:8100
REFS=http://localhost:8102

say() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
wait_up() {
  for _ in $(seq 1 60); do
    if curl -sf "$1" >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  echo "timeout waiting for $1" >&2; return 1
}
# One line per storage node: its id, then its state.
node_states() {
  curl -s "$GW/api/v1/cluster/nodes" | grep -E -o '"(id|state)":"[^"]*"' | paste - - || true
}
# wait_nodes <state> <count>: e.g. wait_nodes healthy 4
wait_nodes() {
  for _ in $(seq 1 60); do
    if [ "$(node_states | grep -c "\"state\":\"$1\"")" -eq "$2" ]; then return 0; fi
    sleep 1
  done
  echo "timeout waiting for $2 $1 nodes" >&2; return 1
}

say "1/7 build & start the cluster (refs + 4 storage nodes + gateway)"
$COMPOSE up -d --build
wait_up "$GW/"
wait_nodes healthy 4
echo "cluster status"
node_states

say "2/7 push a repo (auto-created; every pack lands on 3 of the 4 nodes)"
WORK=$(mktemp -d)
git -c init.defaultBranch=main -c user.name=demo -c user.email=demo@banyan.dev \
  clone -q "$GW/r/demo.git" "$WORK/demo" 2>/dev/null || \
  git -c init.defaultBranch=main init -q "$WORK/demo"
# An earlier walkthrough leaves the repo at R=2 (step 7); this one shows the
# 3-replica story, so the target goes back up before the first push.
curl -s -XPUT -H 'Content-Type: application/json' -d '{"replicas":3}' \
  "$GW/api/v1/repos/demo/placement" >/dev/null
cd "$WORK/demo"
git config user.name demo; git config user.email demo@banyan.dev
git config core.autocrlf false
mkdir -p lib/nested
echo "readme v1" > README.md
echo "a v1" > lib/a.txt
echo "base" > lib/nested/SHARED.txt
git add -A && git commit -qm "demo: initial"
git remote add banyan "$GW/r/demo.git" 2>/dev/null || true
git push -q banyan main
echo "pushed."

say "3/7 clone the root repo and any subtree (ordinary git, no idea it's a cluster)"
git -c core.autocrlf=false clone -q "$GW/r/demo.git" "$WORK/clone"
git -c core.autocrlf=false clone -q "$GW/r/demo.git/tree/lib" "$WORK/lib"
echo "root clone:   $(cat "$WORK/clone/README.md")"
echo "subtree clone: $(cat "$WORK/lib/a.txt") (workspace IS the subtree)"

say "4/7 kill one storage node — reads and writes keep going (R=3, W=2)"
docker stop banyan-s4 >/dev/null
echo "sleeping past the dead threshold (30s in this demo)..."
sleep 35
echo "node states:"
node_states
echo "the list above should show s4 dead."
echo "a v2" > lib/a.txt
git add -A && git commit -qm "demo: written during s4 failure"
git push -q banyan main
git -c core.autocrlf=false clone -q "$GW/r/demo.git" "$WORK/during"
echo "clone during failure sees: $(cat "$WORK/during/lib/a.txt")"

say "5/7 reconciler restores the 3-replica target for the packs s4 held"
curl -s -XPOST "$REFS/internal/reconcile"; echo
echo "(or wait for the background loop; then verify with the next push+clone)"

say "6/7 bring s4 back — it re-registers via heartbeat"
docker start banyan-s4 >/dev/null
wait_nodes healthy 4
node_states | grep s4

say "7/7 dynamic per-repo replica adjustment (3 → 2)"
curl -s -XPUT -H 'Content-Type: application/json' -d '{"replicas":2}' \
  "$GW/api/v1/repos/demo/placement"; echo
curl -s -XPOST "$REFS/internal/reconcile"; echo
echo "demo repo now targets 2 replicas; raise it back with replicas:3 any time."

say "teardown: $COMPOSE down -v   (volumes hold all cluster state)"
