#!/usr/bin/env bash
# End-to-end test of a driver build against a real DSM (rs422), installed as a
# second copy beside production: its own driver name (test.csi.san.synology.com),
# namespace, StorageClasses and VolumeSnapshotClass, with volumes on /volume2.
# Production's volumes are never touched: the node plugin acts only on the
# iSCSI targets of its own volumes, and the controller only on its own LUNs.
#
#   run.sh install     create the namespace and DSM Secret, install the chart
#   run.sh test        run the checks below, then clean up what they created
#   run.sh uninstall   remove the release and the namespace
#
# Environment:
#   ENV_FILE         test user's DSM credentials: SYNO_HOST, SYNO_PORT,
#                    SYNO_HTTPS, SYNO_USER, SYNO_PASS
#                    (default ~/.config/synology/rs422-csi-driver-test.env)
#   CA_FILE          PEM of the CA that signed DSM's certificate (install, test)
#   TLS_SERVER_NAME  name in DSM's certificate when it is not SYNO_HOST
#   IMAGE_TAG        plugin image tag (default sha-<HEAD>, built by CI on push)
#   NODE             node to run the test pods on (default: first schedulable)
#
# Checks, and the change each one covers:
#   1. iSCSI provision, attach, write         LunList lookup, mapping-target skip
#   2. node plugin restart while mounted      stateless node plugin, later unstage
#   3. online expansion                       resizer --handle-volume-inuse-error=false
#   4. snapshot and restore                   regression
#   5. NFS provision and write                regression, DSM session handling
#   6. controller leader killed mid-provision leader election, 2 replicas, PDB
#   7. teardown, no leftovers on node or DSM  logout handling, iscsiadm exit codes
# Not covered here: DSM session expiry (kick the test user's session in DSM,
# then rerun check 5) and the stage-when-already-mounted path (needs a kubelet
# restart on NODE while check 1's pod runs).
set -euo pipefail

cd "$(dirname "$0")/../.."
NS=synology-csi-test
RELEASE=synology-csi-test
DRIVER=test.csi.san.synology.com
ENV_FILE=${ENV_FILE:-$HOME/.config/synology/rs422-csi-driver-test.env}
IMAGE_TAG=${IMAGE_TAG:-sha-$(git rev-parse --short=7 HEAD)}
TIMEOUT=5m

log() { printf '\n=== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

need_ca() { [[ -n ${CA_FILE:-} && -r $CA_FILE ]] || fail "set CA_FILE to the DSM CA certificate"; }

install() {
  need_ca
  kubectl create namespace "$NS" --dry-run=client -o yaml | kubectl apply -f -
  local tmp
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' RETURN
  python3 -I - "$ENV_FILE" "$CA_FILE" "${TLS_SERVER_NAME:-}" >"$tmp/client-info.yml" <<'PY'
import json, sys
env = {}
for line in open(sys.argv[1]):
    line = line.strip()
    if line and not line.startswith('#') and '=' in line:
        k, v = line.split('=', 1)
        env[k] = v.strip().strip('"').strip("'")
client = {
    'host': env['SYNO_HOST'],
    'port': int(env['SYNO_PORT']),
    'https': env.get('SYNO_HTTPS', 'true').lower() in ('1', 'true', 'yes'),
    'username': env['SYNO_USER'],
    'password': env['SYNO_PASS'],
    'tlsCACert': open(sys.argv[2]).read(),
}
if sys.argv[3]:
    client['tlsServerName'] = sys.argv[3]
json.dump({'clients': [client]}, sys.stdout)
PY
  kubectl -n "$NS" create secret generic client-info-secret \
    --from-file=client-info.yml="$tmp/client-info.yml" --dry-run=client -o yaml | kubectl apply -f -
  helm upgrade --install "$RELEASE" deploy/helm -n "$NS" \
    -f test/e2e/values.yaml --set images.plugin.tag="$IMAGE_TAG" --wait --timeout "$TIMEOUT"
  kubectl -n "$NS" get pods -o wide
}

uninstall() {
  helm uninstall "$RELEASE" -n "$NS" --wait || true
  kubectl delete namespace "$NS" --ignore-not-found --wait
}

pick_node() {
  if [[ -n ${NODE:-} ]]; then echo "$NODE"; return; fi
  kubectl get nodes -o json | python3 -I -c '
import json, sys
for n in json.load(sys.stdin)["items"]:
    taints = n["spec"].get("taints") or []
    if not n["spec"].get("unschedulable") and not any(t["effect"] == "NoSchedule" for t in taints):
        print(n["metadata"]["name"]); break'
}

pvc() { # name class size [dataSource-snapshot]
  kubectl -n "$NS" apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $1
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: $2
  resources:
    requests:
      storage: $3
$( [[ -n ${4:-} ]] && printf '  dataSource:\n    apiGroup: snapshot.storage.k8s.io\n    kind: VolumeSnapshot\n    name: %s\n' "$4" )
EOF
}

pod() { # name pvc node
  kubectl -n "$NS" apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $1
spec:
  nodeName: $3
  terminationGracePeriodSeconds: 5
  containers:
    - name: app
      image: busybox:1.38
      command: [sleep, infinity]
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: $2
EOF
  kubectl -n "$NS" wait --for=condition=Ready "pod/$1" --timeout="$TIMEOUT"
}

bound() { kubectl -n "$NS" wait --for=jsonpath='{.status.phase}'=Bound "pvc/$1" --timeout="$TIMEOUT"; }
pv_of() { kubectl -n "$NS" get pvc "$1" -o jsonpath='{.spec.volumeName}'; }
in_pod() { kubectl -n "$NS" exec "$1" -- sh -c "$2"; }
node_plugin_on() {
  kubectl -n "$NS" get pods -l app=node,app.kubernetes.io/instance="$RELEASE" \
    --field-selector spec.nodeName="$1" -o jsonpath='{.items[0].metadata.name}'
}

PVS=()

# What a failed run left behind; its PVs go with the PVCs.
leftovers() {
  kubectl -n "$NS" delete pod e2e-iscsi e2e-restore e2e-nfs --ignore-not-found --wait
  kubectl -n "$NS" delete pvc e2e-restore --ignore-not-found --wait
  kubectl -n "$NS" delete volumesnapshot e2e-snap --ignore-not-found --wait
  kubectl -n "$NS" delete pvc e2e-iscsi e2e-nfs e2e-failover --ignore-not-found --wait
}

run_test() {
  need_ca
  leftovers
  local node sum
  node=$(pick_node)
  [[ -n $node ]] || fail "no schedulable node"
  echo "node: $node, image: $(kubectl -n "$NS" get ds "$RELEASE-node" -o jsonpath='{.spec.template.spec.containers[1].image}')"

  log "1. iSCSI provision, attach, write"
  pvc e2e-iscsi csitest-iscsi 1Gi
  bound e2e-iscsi
  PVS+=("$(pv_of e2e-iscsi)")
  pod e2e-iscsi e2e-iscsi "$node"
  in_pod e2e-iscsi 'dd if=/dev/urandom of=/data/blob bs=1M count=64 2>/dev/null && sync && md5sum /data/blob | cut -d" " -f1 >/data/blob.md5'
  sum=$(in_pod e2e-iscsi 'cat /data/blob.md5')
  in_pod e2e-iscsi 'grep -q " /data btrfs " /proc/mounts' || fail "/data is not btrfs"

  log "2. node plugin restart while mounted"
  kubectl -n "$NS" delete pod "$(node_plugin_on "$node")" --wait
  kubectl -n "$NS" rollout status ds/"$RELEASE-node" --timeout="$TIMEOUT"
  [[ $(in_pod e2e-iscsi 'md5sum /data/blob | cut -d" " -f1') == "$sum" ]] || fail "data changed after plugin restart"
  in_pod e2e-iscsi 'touch /data/after-restart' || fail "volume not writable after plugin restart"

  log "3. online expansion to 2Gi"
  kubectl -n "$NS" patch pvc e2e-iscsi -p '{"spec":{"resources":{"requests":{"storage":"2Gi"}}}}'
  kubectl -n "$NS" wait --for=jsonpath='{.status.capacity.storage}'=2Gi pvc/e2e-iscsi --timeout="$TIMEOUT"
  local kb
  for _ in $(seq 30); do
    kb=$(in_pod e2e-iscsi "df -k /data | awk 'NR==2{print \$2}'")
    (( kb > 1800000 )) && break
    sleep 5
  done
  (( kb > 1800000 )) || fail "filesystem not grown: ${kb}K"

  log "4. snapshot and restore"
  kubectl -n "$NS" apply -f - <<EOF
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: e2e-snap
spec:
  volumeSnapshotClassName: csitest-snapshotclass
  source:
    persistentVolumeClaimName: e2e-iscsi
EOF
  kubectl -n "$NS" wait --for=jsonpath='{.status.readyToUse}'=true volumesnapshot/e2e-snap --timeout="$TIMEOUT"
  pvc e2e-restore csitest-iscsi 2Gi e2e-snap
  bound e2e-restore
  PVS+=("$(pv_of e2e-restore)")
  pod e2e-restore e2e-restore "$node"
  [[ $(in_pod e2e-restore 'md5sum /data/blob | cut -d" " -f1') == "$sum" ]] || fail "restored data differs"

  log "5. NFS provision and write"
  pvc e2e-nfs csitest-nfs 1Gi
  bound e2e-nfs
  PVS+=("$(pv_of e2e-nfs)")
  pod e2e-nfs e2e-nfs "$node"
  in_pod e2e-nfs 'echo ok >/data/f && grep -q ok /data/f'

  log "6. controller leader killed mid-provision"
  kubectl -n "$NS" get pods -l app=controller,app.kubernetes.io/instance="$RELEASE" -o wide
  local lease leader
  lease=${DRIVER//./-}
  leader=$(kubectl -n "$NS" get lease "$lease" -o jsonpath='{.spec.holderIdentity}')
  [[ -n $leader ]] || fail "no provisioner lease $lease"
  echo "leader: $leader"
  pvc e2e-failover csitest-iscsi 1Gi
  kubectl -n "$NS" delete pod "$leader" --wait=false
  bound e2e-failover
  PVS+=("$(pv_of e2e-failover)")
  echo "new leader: $(kubectl -n "$NS" get lease "$lease" -o jsonpath='{.spec.holderIdentity}')"

  log "7. teardown"
  kubectl -n "$NS" delete pod e2e-iscsi e2e-restore e2e-nfs --wait
  kubectl -n "$NS" delete pvc e2e-restore --wait
  kubectl -n "$NS" delete volumesnapshot e2e-snap --wait
  kubectl -n "$NS" delete pvc e2e-iscsi e2e-nfs e2e-failover --wait
  for pv in "${PVS[@]}"; do
    kubectl wait --for=delete "pv/$pv" --timeout="$TIMEOUT" 2>/dev/null || true
    kubectl get pv "$pv" >/dev/null 2>&1 && fail "PV $pv still exists"
  done
  kubectl get volumeattachments -o jsonpath='{range .items[*]}{.spec.attacher}{" "}{.metadata.name}{"\n"}{end}' |
    grep "^$DRIVER " && fail "VolumeAttachments left"
  local p
  for p in $(kubectl -n "$NS" get pods -l app=node,app.kubernetes.io/instance="$RELEASE" -o name); do
    for pv in "${PVS[@]}"; do
      kubectl -n "$NS" exec "$p" -c csi-plugin -- chroot /host iscsiadm -m session 2>/dev/null |
        grep -i "$pv" && fail "iSCSI session for $pv left on $p"
    done
  done
  dsm_leftovers "${PVS[@]}"
  log "all checks passed"
}

dsm_leftovers() { # pv names
  python3 -I - "$ENV_FILE" "$CA_FILE" "${TLS_SERVER_NAME:-}" "$@" <<'PY'
import http.client, json, socket, ssl, sys, urllib.parse
env = {}
for line in open(sys.argv[1]):
    line = line.strip()
    if line and not line.startswith('#') and '=' in line:
        k, v = line.split('=', 1)
        env[k] = v.strip().strip('"').strip("'")
ctx = ssl.create_default_context(cafile=sys.argv[2])
host, port = env['SYNO_HOST'], int(env['SYNO_PORT'])
names = {f'k8s-csi-{pv}' for pv in sys.argv[4:]}
sid = None

def call(api, method, version, **params):
    data = {'api': api, 'method': method, 'version': str(version), **params}
    if sid:
        data['_sid'] = sid
    conn = http.client.HTTPSConnection(host, port, timeout=30)
    conn.sock = ctx.wrap_socket(socket.create_connection((host, port), 30),
                                server_hostname=sys.argv[3] or host)
    conn.request('POST', '/webapi/entry.cgi', urllib.parse.urlencode(data),
                 {'Content-Type': 'application/x-www-form-urlencoded'})
    r = json.load(conn.getresponse())
    if not r.get('success'):
        sys.exit(f'FAIL: {api}.{method}: {r.get("error")}')
    return r.get('data', {})

sid = call('SYNO.API.Auth', 'login', 6, account=env['SYNO_USER'], passwd=env['SYNO_PASS'],
           session='csi-e2e', format='sid')['sid']
try:
    left = []
    for l in call('SYNO.Core.ISCSI.LUN', 'list', 1)['luns']:
        if l['name'] in names or str(l.get('location', '')).startswith('/volume2'):
            left.append(f"LUN {l['name']} on {l.get('location')}")
    for t in call('SYNO.Core.ISCSI.Target', 'list', 1)['targets']:
        if t['name'] in names:
            left.append(f"target {t['name']}")
    for s in call('SYNO.Core.Share', 'list', 1, additional='["vol_path"]')['shares']:
        if s['name'] in names or s.get('vol_path') == '/volume2' and s['name'].startswith('k8s-csi-'):
            left.append(f"share {s['name']}")
finally:
    call('SYNO.API.Auth', 'logout', 6, session='csi-e2e')
if left:
    sys.exit('FAIL: left on DSM: ' + ', '.join(left))
print('DSM: nothing left')
PY
}

case ${1:-} in
  install) install ;;
  test) run_test ;;
  uninstall) uninstall ;;
  *) sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 2 ;;
esac
