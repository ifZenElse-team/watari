package operator

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/kube"
)

// existing is the metadata of an existing object (for ownership and the
// selector).
type existing struct {
	Metadata struct {
		UID               string            `json:"uid"`
		Generation        int64             `json:"generation"`
		Labels            map[string]string `json:"labels"`
		Annotations       map[string]string `json:"annotations"`
		DeletionTimestamp *string           `json:"deletionTimestamp"`
		OwnerReferences   []struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Name       string `json:"name"`
			UID        string `json:"uid"`
			Controller *bool  `json:"controller"`
		} `json:"ownerReferences"`
		// ManagedFields: who owns spec.replicas of a StatefulSet
		// (replicasHandedOver).
		ManagedFields []struct {
			Manager  string          `json:"manager"`
			FieldsV1 json.RawMessage `json:"fieldsV1"`
		} `json:"managedFields"`
	} `json:"metadata"`
	Spec struct {
		Replicas *int32 `json:"replicas"`
		Selector *struct {
			MatchLabels map[string]string `json:"matchLabels"`
		} `json:"selector"`
		// Template is the pod template of a StatefulSet or Deployment as the
		// API returned it (the ConfigMap it mounts, its hash).
		Template json.RawMessage `json:"template"`
	} `json:"spec"`
	Status struct {
		ReadyReplicas      int32 `json:"readyReplicas"`
		Replicas           int32 `json:"replicas"`
		UpdatedReplicas    int32 `json:"updatedReplicas"`
		ObservedGeneration int64 `json:"observedGeneration"`
	} `json:"status"`
}

// owner returns the controlling owner of the object: "" if none, otherwise
// "Kind/name" and its uid.
func (e *existing) owner() (string, string) {
	for _, o := range e.Metadata.OwnerReferences {
		if o.Controller != nil && *o.Controller {
			return o.Kind + "/" + o.Name, o.UID
		}
	}
	return "", ""
}

func egressPath(ns, name string, sub ...string) string {
	return kube.Path(v1.Group, v1.Version, ns, v1.Plural, name, sub...)
}

// reconcile is one reconciliation of the Egress object ns/name. It returns
// when to reconcile again (0: on the regular schedule).
func (o *Operator) reconcile(ctx context.Context, ns, name string) (time.Duration, error) {
	// The default peers cluster needs the cluster identifier: nothing is
	// decided on a default that a passing error would change.
	if err := o.resolveKubeID(ctx); err != nil {
		return 0, err
	}
	var eg v1.Egress
	if err := o.kc.Get(ctx, egressPath(ns, name), &eg); err != nil {
		if kube.IsNotFound(err) {
			o.forget(ns, name)
			return 0, nil
		}
		return 0, err
	}
	n := names{ns: ns, egress: name}
	o.bindUID(n, eg.Metadata.UID)
	if eg.Metadata.DeletionTimestamp != nil {
		return o.finalize(ctx, &eg, n)
	}
	if !slices.Contains(eg.Metadata.Finalizers, Finalizer) {
		patch := obj{"metadata": obj{"finalizers": append(slices.Clone(eg.Metadata.Finalizers), Finalizer), "resourceVersion": eg.Metadata.ResourceVersion}}
		if err := o.kc.MergePatch(ctx, egressPath(ns, name), patch, &eg); err != nil {
			return 0, fmt.Errorf("finalizer: %w", err)
		}
	}
	work := withDefaults(&eg)
	if managedSpec(&work.Spec) {
		// The conflict check below reads the cache: until every watch scope
		// has been listed by this leader the holder of the cluster may simply
		// not be in it yet, and this object's controller would delete the
		// holder's slots as orphans. Nothing is decided before that.
		if !o.allSynced() {
			return cacheSyncRetry, nil
		}
		cluster := o.peersCluster(&work)
		if err := clusterTooLong(&work, cluster); err != nil {
			// Nothing is applied: the object needs spec.peers.cluster.
			in := &renderInput{eg: &work, n: n, lang: o.opt.Lang}
			rep, rerr := o.fetchReport(ctx, n, eg.Metadata.UID)
			o.setReport(n, rep, rerr)
			return o.writeStatus(ctx, &eg, in, ReasonInvalidSpec, i18n.M("op.invalid_spec", "error", err))
		}
		if c := o.claimCluster(&eg, cluster); c != nil {
			// Nothing is applied: the objects (and the controller, if it already
			// runs with another cluster) stay as they are.
			in := &renderInput{eg: &work, n: n, lang: o.opt.Lang}
			rep, err := o.fetchReport(ctx, n, eg.Metadata.UID)
			o.setReport(n, rep, err)
			return o.writeStatus(ctx, &eg, in, ReasonPeersClusterConflict,
				i18n.M("op.peers_conflict", "cluster", cluster, "other", c.other, "agent", c.agent))
		}
		work.Spec.Peers.Cluster = cluster
	}
	in, reason, m := o.prepare(ctx, &work, n, false)
	if reason == "" {
		// A server removed from spec.servers is remembered in the status
		// before the configuration without it is applied (leaving.go).
		retry, err := o.updateLeaving(ctx, &eg, in)
		if err != nil {
			return 0, err
		}
		if retry {
			return time.Second, nil
		}
		reason, m = o.applyAll(ctx, &work, in)
	}
	if reason != ReasonWaitingForPrevious {
		o.previousGone(n)
	}
	return o.writeStatus(ctx, &eg, in, reason, m)
}

// cacheSyncRetry is when an object with managed servers is reconciled again
// while a watch scope has not been listed yet.
const cacheSyncRetry = time.Second

// withDefaults returns a copy of the object with the spec defaults applied
// (the same as the CRD schema; an object written before a field existed gets
// it here). Objects with managed servers always get spec.peers.
func withDefaults(eg *v1.Egress) v1.Egress {
	work := *eg
	spec := eg.Spec
	if spec.Peers != nil {
		p := *spec.Peers
		spec.Peers = &p
	} else if managedSpec(&spec) {
		spec.Peers = &v1.PeersSpec{}
	}
	v1.Default(&spec)
	work.Spec = spec
	return work
}

// prepare collects everything render needs: checks, selectors of existing
// objects, Secrets, the controller state. A non-empty reason means the
// reconciliation stops here with that reason and message.
func (o *Operator) prepare(ctx context.Context, eg *v1.Egress, n names, decommission bool) (*renderInput, string, i18n.Message) {
	in := &renderInput{eg: eg, n: n, opNS: o.opt.OperatorNamespace, decommission: decommission, lang: o.opt.Lang,
		copiesImage: copiesImage(eg.Spec.Image, o.opt.Image), controllerImage: o.opt.Image,
		copiesSelector: n.selector(copiesApp), controllerSelector: n.selector(controllerApp),
		serviceAccount: n.controllerSA(), configGen: configGeneration(o.opt.Image, o.opt.Version)}
	if in.copiesImage == o.opt.Image {
		in.copiesBuild = o.opt.Version
	}
	// The checks of the objects to create are skipped on deletion: only the
	// controller configuration with decommission is written then, and a spec
	// that was never valid must not keep the slots at the agents (what the
	// controller reads is still checked by its own parser in controllerConfig).
	if !decommission {
		if err := validateSpec(&eg.Spec); err != nil {
			return in, ReasonInvalidSpec, i18n.M("op.invalid_spec", "error", err)
		}
		if !o.opt.AllowUnsafeSecurityContext {
			if errs := unsafeSecurityContexts(&eg.Spec); len(errs) > 0 {
				return in, ReasonInvalidSpec, i18n.M("op.invalid_spec", "error", specErrors(errs))
			}
		}
	}
	// Existing StatefulSet and Deployment: the selector is immutable, so theirs
	// is used; objects that do not belong to this Egress are left alone.
	var sts, dep existing
	for _, it := range []struct {
		group, res, name string
		sel              *map[string]string
		kind             string
		ex               *existing
	}{
		{"apps", "statefulsets", n.copies(), &in.copiesSelector, "StatefulSet", &sts},
		{"apps", "deployments", n.controller(), &in.controllerSelector, "Deployment", &dep},
	} {
		var ex existing
		err := o.kc.Get(ctx, kube.Path(it.group, "v1", n.ns, it.res, it.name), &ex)
		if kube.IsNotFound(err) {
			continue
		}
		if err != nil {
			return in, ReasonApplyFailed, i18n.M("op.apply_failed", "kind", it.kind, "name", it.name, "error", err)
		}
		if err := checkOwner(&ex, eg, it.kind, it.name); err != nil {
			reason, m, _ := o.ownerResult(n, err)
			return in, reason, m
		}
		if ex.Spec.Selector != nil && len(ex.Spec.Selector.MatchLabels) > 0 {
			*it.sel = ex.Spec.Selector.MatchLabels
		}
		*it.ex = ex
	}
	// Pods started from earlier templates read the configuration of their
	// own generation (configs.go).
	in.controllerLiveConfig = liveControllerConfig(n, dep.Spec.Template)
	in.copiesTemplate = sts.Spec.Template
	in.prevCopiesConfigs = previousConfigs(&sts, in.copiesCM())
	in.prevControllerConfigs = previousConfigs(&dep, in.controllerCM())
	// The controller's RBAC before the generated Secrets: a RoleBinding of
	// a deleted object of the same name tells that its Secrets may still be
	// there too (secretPrevious). Not on deletion: nothing is created for a
	// controller that is going away, and a binding of another owner must not
	// stop the release of the slots (the running controller needs no API
	// access to release them).
	if !decommission {
		if reason, m := o.ensureControllerRBAC(ctx, eg, n); reason != "" {
			return in, reason, m
		}
	}
	if eg.Spec.Peers != nil && in.managed() {
		in.clientSecret = eg.Spec.Peers.ClientSecretName
		if in.clientSecret == "" {
			in.clientSecret = n.peersClient()
			if err := o.ensureClientSecret(ctx, eg, n); err != nil {
				if reason, m, ok := o.ownerResult(n, err); ok {
					return in, reason, m
				}
				return in, ReasonApplyFailed, i18n.M("op.apply_failed", "kind", "Secret", "name", in.clientSecret, "error", err)
			}
		}
	}
	if eg.Spec.UI.Enabled {
		in.uiSession = eg.Spec.UI.SessionSecretRef
		if in.uiSession == nil {
			in.uiSession = &v1.SecretKeyRef{Name: n.uiSession(), Key: "session-secret"}
			if err := o.ensureSessionSecret(ctx, eg, n); err != nil {
				if reason, m, ok := o.ownerResult(n, err); ok {
					return in, reason, m
				}
				return in, ReasonApplyFailed, i18n.M("op.apply_failed", "kind", "Secret", "name", n.uiSession(), "error", err)
			}
		}
	}
	in.promote = eg.Spec.Rollout.Promote
	if v := strings.TrimSpace(eg.Metadata.Annotations[AnnPromote]); v != "" {
		in.promote, in.promoteAnnotated = v, true
	}
	rep, err := o.fetchReport(ctx, n, eg.Metadata.UID)
	o.setReport(n, rep, err)
	in.expectedCopies = o.expectedCopies(eg, n, rep)
	if decommission {
		return in, "", i18n.Message{}
	}
	// The previous configurations are deleted once no pod can read them:
	// the workload is on its current template and no pod, by the
	// controller's pod lists, mounts them any more (configs.go); until then
	// spec changes do not reach the pods that do (applyAll says so).
	if len(in.prevControllerConfigs) > 0 {
		in.prevControllerConfigs, in.oldControllers = o.retireUnmounted(ctx, eg, in, rep, true,
			workloadSettled(&dep, in.controllerCM()), in.prevControllerConfigs)
	}
	if len(in.prevCopiesConfigs) > 0 {
		in.prevCopiesConfigs, in.oldCopies = o.retireUnmounted(ctx, eg, in, rep, false,
			workloadSettled(&sts, in.copiesCM()) && instancesSettled(&sts, rep), in.prevCopiesConfigs)
	}
	return in, "", i18n.Message{}
}

// retireUnmounted deletes the previous ConfigMaps of the instances or of the
// controller (controllers) that no pod mounts any more, when the workload
// is settled on its current template, and returns those that stay; old
// tells that pods of a previous generation are still there (the workload is
// not settled, or a listed pod still mounts one of them).
func (o *Operator) retireUnmounted(ctx context.Context, eg *v1.Egress, in *renderInput, rep *engineReport, controllers, settled bool,
	list []string) (left []string, old bool) {
	if !settled {
		return list, true
	}
	free, mounted, known := unmounted(rep, controllers, list)
	if !known {
		// The pods are not known: nothing is deleted, nothing is claimed.
		return list, false
	}
	left = append(mounted, o.retireConfigs(ctx, eg, in, free)...)
	slices.Sort(left)
	return left, len(mounted) > 0
}

// expectedCopies is the number of instances the PodDisruptionBudget of the
// instances is computed from: what the controller reports. A controller that
// is not reachable or has just started does not know it; then the last
// number it told stays (the operator's memory, after an operator restart the
// object status), so that the budget is never lowered for lack of data. 0:
// never known.
func (o *Operator) expectedCopies(eg *v1.Egress, n names, rep *engineReport) int {
	s := o.st(n)
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, starting := rep.starting(); rep != nil && !starting && !rep.Summary.InstancesExpectedPending && rep.Summary.InstancesExpected > 0 {
		s.expected = rep.Summary.InstancesExpected
		return s.expected
	}
	if s.expected == 0 && eg.Status != nil {
		s.expected = int(eg.Status.Copies.Desired)
	}
	return s.expected
}

// validateSpec runs the checks beyond the CRD schema (what the schema cannot
// express), plus the language fields for objects written before the schema
// knew them.
func validateSpec(s *v1.EgressSpec) error {
	var errs specErrors
	for _, f := range []struct{ field, value string }{
		{"spec.language", s.Language}, {"spec.notifications.language", s.Notifications.Language},
	} {
		if f.value != "" && f.value != string(i18n.EN) && f.value != string(i18n.RU) {
			errs = append(errs, i18n.Errorf("op.spec.language", "field", f.field, "lang", f.value))
		}
	}
	for _, sv := range s.Servers {
		if sv.Agent != nil && len(sv.Agent.Pins) > 0 {
			if _, err := client.ParsePins(sv.Agent.Pins); err != nil {
				errs = append(errs, fmt.Errorf("servers[%s].agent.pins: %w", sv.Name, err))
			}
		}
		if sv.KeySource == "managed" && sv.Agent != nil && len(sv.Agent.Pins) == 0 && (s.Peers == nil || s.Peers.CASecretRef == nil) {
			errs = append(errs, i18n.Errorf("op.spec.agent_unverified", "server", sv.Name))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return errs
}

// specErrors is a list of spec errors that renders in any language, one per
// line (like errors.Join).
type specErrors []error

func (e specErrors) Error() string { return e.Localize(i18n.Default) }

// Localize implements i18n.Localizer.
func (e specErrors) Localize(l i18n.Lang) string {
	out := make([]string, len(e))
	for i, err := range e {
		out[i] = i18n.Text(l, err)
	}
	return strings.Join(out, "\n")
}

func (e specErrors) Unwrap() []error { return e }

// applyAll server-side applies all objects and removes the disabled ones.
func (o *Operator) applyAll(ctx context.Context, eg *v1.Egress, in *renderInput) (string, i18n.Message) {
	objs, err := render(in)
	if err != nil {
		return ReasonInvalidSpec, i18n.M("op.invalid_spec", "error", err)
	}
	for _, d := range objs {
		if err := o.applyOne(ctx, eg, in, d); err != nil {
			if reason, m, ok := o.ownerResult(in.n, err); ok {
				return reason, m
			}
			return ReasonApplyFailed, i18n.M("op.apply_failed", "kind", d.kind(), "name", d.name, "error", err)
		}
	}
	rendered := map[string]bool{}
	for _, d := range objs {
		rendered[d.resource+"/"+d.name] = true
	}
	for _, d := range optionalObjects(in.n) {
		if rendered[d.resource+"/"+d.name] {
			continue
		}
		path := kube.Path(d.group, d.version, in.n.ns, d.resource, d.name)
		var ex existing
		if err := o.kc.Get(ctx, path, &ex); err != nil {
			continue
		}
		if _, uid := ex.owner(); uid == eg.Metadata.UID {
			if err := o.kc.Delete(ctx, path, ex.Metadata.UID); err != nil {
				return ReasonApplyFailed, i18n.M("op.apply_failed", "kind", d.kind(), "name", d.name, "error", err)
			}
		}
	}
	// Reconciled, but not everywhere in effect yet: the pods of the previous
	// generation keep their configuration until they are replaced.
	switch {
	case in.oldCopies:
		return ReasonReconciled, i18n.M("op.reconciled.copies", "generation", eg.Metadata.Generation)
	case in.oldControllers:
		return ReasonReconciled, i18n.M("op.reconciled.ctl", "generation", eg.Metadata.Generation)
	}
	return ReasonReconciled, i18n.M("op.reconciled", "generation", eg.Metadata.Generation)
}

// ownedByOtherError: the object belongs to another owner and is left alone.
type ownedByOtherError struct{ msg i18n.Message }

func (e *ownedByOtherError) Error() string { return e.msg.String() }

// Localize implements i18n.Localizer.
func (e *ownedByOtherError) Localize(l i18n.Lang) string { return e.msg.In(l) }

func (o *Operator) applyOne(ctx context.Context, eg *v1.Egress, in *renderInput, d desired) error {
	path := kube.Path(d.group, d.version, in.n.ns, d.resource, d.name)
	var ex existing
	err := o.kc.Get(ctx, path, &ex)
	switch {
	case kube.IsNotFound(err):
		if d.kind() == "StatefulSet" {
			return o.createStatefulSet(ctx, in, d, path)
		}
	case err != nil:
		return err
	default:
		if err := checkOwner(&ex, eg, d.kind(), d.name); err != nil {
			return err
		}
		if d.kind() == "StatefulSet" && ex.Spec.Replicas != nil && !replicasHandedOver(&ex, o.kc.FieldManager()) {
			// The hand-over at creation did not happen (its apply failed):
			// an apply without replicas would remove the field, that is,
			// set the StatefulSet to one replica. It is repeated first.
			if err := o.handOverReplicas(ctx, in, d.name, path, *ex.Spec.Replicas); err != nil {
				return err
			}
		}
	}
	var out any // the answer is read only for the StatefulSet (its template)
	var sts existing
	if d.kind() == "StatefulSet" {
		out = &sts
	}
	if err := o.kc.Apply(ctx, path, d.body, out); err != nil {
		return err
	}
	if len(sts.Spec.Template) > 0 {
		in.copiesTemplate = sts.Spec.Template
	}
	if d.kind() == "Deployment" && err == nil {
		o.setCtlReady(in.n, ex.Status.ReadyReplicas)
	}
	if d.resource == "configmaps" && d.name == in.controllerCM() && in.peersOn() {
		in.appliedCluster = in.eg.Spec.Peers.Cluster
	}
	return nil
}

// notOwned is the message for an object of the name the operator would use
// that does not belong to the Egress: owned by another object (owner
// "Kind/name") or by nothing (created by hand or by another tool). The
// operator never takes such an object over.
func notOwned(kind, name, owner string) i18n.Message {
	if owner == "" {
		return i18n.M("op.not_owned", "kind", kind, "name", name)
	}
	return i18n.M("op.owned_by_other", "kind", kind, "name", name, "owner", owner)
}

// clone is a deep copy of an object through JSON.
func clone(m obj) obj {
	b, _ := json.Marshal(m)
	var out obj
	_ = json.Unmarshal(b, &out)
	return out
}

// createStatefulSet creates a new StatefulSet: it is applied with the initial
// spec.replicas, then the field is handed over to a separate manager (as in
// the Kubernetes documentation, "Transferring ownership") so that later
// applies without replicas do not reset it; from then on the controller owns
// the number.
func (o *Operator) createStatefulSet(ctx context.Context, in *renderInput, d desired, path string) error {
	initial := int32(0)
	if in.eg.Spec.Copies.Mode == "fixed" {
		initial = in.eg.Spec.Copies.Count
	}
	body := maps.Clone(d.body)
	spec := maps.Clone(body["spec"].(obj))
	spec["replicas"] = initial
	body["spec"] = spec
	if err := o.kc.Apply(ctx, path, body, nil); err != nil {
		return err
	}
	// If this apply fails, the next pass repeats it before its own apply
	// (applyOne, replicasHandedOver).
	return o.handOverReplicas(ctx, in, d.name, path, initial)
}

// handOverReplicas applies spec.replicas as replicasOwner, so that the
// operator's applies, which leave the field out, do not remove it.
func (o *Operator) handOverReplicas(ctx context.Context, in *renderInput, name, path string, replicas int32) error {
	handover := obj{"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": obj{"name": name, "namespace": in.n.ns}, "spec": obj{"replicas": replicas}}
	return o.kc.ApplyAs(ctx, path, replicasOwner, handover, nil)
}

// replicasHandedOver reports whether spec.replicas of a StatefulSet has an
// owner besides the operator (its field manager op): replicasOwner, the
// controller, the scale subresource, a kubectl scale. False only when the
// operator is its sole owner, which happens when the hand-over at creation
// failed. An object without managedFields (an API server that does not
// report them) counts as handed over: nothing is known, nothing is done.
func replicasHandedOver(ex *existing, op string) bool {
	if len(ex.Metadata.ManagedFields) == 0 {
		return true
	}
	ours := false
	for _, mf := range ex.Metadata.ManagedFields {
		var f struct {
			Spec map[string]json.RawMessage `json:"f:spec"`
		}
		if json.Unmarshal(mf.FieldsV1, &f) != nil {
			continue
		}
		if _, ok := f.Spec["f:replicas"]; !ok {
			continue
		}
		if mf.Manager != op {
			return true
		}
		ours = true
	}
	return !ours
}

// secretRecheck is how often the operator makes sure a Secret it generated
// still exists. It cannot read Secrets (no get permission), so the check is
// another create: 409 means "it is there". Without it a Secret deleted by
// hand would stay missing, and the pods that mount it in ContainerCreating,
// until the operator restarts.
const secretRecheck = time.Minute

// secretDue reports whether the generated Secret f is to be created (or
// checked by a create) now.
func (o *Operator) secretDue(n names, f string) bool {
	s := o.st(n)
	o.mu.Lock()
	defer o.mu.Unlock()
	at, ok := s.secrets[f]
	return !ok || o.now().Sub(at) >= secretRecheck
}

func (o *Operator) secretSeen(n names, f string) {
	s := o.st(n)
	now := o.now()
	o.mu.Lock()
	defer o.mu.Unlock()
	if s.secrets == nil {
		s.secrets = map[string]time.Time{}
	}
	s.secrets[f] = now
}

// ensureClientSecret creates the controller's self-signed client key pair
// for the bannin agents if it does not exist (409: it does), and makes sure
// of that again every secretRecheck. The operator never reads it (it has no
// get permission on Secrets): the controller reports the fingerprint.
func (o *Operator) ensureClientSecret(ctx context.Context, eg *v1.Egress, n names) error {
	if !o.secretDue(n, "client-secret") {
		return nil
	}
	certPEM, keyPEM, pin, err := client.GenerateKeyPair(client.KeygenOptions{Name: n.egress + "-controller"})
	if err != nil {
		return err
	}
	sec := obj{"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/tls",
		"metadata": withAnn(metaOwned(eg, n, n.peersClient(), controllerApp), obj{AnnFingerprint: pin.String()}),
		"data":     obj{"tls.crt": base64.StdEncoding.EncodeToString(certPEM), "tls.key": base64.StdEncoding.EncodeToString(keyPEM)}}
	err = o.kc.Create(ctx, kube.Path("", "v1", n.ns, "secrets", ""), sec, nil)
	switch {
	case err == nil:
		o.secretMade(n, "client-secret")
		o.event(ctx, eg, "Normal", ReasonClientKeyGenerated, i18n.M("op.client_key_generated", "name", n.peersClient(), "pin", pin.String(), "cluster", eg.Spec.Peers.Cluster))
	case kube.IsAlreadyExists(err):
		if err := o.secretPrevious(n, "client-secret", n.peersClient()); err != nil {
			return err
		}
	default:
		return err
	}
	o.secretSeen(n, "client-secret")
	return nil
}

func (o *Operator) ensureSessionSecret(ctx context.Context, eg *v1.Egress, n names) error {
	if !o.secretDue(n, "ui-session") {
		return nil
	}
	b := make([]byte, 48)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	sec := obj{"apiVersion": "v1", "kind": "Secret", "type": "Opaque", "metadata": metaOwned(eg, n, n.uiSession(), controllerApp),
		"data": obj{"session-secret": base64.StdEncoding.EncodeToString([]byte(base64.RawURLEncoding.EncodeToString(b)))}}
	err := o.kc.Create(ctx, kube.Path("", "v1", n.ns, "secrets", ""), sec, nil)
	if err == nil {
		o.secretMade(n, "ui-session")
		o.event(ctx, eg, "Normal", ReasonSecretCreated, i18n.M("op.secret_created", "name", n.uiSession(), "what", i18n.M("op.secret.ui_session")))
	} else if !kube.IsAlreadyExists(err) {
		return err
	} else if err := o.secretPrevious(n, "ui-session", n.uiSession()); err != nil {
		return err
	}
	o.secretSeen(n, "ui-session")
	return nil
}

// secretMade records that this object created its generated Secret f.
func (o *Operator) secretMade(n names, f string) {
	s := o.st(n)
	o.mu.Lock()
	defer o.mu.Unlock()
	if s.secretsMade == nil {
		s.secretsMade = map[string]bool{}
	}
	s.secretsMade[f] = true
}

// secretPrevious decides about a generated Secret that already exists.
// Whose it is cannot be read: the operator may only create Secrets
// (charts/watari/templates/rbac.yaml), never get them. So it is judged by
// what the operator saw: if this object found dependents of a deleted
// Egress of the same name (ownerResult) and has not created this Secret
// itself, the Secret is most likely that object's too, and the operator
// waits for the garbage collector to remove it (a *previousError, at most
// previousWaitMax from the first such dependent), then creates its own.
// Otherwise (an object of an earlier operator, an operator restart, a wait
// that outlasted previousWaitMax) the Secret is used, as before.
func (o *Operator) secretPrevious(n names, f, name string) error {
	s := o.st(n)
	now := o.now()
	o.mu.Lock()
	defer o.mu.Unlock()
	if s.secretsMade[f] || s.previousSeen.IsZero() || now.Sub(s.previousSeen) >= previousWaitMax {
		return nil
	}
	return &previousError{kind: "Secret", name: name}
}

func metaOwned(eg *v1.Egress, n names, name, app string) obj {
	return obj{"name": name, "namespace": n.ns, "labels": n.commonLabels(app), "ownerReferences": []obj{ownerRef(eg)}}
}

func withAnn(m obj, ann obj) obj {
	m["annotations"] = ann
	return m
}

// fetchReport is GET /status of the controller through its Service. The
// request asks for the operator language (?lang=), so the texts the operator
// copies into conditions and status (issue texts, rollout phase and hint,
// planned changes, decommission state) are in the same language as its own.
// A controller that does not know the parameter ignores it.
//
// The answer of a controller that serves another object (its
// controller.object_uid is not uid: the controller of a deleted object of
// the same name, still terminating behind the same Service) is not this
// object's state: it is dropped, nil and no error, so the object shows the
// state of a controller that has not answered yet. A controller older than
// 1.9.0-rc.5 does not tell the UID and is taken at its word, as before.
func (o *Operator) fetchReport(ctx context.Context, n names, uid string) (*engineReport, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, withLang(o.statusURL(n), o.opt.Lang), nil)
	if err != nil {
		return nil, err
	}
	resp, err := o.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	var rep engineReport
	if err := json.NewDecoder(bytes.NewReader(b)).Decode(&rep); err != nil {
		return nil, err
	}
	if got := rep.Controller.ObjectUID; got != "" && uid != "" && got != uid {
		if o.once(n, "foreign-status") {
			o.log.Info("status answered by the controller of another object of the same name (still terminating); ignored until this object's controller answers",
				"egress", n.ns+"/"+n.egress, "uid", uid, "answered_for", got)
		}
		return nil, nil
	}
	return &rep, nil
}

// withLang adds ?lang=<l> to a URL.
func withLang(raw string, l i18n.Lang) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	q.Set(i18n.QueryParam, string(l))
	u.RawQuery = q.Encode()
	return u.String()
}

func (o *Operator) statusURL(n names) string {
	if o.opt.StatusURL != nil {
		return o.opt.StatusURL(n.ns, n.egress)
	}
	return fmt.Sprintf("http://%s.%s.svc:%d/status", n.controller(), n.ns, adminPort)
}

// writeStatus writes the object status, only when it has changed in
// substance.
func (o *Operator) writeStatus(ctx context.Context, eg *v1.Egress, in *renderInput, reason string, m i18n.Message) (time.Duration, error) {
	rep, pollErr := o.report(in.n)
	msgs := map[string]i18n.Message{}
	var peers *v1.PeersStatus
	// A server still being removed keeps the peers status after the last
	// managed server is gone (leaving.go).
	leavingKept := eg.Status != nil && eg.Status.Peers != nil && len(eg.Status.Peers.Leaving) > 0
	if in.eg.Spec.Peers != nil && in.managed() || leavingKept {
		// The cluster the controller was given: the one just applied, otherwise
		// the previous one (nothing applied: a conflict, an error).
		peers = &v1.PeersStatus{Cluster: cmp.Or(in.appliedCluster, heldCluster(eg)), ClientSecretName: in.clientSecret}
		if eg.Status != nil && eg.Status.Peers != nil {
			if peers.ClientSecretName == "" {
				peers.ClientSecretName = eg.Status.Peers.ClientSecretName
			}
			// Where slots were seen is kept for the life of the object: the
			// deletion waits only for those agents. The servers being
			// removed are kept as updateLeaving left them.
			peers.SlotsHeldAt = slices.Clone(eg.Status.Peers.SlotsHeldAt)
			peers.Leaving = slices.Clone(eg.Status.Peers.Leaving)
		}
	}
	st := buildStatus(statusInput{eg: eg, rep: rep, pollErr: pollErr, ctlReady: o.ctlReady(in.n), statusURL: o.statusURL(in.n),
		applyReason: reason, applyMsg: m, peers: peers, now: o.now(), prev: eg.Status, lang: o.opt.Lang, msgs: msgs,
		hold: o.holdState(in.n, rep), template: in.copiesTemplate, restHash: o.restState(in.n, rep),
		pendingSince: o.pendingSince(in.n, eg.Status), pendingHold: o.pendingHold})
	changed := eg.Status == nil || !sameStatus(eg.Status, st)
	follow := o.followAfter(in.n, st, changed)
	if !changed {
		o.flushStartEvent(ctx, eg, in.n, st, msgs)
		if reason == ReasonWaitingForPrevious {
			return previousRetry, nil
		}
		return follow, nil
	}
	upd := *eg
	upd.Status = st
	if err := o.kc.Request(ctx, http.MethodPut, egressPath(eg.Metadata.Namespace, eg.Metadata.Name, "status"), nil, "", upd, nil); err != nil {
		if kube.IsConflict(err) {
			return time.Second, nil
		}
		return 0, fmt.Errorf("status: %w", err)
	}
	o.notePending(in.n, st)
	// The events tell a change of the status, so they are written once it
	// is stored: a write that failed (409: the object changed meanwhile) is
	// repeated, and the events would be repeated with it.
	o.transitionEvents(ctx, eg, in.n, st, msgs)
	o.flushStartEvent(ctx, eg, in.n, st, msgs)
	o.joinEvents(ctx, eg, st)
	o.serverEvents(ctx, eg, st)
	o.pendingEvent(ctx, eg, st)
	o.limitEvents(ctx, eg, st)
	return retryAfter(reason, follow), nil
}

// retryAfter is when to reconcile again after a reconciliation that ended
// with reason: soon while the objects of a deleted object of the same name
// are being removed, in 30 s after another failure, else follow.
func retryAfter(reason string, follow time.Duration) time.Duration {
	switch reason {
	case ReasonReconciled:
		return follow
	case ReasonWaitingForPrevious:
		return previousRetry
	}
	return 30 * time.Second
}

// sameStatus compares two statuses ignoring the poll time (otherwise status
// would be written on every reconciliation).
func sameStatus(a, b *v1.EgressStatus) bool {
	ac, bc := *a, *b
	ac.Controller.LastPollTime, bc.Controller.LastPollTime = "", ""
	return reflect.DeepEqual(ac, bc)
}

// transitionEvents writes a Kubernetes event when the reason of the Ready,
// Reconciled or CapacityLimited condition changes. The event message is the
// condition message (in the operator language); the log line gets the same
// message in English (texts that came from the controller stay as received).
//
// The start of a new object is not news: until it has been ready once
// (status.firstReadyTime), a Ready reason of an object coming up
// (startReasons: the controller starting, instances and tunnels coming up)
// writes no event unless it lasts startQuietFor; the registration state
// and then AllHealthy are what the events tell.
func (o *Operator) transitionEvents(ctx context.Context, eg *v1.Egress, n names, st *v1.EgressStatus, msgs map[string]i18n.Message) {
	for _, typ := range []string{v1.CondReconciled, v1.CondReady, v1.CondCapacityLimited} {
		now, prev := condition(st, typ), condition(eg.Status, typ)
		if now == nil || (prev != nil && prev.Reason == now.Reason && prev.Status == now.Status) {
			continue
		}
		if typ == v1.CondReady && o.holdStartEvent(n, st, now.Reason) {
			continue
		}
		// For CapacityLimited the bad state is True, and "fits" is news only
		// after a limit (not on the first status of an object).
		bad := "False"
		if typ == v1.CondCapacityLimited {
			bad = "True"
			if prev == nil && now.Status != bad {
				continue
			}
		}
		kind := "Normal"
		if now.Status == bad && (typ != v1.CondReady || !waitingReasons[now.Reason]) &&
			(typ != v1.CondReconciled || now.Reason != ReasonWaitingForPrevious) {
			kind = "Warning"
		}
		logText := now.Message
		if m, ok := msgs[typ]; ok {
			logText = m.In(i18n.EN)
		}
		o.eventText(ctx, eg, kind, now.Reason, now.Message, logText)
	}
}

// startReasons are the Ready reasons of an object that is coming up: the
// controller is not reachable yet (its Service was created a moment ago) or
// has just started, the agents have not been asked yet, the instances and
// their tunnels are not up yet (also right after the registration at an
// agent). Controller issue kinds through camel.
var startReasons = map[string]bool{
	ReasonControllerUnreachable: true, ReasonControllerStarting: true,
	"NoPollYet": true, "NoAnswerYet": true, "AgentNotAskedYet": true, ReasonTunnelsStarting: true,
	"NoInstances": true, "NoInstancesReachable": true, "NoHealthyTunnels": true,
	"InstancesMissing": true, "InstanceNotReady": true, "InstanceNeverAnswered": true,
	"UpstreamDown": true, "UpstreamPartial": true,
}

// startQuietFor is how long a start reason of a never-ready object is held
// back from the events: the instances are up within a minute or two of the
// start or of the registration (50–100 s were measured), so a state that
// lasts longer is a problem worth an event.
const startQuietFor = 3 * time.Minute

// holdStartEvent reports whether the Ready event with this reason is held
// back: the object has never been ready and the reason is a start reason,
// for less than startQuietFor since the held run began. A reason outside
// startReasons ends the run (the next start reason begins a new one); once
// a run has outlasted startQuietFor, the events are written as usual until
// the object is ready.
func (o *Operator) holdStartEvent(n names, st *v1.EgressStatus, reason string) bool {
	s := o.st(n)
	now := o.now()
	o.mu.Lock()
	defer o.mu.Unlock()
	if st.FirstReadyTime != "" || s.startLoud || !startReasons[reason] {
		s.startHeld = time.Time{}
		return false
	}
	if s.startHeld.IsZero() {
		s.startHeld = now
	}
	if now.Sub(s.startHeld) < startQuietFor {
		return true
	}
	s.startHeld, s.startLoud = time.Time{}, true
	return false
}

// flushStartEvent writes the held Ready event once its run has outlasted
// startQuietFor while the reason stays the same (no transition would write
// it then).
func (o *Operator) flushStartEvent(ctx context.Context, eg *v1.Egress, n names, st *v1.EgressStatus, msgs map[string]i18n.Message) {
	c := condition(st, v1.CondReady)
	if c == nil {
		return
	}
	s := o.st(n)
	now := o.now()
	o.mu.Lock()
	due := !s.startHeld.IsZero() && now.Sub(s.startHeld) >= startQuietFor && st.FirstReadyTime == "" && !s.startLoud && startReasons[c.Reason]
	if due {
		s.startHeld, s.startLoud = time.Time{}, true
	}
	o.mu.Unlock()
	if !due {
		return
	}
	kind := "Normal"
	if c.Status == "False" && !waitingReasons[c.Reason] {
		kind = "Warning"
	}
	logText := c.Message
	if m, ok := msgs[v1.CondReady]; ok {
		logText = m.In(i18n.EN)
	}
	o.eventText(ctx, eg, kind, c.Reason, c.Message, logText)
}

// joinEvents writes a Kubernetes event when the controller reports a new
// outcome of a join token at a server's agent: AgentJoined (the agent
// registered the controller's key) or AgentJoinFailed (it refused the token).
func (o *Operator) joinEvents(ctx context.Context, eg *v1.Egress, st *v1.EgressStatus) {
	prev := map[string]string{}
	if eg.Status != nil {
		for _, s := range eg.Status.Servers {
			prev[s.Name] = s.AgentJoin
		}
	}
	for _, s := range st.Servers {
		if s.AgentJoin == prev[s.Name] {
			continue
		}
		switch s.AgentJoin {
		case joinJoined:
			o.event(ctx, eg, "Normal", ReasonAgentJoined, i18n.M("op.agent_joined", "server", s.Name))
		case joinFailed:
			// The text came from the controller, already in the operator language.
			m := i18n.M("op.agent_join_failed", "server", s.Name, "error", s.AgentJoinMessage)
			o.eventText(ctx, eg, "Warning", ReasonAgentJoinFailed, m.In(o.opt.Lang), m.In(i18n.EN))
		}
	}
}

// serverEvents writes one Normal event ServerAdded when a working object
// gets a server (status.servers gains a name it did not have), and one
// Normal event ServerIntroduced when a server being introduced is healthy
// on every instance (a 1.9.0 controller tells status.servers[].introducing).
// The problems of a server being introduced do not count meanwhile (the
// controller), so nothing else is said about it.
func (o *Operator) serverEvents(ctx context.Context, eg *v1.Egress, st *v1.EgressStatus) {
	if eg.Status == nil || len(eg.Status.Servers) == 0 || len(st.Servers) == 0 {
		return // the first status of an object: its servers are not news
	}
	prev := map[string]v1.ServerStatus{}
	for _, s := range eg.Status.Servers {
		prev[s.Name] = s
	}
	for _, s := range st.Servers {
		p, had := prev[s.Name]
		switch {
		case !had:
			o.event(ctx, eg, "Normal", ReasonServerAdded, i18n.M("op.server_added", "server", s.Name))
		case p.Introducing && !s.Introducing && s.State == "healthy":
			o.event(ctx, eg, "Normal", ReasonServerIntroduced, i18n.M("op.server_introduced", "server", s.Name))
		}
	}
}

// pendingEvent writes one Normal event ScalingPostponed when a change of the
// number of instances starts to wait (status.copies.pending appears, or now
// names another change): kubectl describe tells that the change was
// accepted, why it waits and until when. A change that keeps waiting (its
// reason or time may move) writes nothing more.
func (o *Operator) pendingEvent(ctx context.Context, eg *v1.Egress, st *v1.EgressStatus) {
	pc := st.Copies.Pending
	if pc == nil {
		return
	}
	if eg.Status != nil {
		if prev := eg.Status.Copies.Pending; prev != nil && prev.From == pc.From && prev.To == pc.To {
			return
		}
	}
	// The text came from the controller, already in the operator language.
	o.eventText(ctx, eg, "Normal", ReasonScalingPostponed, pc.Message, pc.Message)
}

// limitEvents writes one Warning event when a slot limit at an agent
// becomes lower than what the object may need (status.peers.limitWarnings
// gets a server and reason it did not have): said once, before the limit is
// hit. A warning that stays (its numbers may move) writes nothing more.
func (o *Operator) limitEvents(ctx context.Context, eg *v1.Egress, st *v1.EgressStatus) {
	if st.Peers == nil {
		return
	}
	had := map[string]bool{}
	if eg.Status != nil && eg.Status.Peers != nil {
		for _, w := range eg.Status.Peers.LimitWarnings {
			had[w.Server+"/"+w.Reason] = true
		}
	}
	for _, w := range st.Peers.LimitWarnings {
		if had[w.Server+"/"+w.Reason] {
			continue
		}
		// The text came from the controller, already in the operator language.
		o.eventText(ctx, eg, "Warning", w.Reason, w.Message, w.Message)
	}
}

// finalize handles deletion: the controller releases the slots at the agents
// (accounts.decommission), then the finalizer is removed; the Kubernetes
// garbage collector deletes the objects through ownerReferences.
func (o *Operator) finalize(ctx context.Context, eg *v1.Egress, n names) (time.Duration, error) {
	if !slices.Contains(eg.Metadata.Finalizers, Finalizer) {
		return 0, nil
	}
	work := withDefaults(eg)
	spec := work.Spec
	release := spec.Deletion.ReleaseSlots == nil || *spec.Deletion.ReleaseSlots
	in := &renderInput{eg: &work, n: n, lang: o.opt.Lang}
	// The slots are released in the cluster the controller was given; an
	// object that never got one (for example, blocked by a peers cluster
	// conflict from the start) gets the cluster it asks for only if no other
	// object has the right to it: otherwise the release would delete that
	// object's slots.
	cluster := heldCluster(eg)
	if cluster == "" && spec.Peers != nil && in.managed() {
		if !o.allSynced() {
			return cacheSyncRetry, nil // the conflict check needs the whole cache
		}
		cluster = o.peersCluster(&work)
		if clusterTooLong(&work, cluster) != nil || o.claimCluster(eg, cluster) != nil {
			cluster = ""
		}
	}
	// Servers still being removed are released with the rest, also when no
	// managed server is left.
	var leaving []v1.PeersLeaving
	if eg.Status != nil && eg.Status.Peers != nil {
		leaving = eg.Status.Peers.Leaving
	}
	if !release || cluster == "" || (spec.Peers == nil || !in.managed()) && len(leaving) == 0 {
		o.event(ctx, eg, "Normal", ReasonSlotsReleaseSkipped, i18n.M("op.slots_release_skipped"))
		return 0, o.dropFinalizer(ctx, eg)
	}
	if work.Spec.Peers == nil {
		work.Spec.Peers = &v1.PeersSpec{}
	}
	work.Spec.Peers.Cluster = cluster
	timeout, _ := time.ParseDuration(string(spec.Deletion.Timeout))
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	since, _ := time.Parse(time.RFC3339, *eg.Metadata.DeletionTimestamp)
	// The controller's Deployment is being deleted or is gone (the namespace is
	// being deleted, or foreground deletion): it can no longer release the
	// slots, so the operator waits only briefly.
	gone := o.controllerGone(ctx, n)
	if gone {
		timeout = min(timeout, controllerGoneGrace)
	}
	in, reason, text := o.prepare(ctx, &work, n, true)
	// Servers still leaving: their slots are released with the rest.
	in.leaving = leaving
	o.leavingPeers(eg, in)
	if reason == "" {
		// Only the controller config (with decommission): nothing else is
		// rendered or touched (the instance configuration and the workloads
		// may be invalid for this spec). It goes to the ConfigMap the
		// Deployment mounts now: the Deployment is not applied here, so right
		// after an operator upgrade that is still the one of the previous
		// generation. A ConfigMap of that name that is not this object's is
		// never written.
		text = o.writeDecommission(ctx, eg, in)
	}
	rep, pollErr := o.report(n)
	// State of the release for the event: the controller's decommission text
	// (already in the operator language, see fetchReport), otherwise the poll
	// error or the error of this step.
	state := text
	if pollErr != "" {
		state = i18n.Plain(pollErr)
	}
	if rep != nil {
		state = i18n.Plain(rep.Accounts.DecommissionText)
	}
	switch {
	case rep != nil && rep.Accounts.Decommission && rep.Accounts.Decommissioned:
		o.event(ctx, eg, "Normal", ReasonSlotsReleased, i18n.M("op.slots_released", "text", state))
		return 0, o.dropFinalizer(ctx, eg)
	case o.now().Sub(since) > timeout && gone:
		o.event(ctx, eg, "Warning", ReasonSlotsReleaseAbandoned, i18n.M("op.slots_release_abandoned", "timeout", i18n.Compact(timeout), "text", state,
			"left", slotsLeft(eg, cluster)))
		return 0, o.dropFinalizer(ctx, eg)
	case o.now().Sub(since) > timeout:
		o.event(ctx, eg, "Warning", ReasonSlotsReleaseTimeout, i18n.M("op.slots_release_timeout", "timeout", i18n.Compact(timeout), "text", state,
			"left", slotsLeft(eg, cluster)))
		return 0, o.dropFinalizer(ctx, eg)
	}
	if state.IsZero() || state.In(o.opt.Lang) == "" {
		state = i18n.M("op.slots_release_waiting")
	}
	if o.once(n, "releasing") {
		o.event(ctx, eg, "Normal", ReasonSlotsReleasing, i18n.M("op.slots_releasing", "text", state))
	}
	return 5 * time.Second, nil
}

// writeDecommission applies the controller configuration with decommission
// to the ConfigMap the live controller Deployment mounts (the one of this
// generation when none); a non-empty message: it was not written.
func (o *Operator) writeDecommission(ctx context.Context, eg *v1.Egress, in *renderInput) i18n.Message {
	ctl, err := controllerConfig(in)
	if err != nil {
		return i18n.ErrMessage(i18n.Wrap(err, "op.render.controller_config"))
	}
	name := cmp.Or(in.controllerLiveConfig, in.controllerCM())
	path := kube.Path("", "v1", in.n.ns, "configmaps", name)
	var ex existing
	switch err := o.kc.Get(ctx, path, &ex); {
	case kube.IsNotFound(err):
	case err != nil:
		return i18n.ErrMessage(err)
	default:
		if err := checkOwner(&ex, eg, "ConfigMap", name); err != nil {
			_, m, _ := o.ownerResult(in.n, err)
			return m
		}
	}
	if err := o.kc.Apply(ctx, path, configMap(in, name, controllerApp, "controller.yaml", ctl).body, nil); err != nil {
		return i18n.ErrMessage(err)
	}
	return i18n.Message{}
}

// slotsLeft says where slots of the cluster may be left behind when the
// deletion stops waiting: the servers where the controller reported slots
// (status.peers.slotsHeldAt) and the command that removes them there.
func slotsLeft(eg *v1.Egress, cluster string) i18n.Message {
	var at []string
	if eg.Status != nil && eg.Status.Peers != nil {
		at = eg.Status.Peers.SlotsHeldAt
	}
	if len(at) == 0 {
		return i18n.M("op.slots_left_none")
	}
	return i18n.M("op.slots_left", "servers", strings.Join(at, ", "), "command", controller.DeleteSlotsCommand(cluster))
}

// controllerGoneGrace is how long deletion waits for the slot release when
// the controller's Deployment is already being deleted.
const controllerGoneGrace = 30 * time.Second

// controllerGone reports whether the controller's Deployment is gone or being
// deleted (an API error counts as "not gone").
func (o *Operator) controllerGone(ctx context.Context, n names) bool {
	var d struct {
		Metadata struct {
			DeletionTimestamp *string `json:"deletionTimestamp"`
		} `json:"metadata"`
	}
	err := o.kc.Get(ctx, kube.Path("apps", "v1", n.ns, "deployments", n.controller()), &d)
	return kube.IsNotFound(err) || (err == nil && d.Metadata.DeletionTimestamp != nil)
}

// ensureControllerRBAC creates the controller's ServiceAccount and its
// RoleBinding to the controller role (both named n.controllerSA(), owned by
// the Egress: the garbage collector removes them with it). They are created
// once and never changed: the operator has no permission to update or delete
// RoleBindings, and it may bind only the controller role (bind with
// resourceNames). An object of that name that belongs to someone else, or a
// binding to another role, stops the reconciliation with a reason.
func (o *Operator) ensureControllerRBAC(ctx context.Context, eg *v1.Egress, n names) (string, i18n.Message) {
	sa := n.controllerSA()
	objs := []struct {
		group, res, kind string
		body             obj
	}{
		{"", "serviceaccounts", "ServiceAccount", obj{"apiVersion": "v1", "kind": "ServiceAccount",
			"metadata": metaOwned(eg, n, sa, controllerApp), "automountServiceAccountToken": false}},
		{"rbac.authorization.k8s.io", "rolebindings", "RoleBinding", obj{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
			"metadata": metaOwned(eg, n, sa, controllerApp),
			"roleRef":  obj{"apiGroup": "rbac.authorization.k8s.io", "kind": o.opt.ControllerRoleKind, "name": o.opt.ControllerRole},
			"subjects": []obj{{"kind": "ServiceAccount", "name": sa, "namespace": n.ns}}}},
	}
	for _, it := range objs {
		var ex struct {
			existing
			RoleRef struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
			} `json:"roleRef"`
		}
		path := kube.Path(it.group, "v1", n.ns, it.res, sa)
		err := o.kc.Get(ctx, path, &ex)
		if kube.IsNotFound(err) {
			err = o.kc.Create(ctx, kube.Path(it.group, "v1", n.ns, it.res, ""), it.body, nil)
			if err == nil && it.kind == "ServiceAccount" {
				// The node-reader binding takes only existing
				// ServiceAccounts of this object (syncNodeReaders).
				o.mu.Lock()
				o.nodesDirty = true
				o.mu.Unlock()
			}
			if err == nil || kube.IsAlreadyExists(err) {
				continue
			}
		}
		if err != nil {
			return ReasonApplyFailed, i18n.M("op.apply_failed", "kind", it.kind, "name", sa, "error", err)
		}
		if err := checkOwner(&ex.existing, eg, it.kind, sa); err != nil {
			reason, m, _ := o.ownerResult(n, err)
			return reason, m
		}
		if it.kind == "RoleBinding" && (ex.RoleRef.Kind != o.opt.ControllerRoleKind || ex.RoleRef.Name != o.opt.ControllerRole) {
			return ReasonApplyFailed, i18n.M("op.rbac.role_mismatch", "name", sa, "have", ex.RoleRef.Kind+"/"+ex.RoleRef.Name,
				"want", o.opt.ControllerRoleKind+"/"+o.opt.ControllerRole)
		}
	}
	return "", i18n.Message{}
}

func (o *Operator) dropFinalizer(ctx context.Context, eg *v1.Egress) error {
	fin := slices.DeleteFunc(slices.Clone(eg.Metadata.Finalizers), func(f string) bool { return f == Finalizer })
	patch := obj{"metadata": obj{"finalizers": fin, "resourceVersion": eg.Metadata.ResourceVersion}}
	if len(fin) == 0 {
		patch["metadata"].(obj)["finalizers"] = nil
	}
	err := o.kc.MergePatch(ctx, egressPath(eg.Metadata.Namespace, eg.Metadata.Name), patch, nil)
	if kube.IsNotFound(err) {
		return nil
	}
	o.forget(eg.Metadata.Namespace, eg.Metadata.Name)
	return err
}
