# layout.sh: the "layout" step of hack/e2e-k3d.sh (sourced with "."): an
# installation where the operator of the previous version ($OLD_REF, chart
# and image) lives in the same namespace as its Egress object is moved to the
# operator in watari-system without recreating the instances and without
# interrupting egress; then the rollback to the previous layout. The procedure
# and the checks: docs/operator.md, "Moving to the operator's own namespace".
# Both versions must have the same API group: hack/e2e-k3d.sh skips the step
# otherwise (old_ref_step).
LNS=e2e-old
CRD=egresses.$GROUP
log "layout: operator $OLD_REF in $LNS next to its Egress (release egress-operator, as a test installation)"
# The images again: after the previous steps they may have been unused long
# enough for the kubelet image garbage collector to remove them.
k3d image import "$IMG:old" "$IMG:$TAG1" -c "$CL" >/dev/null
K create namespace $LNS >/dev/null
# The CRD stays after every uninstall (crds.keep); the release that installs it
# must be named in its Helm annotations: crd_owner <release> <namespace>. The
# release of $OLD_REF keeps the name it had before the rename (egress-operator),
# so that its objects have the names that version expects; the release of
# this tree is watari-operator.
crd_owner() { K annotate crd "$CRD" meta.helm.sh/release-name="$1" meta.helm.sh/release-namespace="$2" --overwrite >/dev/null; }
if K get crd "$CRD" >/dev/null 2>&1; then crd_owner egress-operator $LNS; fi
helm_old() { helm --kube-context "k3d-$CL" "$@" --set image.repository=$IMG --set image.tag=old --set lang=ru; }
helm_old install egress-operator "$WORK/old/charts/egress" -n $LNS --wait --timeout 3m >/dev/null
egress_yaml $LNS egress fixed 2 "cluster: e2e-old" | K apply -f -
# The instance image is pinned (spec.image.tag): without it the instances
# follow the operator image, and installing a newer operator starts a rollout
# (a canary) - a version upgrade, not part of the move.
K -n $LNS patch egress egress --type merge -p '{"spec":{"language":"ru","image":{"tag":"old"}}}' >/dev/null
register $LNS egress
wait_ok $LNS egress 2/2
client $LNS
through $LNS egress
pods_uids() { K -n $LNS get pods -l app.kubernetes.io/name=egress,app.kubernetes.io/instance=egress -o jsonpath='{.items[*].metadata.uid}'; }
ctl_sa() { K -n $LNS get deploy egress-controller -o jsonpath='{.spec.template.spec.serviceAccountName}'; }
STS_UID=$(K -n $LNS get sts egress -o jsonpath='{.metadata.uid}')
PODS=$(pods_uids)
SLOTS0=$(slots e2e-old)
echo "  before: StatefulSet $STS_UID, controller ServiceAccount $(ctl_sa), slots e2e-old: $SLOTS0"

log "continuous egress check from $LNS (one request per second)"
K -n $LNS exec e2e-client -- sh -c 'rm -f /tmp/probe.log; (while true; do c=$(curl -s -o /dev/null -w "%{http_code}" -m 5 -x http://egress.'"$LNS"'.svc:8888 https://www.gstatic.com/generate_204); echo "$(date +%s) $c" >> /tmp/probe.log; sleep 1; done) >/dev/null 2>&1 &'
probe_bad() { K -n $LNS exec e2e-client -- sh -c 'grep -vc " 204$" /tmp/probe.log || true' | tr -d ' '; }
probe_total() { K -n $LNS exec e2e-client -- sh -c 'wc -l < /tmp/probe.log' | tr -d ' '; }
# probe_fail <what>: the failed requests (time, HTTP code; 000 = no answer) and the instance state, then fail.
probe_fail() {
  K -n $LNS exec e2e-client -- sh -c 'grep -v " 204$" /tmp/probe.log' | while read -r ts code; do echo "    failed request at $(date -u -r "$ts" +%H:%M:%S 2>/dev/null || date -u -d "@$ts" +%H:%M:%S): HTTP $code"; done
  K -n $LNS get pods -o wide
  K -n $LNS logs -l app.kubernetes.io/name=egress --tail=15 2>/dev/null | grep -vE '"level":"(DEBUG|INFO)"' | tail -10
  fail "$1"
}
sleep 5

log "1. helm uninstall of the old release: the CRD, the Egress and everything it created stay"
helm --kube-context "k3d-$CL" uninstall egress-operator -n $LNS --wait >/dev/null
K get crd "$CRD" >/dev/null || fail "CRD deleted"
[ "$(K -n $LNS get sts egress -o jsonpath='{.metadata.uid}')" = "$STS_UID" ] || fail "StatefulSet gone with the release"
K -n $LNS get egress egress -o jsonpath='  Egress kept, finalizers: {.metadata.finalizers}{"\n"}'
K -n $LNS get deploy,sts,svc,cm,pdb,netpol,secret -l app.kubernetes.io/managed-by=egress-operator --no-headers | awk '{print "    kept: "$1}'
gone -n $LNS get deploy egress-operator || fail "the old operator is still there"
echo "  no operator for 60 s: the instances and the controller keep working"
sleep 60
[ "$(probe_bad)" = 0 ] || probe_fail "requests failed without the operator"
echo "  requests without the operator: $(probe_total), failed: 0"

log "2. the CRD moves to the new release, helm install into $OPNS (watch.mode all)"
crd_owner watari-operator $OPNS
K get namespace $OPNS >/dev/null 2>&1 || K create namespace $OPNS >/dev/null
helm_new install watari-operator charts/watari -n $OPNS --set lang=ru --wait --timeout 3m >/dev/null
new_ctl() { [ "$(ctl_sa)" = watari-controller-egress ] && reason_is $LNS egress Reconciled && verdict_is $LNS egress 2/2 && [ -z "$(jp $LNS egress '{.status.controller.pollError}')" ]; }
wait_for 300 "the new operator took the object: Reconciled, controller as watari-controller-egress, verdict ok, status from the controller" new_ctl
[ "$(K -n $LNS get sts egress -o jsonpath='{.metadata.uid}')" = "$STS_UID" ] || fail "StatefulSet recreated"
[ "$(pods_uids)" = "$PODS" ] || fail "instance pods recreated"
sleep 20 # a rollout would have recreated the canary by now
[ "$(pods_uids)" = "$PODS" ] && [ "$(jp $LNS egress '{.status.rollout.phase}')" = done ] || fail "a rollout started (the instance template changed): $(jp $LNS egress '{.status.rollout.phase}')"
[ "$(slots e2e-old)" = "$SLOTS0" ] || fail "slots changed: $SLOTS0 -> $(slots e2e-old)"
node_readers "watari-operator-controller-nodes" | grep -q "$LNS/watari-controller-egress" || fail "node-reader binding lacks the controller"
K -n $LNS get netpol egress-controller -o jsonpath='  controller NetworkPolicy, operator peer: {.spec.ingress[0].from[1]}{"\n"}'
echo "  same StatefulSet and instance pods, slots e2e-old: $(slots e2e-old), requests: $(probe_total), failed: $(probe_bad)"
[ "$(probe_bad)" = 0 ] || probe_fail "requests failed during the move"
K get egress -A

log "3. rollback: back to the operator $OLD_REF in $LNS"
helm --kube-context "k3d-$CL" uninstall watari-operator -n $OPNS --wait >/dev/null
crd_owner egress-operator $LNS
helm_old install egress-operator "$WORK/old/charts/egress" -n $LNS --wait --timeout 3m >/dev/null
old_ctl() { [ "$(ctl_sa)" = egress-operator-controller ] && verdict_is $LNS egress 2/2 && [ -z "$(jp $LNS egress '{.status.controller.pollError}')" ]; }
wait_for 300 "the old operator took the object back: controller as egress-operator-controller, verdict ok" old_ctl
sleep 20
[ "$(pods_uids)" = "$PODS" ] && [ "$(jp $LNS egress '{.status.rollout.phase}')" = done ] || fail "instance pods recreated by the rollback"
[ "$(probe_bad)" = 0 ] || probe_fail "requests failed during the rollback"
echo "  rollback done: same instance pods, slots e2e-old: $(slots e2e-old), requests: $(probe_total), failed: 0"
K -n $LNS exec e2e-client -- sh -c 'pkill -f "while true" || true; true' >/dev/null 2>&1 || true
K -n $LNS delete egress egress --wait=false
wait_for 300 "$LNS/egress deleted by the old operator, slots released" sh -c "! kubectl --context k3d-$CL -n $LNS get egress egress >/dev/null 2>&1"
[ "$(slots e2e-old)" = 0 ] || fail "e2e-old: slots left"
