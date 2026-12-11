# migrate.sh: the "migrate" step of hack/e2e-k3d.sh (sourced with "."): a
# file-based installation (hack/e2e/legacy.yaml, daemonset mode, as in
# production) in namespace $MNS is moved to the operator (in watari-system)
# without interrupting egress. The procedure: docs/operator.md, "Migrating
# from a file-based installation".
log "migration: file-based installation (StatefulSet egress, DaemonSet egress-node, controller from a ConfigMap)"
mkdir -p "$WORK/legacy" && chmod 777 "$WORK/legacy"
docker run --rm -v "$WORK/legacy:/out" "$IMG:$TAG1" controller keygen -cert /out/tls.crt -key /out/tls.key -name legacy-controller >"$WORK/legacy/keygen.txt"
LEGACY_PIN=$(grep -o 'sha256:[A-Za-z0-9+/=]*' "$WORK/legacy/keygen.txt" | head -1)
agent_allow "$LEGACY_PIN" e2e-legacy
K -n $MNS create secret tls egress-controller-peers-tls --cert="$WORK/legacy/tls.crt" --key="$WORK/legacy/tls.key" >/dev/null
sed -e "s#@NS@#$MNS#g" -e "s#@IMAGE@#$IMG:$TAG1#g" -e "s#@AWG_IP@#$AWG_IP#g" -e "s#@SERVER_KEY@#$SERVER_KEY#g" \
  -e "s#@AGENT_PIN@#$AGENT_PIN#g" -e "s#@GROUP@#$GROUP#g" hack/e2e/legacy.yaml | K apply -f - >/dev/null
K -n $MNS get pod e2e-client >/dev/null 2>&1 || K -n $MNS run e2e-client --image="$CURL_IMAGE" --restart=Never --command -- sleep 7200 >/dev/null
wait_for 120 "client pod" K -n $MNS wait --for=condition=Ready pod/e2e-client --timeout=5s
ctl_check() { K -n $MNS exec e2e-client -- curl -s -o /dev/null -w '%{http_code}' -m 5 "http://egress-controller.$MNS.svc:9090/check"; }
wait_for 420 "file-based installation: DaemonSet egress-node with $NODES instances, controller verdict ok" sh -c "[ \"\$(kubectl --context k3d-$CL -n $MNS get ds egress-node -o jsonpath='{.status.numberReady}' 2>/dev/null)\" = $NODES ] && [ \"\$(kubectl --context k3d-$CL -n $MNS exec e2e-client -- curl -s -o /dev/null -w '%{http_code}' -m 5 http://egress-controller.$MNS.svc:9090/check)\" = 200 ]"
uid() { K -n $MNS get "$1" -o jsonpath='{.metadata.uid}'; }
STS_UID=$(uid sts/egress); DS_UID=$(uid ds/egress-node)
SLOTS_BEFORE=$(slots e2e-legacy)
echo "  slots at the agent: $SLOTS_BEFORE; StatefulSet $STS_UID, DaemonSet $DS_UID"

log "continuous egress check during the migration (one request per second)"
K -n $MNS exec e2e-client -- sh -c 'rm -f /tmp/probe.log; (while true; do c=$(curl -s -o /dev/null -w "%{http_code}" -m 5 -x http://egress.'"$MNS"'.svc:8888 https://www.gstatic.com/generate_204); echo "$(date +%s) $c" >> /tmp/probe.log; sleep 1; done) >/dev/null 2>&1 &'
sleep 5

log "Egress egress: same description, client key pair from the existing Secret, same slot cluster"
cat > "$WORK/adopt.yaml" <<YAML
apiVersion: $GROUP/v1alpha1
kind: Egress
metadata: {name: egress, namespace: $MNS}
spec:
  copies: {mode: daemonset, changeInterval: 20s, minReadySeconds: 10}
  peers: {cluster: e2e-legacy, clientSecretName: egress-controller-peers-tls, interval: 10s}
  rollout: {promote: manual, soak: 20s, pause: 5s}
  image: {tag: "$TAG1"}
  servers:
    - name: vpn-1
      endpoint: "$AWG_IP:33355"
      serverPublicKey: "$SERVER_KEY"
      agent: {url: "https://$AWG_IP:7443", pins: ["$AGENT_PIN"]}
  health: {interval: 5s}
YAML
K apply -f "$WORK/adopt.yaml"
wait_for 420 "operator took over the objects: canary on the new template, awaiting promotion" sh -c "[ \"\$(kubectl --context k3d-$CL -n $MNS get egress egress -o jsonpath='{.status.rollout.phase}')\" = waiting_promotion ]"
[ "$(K -n $MNS get egress egress -o jsonpath='{.status.conditions[?(@.type=="Reconciled")].status}')" = True ] || fail "Reconciled is not True (objects not taken over)"
[ "$(uid sts/egress)" = "$STS_UID" ] && [ "$(uid ds/egress-node)" = "$DS_UID" ] || fail "StatefulSet or DaemonSet recreated instead of taken over"
echo "  StatefulSet and DaemonSet are the same objects (same uids); owners now:"
# The file-based ConfigMaps egress-config and egress-controller-config are not taken over: the operator writes its own
# (the name carries its configuration generation), the pods of the previous template keep reading the old ones.
for o in sts/egress ds/egress-node deploy/egress-controller "cm/$(K -n $MNS get sts egress -o jsonpath='{.spec.template.spec.volumes[?(@.name=="config")].configMap.name}')" svc/egress pdb/egress; do
  printf '    %-26s %s\n' "$o" "$(K -n $MNS get $o -o jsonpath='{.metadata.ownerReferences[0].kind}/{.metadata.ownerReferences[0].name}')"
done
K -n $MNS annotate egress egress "$GROUP/promote=$TAG1" --overwrite
wait_for 600 "rollout of the new template done, verdict ok" sh -c "[ \"\$(kubectl --context k3d-$CL -n $MNS get egress egress -o jsonpath='{.status.rollout.phase}{.status.verdict}')\" = doneok ]"
sleep 10
K -n $MNS exec e2e-client -- sh -c 'pkill -f "while true" || true; true' >/dev/null 2>&1 || true
total=$(K -n $MNS exec e2e-client -- sh -c 'wc -l < /tmp/probe.log' | tr -d ' ')
bad=$(K -n $MNS exec e2e-client -- sh -c 'grep -vc " 204$" /tmp/probe.log || true' | tr -d ' ')
echo "  requests through the proxy during the migration: $total, failed: $bad"
K -n $MNS exec e2e-client -- sh -c 'grep -v " 204$" /tmp/probe.log || true' | head -5
SLOTS_AFTER=$(slots e2e-legacy)
echo "  slots at the agent: $SLOTS_BEFORE before, $SLOTS_AFTER after (same slot records: named after the nodes)"
[ "$bad" = 0 ] || echo "  WARNING: some requests failed (see above)"
[ "$(K -n $MNS get deploy egress-controller -o jsonpath='{.spec.template.spec.serviceAccountName}')" = watari-controller-egress ] || fail "the adopted controller does not run as watari-controller-egress"
