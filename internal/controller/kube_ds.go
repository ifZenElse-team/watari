package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/apigroup"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The instances' DaemonSet (scaling.mode: daemonset) and pod eviction during
// a rollout. docs/reference.md, "Modes: fixed and daemonset", "Rollout".
//
// The DaemonSet is not stored in git: the controller derives it from the pod
// template of the egress StatefulSet (one source of truth: image,
// configuration, volumes, probes, securityContext) and creates, updates and
// deletes it itself. Differences of the derived template: the instance name
// is the node name (WATARI_INSTANCE from spec.nodeName), no podAntiAffinity
// (one pod per node anyway), its own set label (the DaemonSet's selector
// does not overlap the StatefulSet's pods), the OnDelete strategy (the
// controller drives updates), excluded nodes (matchFields metadata.name
// NotIn): this is how the set shrinks one instance at a time.

// Labels and annotations set by the controller.
const (
	// LabelCopies is the set label in the DaemonSet template: DaemonSet pods
	// differ from StatefulSet pods only by it (Service, NetworkPolicy, PDB
	// select by the common labels). The DaemonSet's selector uses it too.
	LabelCopies = apigroup.Group + "/copies"
	// CopiesDaemonSet is the value of LabelCopies on DaemonSet pods.
	CopiesDaemonSet = "daemonset"
	// AnnOwner: the DaemonSet was created by the controller (without it, it
	// is someone else's and is not touched).
	AnnOwner = apigroup.Group + "/owner"
	// AnnSource: which StatefulSet it is derived from.
	AnnSource = apigroup.Group + "/source"
	// AnnTemplateHash is the hash of the StatefulSet pod template the
	// template was derived from (on the DaemonSet and on its pods: "which
	// version the instance runs").
	AnnTemplateHash = apigroup.Group + "/template-hash"
	// AnnSpecHash is the hash of the whole derived spec (template,
	// exclusions): if it matches, there is nothing to update.
	AnnSpecHash = apigroup.Group + "/spec-hash"
	// AnnVersion, on the StatefulSet pod template, is the build version of
	// the image the instances run (the operator writes it when they run its
	// own image, since 1.9.2): the version for people when the tag of the
	// image reference names another one (targetVersion).
	AnnVersion = apigroup.Group + "/version"
	// AnnExcluded lists the excluded nodes, comma-separated (the state of
	// shrinking the set lives in the object itself: it survives a restart and
	// a change of leader).
	AnnExcluded = apigroup.Group + "/excluded"
	ownerValue  = "watari-controller"
)

// kPodTemplateMeta is the metadata of a pod template.
type kPodTemplateMeta struct {
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// kPodTemplate is a pod template: the needed fields are parsed, and the
// whole template as the API returned it is kept (Raw): the DaemonSet template
// and the version hash are derived from it.
type kPodTemplate struct {
	Metadata kPodTemplateMeta `json:"metadata"`
	Spec     kPodSpecLite     `json:"spec"`
	Raw      json.RawMessage  `json:"-"`
}

func (t *kPodTemplate) UnmarshalJSON(b []byte) error {
	type lite kPodTemplate
	var l lite
	if err := json.Unmarshal(b, &l); err != nil {
		return err
	}
	*t = kPodTemplate(l)
	t.Raw = append(json.RawMessage(nil), b...)
	return nil
}

func (t kPodTemplate) MarshalJSON() ([]byte, error) {
	if len(t.Raw) > 0 {
		return t.Raw, nil
	}
	type lite kPodTemplate
	return json.Marshal(lite(t))
}

// kDaemonSet is the instances' DaemonSet (the needed fields; the template is
// whole in Raw).
type kDaemonSet struct {
	Metadata kMeta `json:"metadata"`
	Spec     struct {
		Selector        kLabelSelector `json:"selector"`
		Template        kPodTemplate   `json:"template"`
		MinReadySeconds int32          `json:"minReadySeconds,omitempty"`
		UpdateStrategy  struct {
			Type string `json:"type,omitempty"`
		} `json:"updateStrategy"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration     int64 `json:"observedGeneration,omitempty"`
		DesiredNumberScheduled int32 `json:"desiredNumberScheduled"`
		CurrentNumberScheduled int32 `json:"currentNumberScheduled"`
		NumberReady            int32 `json:"numberReady"`
		NumberAvailable        int32 `json:"numberAvailable,omitempty"`
		UpdatedNumberScheduled int32 `json:"updatedNumberScheduled,omitempty"`
		NumberMisscheduled     int32 `json:"numberMisscheduled"`
	} `json:"status"`
}

// ours: the object was created by the controller (owner annotation).
func (d *kDaemonSet) ours() bool { return d.Metadata.Annotations[AnnOwner] == ownerValue }

// excluded returns the excluded nodes from the annotation.
func (d *kDaemonSet) excluded() []string {
	return splitList(d.Metadata.Annotations[AnnExcluded])
}

func splitList(s string) []string {
	out := []string{}
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ---- template version ----

// templateHash is the hash of a pod template (canonical JSON: sorted keys),
// 16 characters. It changes with any edit of the template in git (image,
// variables, volumes...).
func templateHash(raw json.RawMessage) string { return TemplateHash(raw) }

// TemplateHash is the hash the rollout report gives as target.template_hash
// for a StatefulSet pod template as the API returns it: the operator
// compares the two to know which template the report speaks of.
func TemplateHash(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:16]
}

// mainContainer is the instance's container: the one named watari, else the
// first one.
func mainContainer(cs []kContainerLite) (kContainerLite, bool) {
	for _, c := range cs {
		if c.Name == "watari" {
			return c, true
		}
	}
	if len(cs) > 0 {
		return cs[0], true
	}
	return kContainerLite{}, false
}

// imageParts returns the tag and digest of an image:
// "registry/path:tag@sha256:...".
func imageParts(ref string) (tag, digest string) {
	rest := ref
	if i := strings.Index(rest, "@"); i >= 0 {
		digest, rest = rest[i+1:], rest[:i]
	}
	if i := strings.LastIndex(rest, ":"); i >= 0 && !strings.Contains(rest[i:], "/") {
		tag = rest[i+1:]
	}
	return tag, digest
}

// Prefixes of version labels without an image tag: the template hash
// ("template <hash>") and the StatefulSet revision ("revision <rev>"). The
// label is kept with the English prefix; versionMsg renders the word in the
// reader's language.
const (
	labelTemplate = "template "
	labelRevision = "revision "
)

// versionMsg is a version label for people: "template <hash>" and
// "revision <rev>" with the word in the reader's language, anything else
// (an image tag, a digest) as is.
func versionMsg(v string) i18n.Message {
	if h, ok := strings.CutPrefix(v, labelTemplate); ok {
		return i18n.M("scaling.version.template", "hash", h)
	}
	if r, ok := strings.CutPrefix(v, labelRevision); ok {
		return i18n.M("scaling.version.revision", "revision", r)
	}
	return i18n.Plain(v)
}

// versionLabel is the version for people: the image tag; without a tag, the
// start of the digest; without an image, the template hash (labelTemplate).
func versionLabel(image, hash string) string {
	tag, dg := imageParts(image)
	switch {
	case tag != "" && tag != "latest":
		return tag
	case dg != "":
		d := strings.TrimPrefix(dg, "sha256:")
		return "sha256:" + d[:min(12, len(d))]
	case tag != "":
		return tag
	}
	if hash != "" {
		return labelTemplate + hash[:min(8, len(hash))]
	}
	return ""
}

// targetVersion is the version of a StatefulSet pod template for people
// (the target of a rollout): versionLabel, except where the template names
// the build of its image (AnnVersion) and the image reference has a digest
// while its tag names another version. The digest is what runs; the tag is
// only a name then. Such a reference comes from a tag and a digest changed
// separately: with GitOps the new image digest may be applied for a moment
// with the previous chart's tag (Flux applies the new values before it has
// fetched the new chart), and the rollout of the new build showed the
// previous version as its target. Only a release build (vX.Y.Z, with or
// without a pre-release suffix) under a release tag or none is taken: a CI
// build reports its commit, and its tag (a branch) stays the name.
// TemplateTarget is the target the rollout report gives (target.version,
// target.template_hash) for a StatefulSet pod template as the API returns
// it: the operator tells with it which rollout a template it has just
// written is to start (#85). Empty when the template cannot be read.
func TemplateTarget(raw json.RawMessage) (version, hash string) {
	var t kPodTemplate
	if len(raw) == 0 || json.Unmarshal(raw, &t) != nil {
		return "", ""
	}
	hash = templateHash(raw)
	if hash == "" {
		return "", ""
	}
	var image string
	if c, ok := mainContainer(t.Spec.Containers); ok {
		image = c.Image
	}
	return targetVersion(image, hash, t.Metadata.Annotations[AnnVersion]), hash
}

func targetVersion(image, hash, build string) string {
	if tag, dg := imageParts(image); dg != "" && tag != build && releaseVersionRe.MatchString(build) &&
		(tag == "" || releaseVersionRe.MatchString(tag)) {
		return build
	}
	return versionLabel(image, hash)
}

// releaseVersionRe is the version of a release build: vX.Y.Z[-suffix].
var releaseVersionRe = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

// promoteMatches: the rollout.promote value confirms this version: the image
// tag, the whole reference, the digest (or its first 12+ characters) or the
// template hash.
func promoteMatches(promote, image, hash string) bool {
	p := strings.TrimSpace(promote)
	if p == "" || p == PromoteManual || p == PromoteAuto {
		return false
	}
	tag, dg := imageParts(image)
	switch {
	case p == image, tag != "" && p == tag, dg != "" && p == dg, hash != "" && p == hash:
		return true
	}
	d := strings.TrimPrefix(dg, "sha256:")
	q := strings.TrimPrefix(p, "sha256:")
	return len(q) >= 12 && d != "" && strings.HasPrefix(d, q)
}

// ---- DaemonSet template ----

// dsDesired is what the controller wants to see in the DaemonSet.
type dsDesired struct {
	obj        map[string]any
	specHash   string
	sourceHash string
	excluded   []string
	selector   kLabelSelector
}

// slotNameRe is the instance name in a bannin agent slot (<cluster>/<instance>).
var slotNameRe = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)

// deriveDaemonSet builds the DaemonSet object from the StatefulSet pod
// template.
func deriveDaemonSet(name, ns string, sts *kStatefulSet, excluded []string, nodeSelector map[string]string) (dsDesired, error) {
	var d dsDesired
	raw := sts.Spec.Template.Raw
	if len(raw) == 0 {
		return d, i18n.Errorf("scaling.ds.no_template")
	}
	var tmpl map[string]any
	if err := json.Unmarshal(raw, &tmpl); err != nil {
		return d, i18n.Wrap(err, "scaling.ds.template_parse")
	}
	d.sourceHash = templateHash(raw)
	excluded = slices.Clone(excluded)
	slices.Sort(excluded)
	excluded = slices.Compact(excluded)
	d.excluded = excluded

	meta := mapOf(tmpl, "metadata")
	labels := mapOf(meta, "labels")
	labels[LabelCopies] = CopiesDaemonSet
	ann := mapOf(meta, "annotations")
	ann[AnnTemplateHash] = d.sourceHash
	spec := mapOf(tmpl, "spec")
	delete(spec, "hostname")
	delete(spec, "subdomain")
	if aff, ok := spec["affinity"].(map[string]any); ok {
		delete(aff, "podAntiAffinity")
		if len(aff) == 0 {
			delete(spec, "affinity")
		}
	}
	if len(nodeSelector) > 0 {
		ns := mapOf(spec, "nodeSelector")
		for k, v := range nodeSelector {
			ns[k] = v
		}
	}
	if len(excluded) > 0 {
		excludeNodes(spec, excluded)
	}
	cs, _ := spec["containers"].([]any)
	if len(cs) == 0 {
		return d, i18n.Errorf("scaling.ds.no_containers")
	}
	idx := 0
	for i, c := range cs {
		if m, ok := c.(map[string]any); ok && m["name"] == "watari" {
			idx = i
			break
		}
	}
	main, _ := cs[idx].(map[string]any)
	if main == nil {
		return d, i18n.Errorf("scaling.ds.container_parse")
	}
	setInstanceEnv(main)

	// Selector: the StatefulSet's selector plus the set label. StatefulSet
	// pods do not match it; DaemonSet pods do match the StatefulSet's
	// selector, but they have their own owner (a StatefulSet does not adopt
	// pods owned by others).
	sel := kLabelSelector{MatchLabels: map[string]string{LabelCopies: CopiesDaemonSet}}
	maps.Copy(sel.MatchLabels, sts.Spec.Selector.MatchLabels)
	sel.MatchLabels[LabelCopies] = CopiesDaemonSet
	sel.MatchExpressions = sts.Spec.Selector.MatchExpressions
	d.selector = sel

	objLabels := map[string]any{"app.kubernetes.io/managed-by": ownerValue, LabelCopies: CopiesDaemonSet}
	if v, ok := sts.Spec.Template.Metadata.Labels["app.kubernetes.io/name"]; ok {
		objLabels["app.kubernetes.io/name"] = v
	}
	dsSpec := map[string]any{
		"selector":             sel,
		"template":             tmpl,
		"minReadySeconds":      sts.Spec.MinReadySeconds,
		"revisionHistoryLimit": 3,
		"updateStrategy":       map[string]any{"type": "OnDelete"},
	}
	// The StatefulSet's owners pass to the DaemonSet: the instances'
	// StatefulSet created by the operator for an Egress object belongs to it,
	// so the DaemonSet does too (Egress deleted: the Kubernetes garbage
	// collector removes it as well). In a file-based installation the
	// StatefulSet has no owners, and neither does the DaemonSet.
	owners := inheritedOwners(sts.Metadata.OwnerReferences)
	hashIn := map[string]any{"labels": objLabels, "spec": dsSpec}
	if len(owners) > 0 {
		hashIn["ownerReferences"] = owners
	}
	hb, err := json.Marshal(hashIn)
	if err != nil {
		return d, err
	}
	sum := sha256.Sum256(hb)
	d.specHash = hex.EncodeToString(sum[:])[:16]
	objMeta := map[string]any{
		"name": name, "namespace": ns, "labels": objLabels,
		"annotations": map[string]any{
			AnnOwner: ownerValue, AnnSource: "statefulset/" + sts.Metadata.Name,
			AnnTemplateHash: d.sourceHash, AnnSpecHash: d.specHash, AnnExcluded: strings.Join(excluded, ","),
		},
	}
	if len(owners) > 0 {
		objMeta["ownerReferences"] = owners
	}
	d.obj = map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "DaemonSet",
		"metadata":   objMeta,
		"spec":       dsSpec,
	}
	return d, nil
}

// inheritedOwners returns the StatefulSet's owner references for the
// DaemonSet: only complete ones (apiVersion, kind, name, uid), without
// blockOwnerDeletion (that would need permissions on the owner's
// finalizers).
func inheritedOwners(refs []kOwnerRef) []map[string]any {
	var out []map[string]any
	for _, o := range refs {
		if o.APIVersion == "" || o.Kind == "" || o.Name == "" || o.UID == "" {
			continue
		}
		ref := map[string]any{"apiVersion": o.APIVersion, "kind": o.Kind, "name": o.Name, "uid": o.UID}
		if o.Controller != nil && *o.Controller {
			ref["controller"] = true
		}
		out = append(out, ref)
	}
	return out
}

func mapOf(m map[string]any, key string) map[string]any {
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	v := map[string]any{}
	m[key] = v
	return v
}

// excludeNodes adds a "metadata.name NotIn [node]" condition per excluded
// node to every term of the required nodeAffinity (conditions within a term
// are ANDed; for matchFields on metadata.name the API accepts only one value
// in In/NotIn: a list would give 422). Terms are ORed; with no terms, one term
// with only these conditions.
func excludeNodes(spec map[string]any, excluded []string) {
	aff := mapOf(spec, "affinity")
	na := mapOf(aff, "nodeAffinity")
	r := mapOf(na, "requiredDuringSchedulingIgnoredDuringExecution")
	terms, _ := r["nodeSelectorTerms"].([]any)
	if len(terms) == 0 {
		terms = []any{map[string]any{}}
	}
	for i, t := range terms {
		tm, _ := t.(map[string]any)
		if tm == nil {
			tm = map[string]any{}
		}
		mf, _ := tm["matchFields"].([]any)
		for _, n := range excluded {
			mf = append(mf, map[string]any{"key": "metadata.name", "operator": "NotIn", "values": []any{n}})
		}
		tm["matchFields"] = mf
		terms[i] = tm
	}
	r["nodeSelectorTerms"] = terms
}

// setInstanceEnv sets WATARI_INSTANCE = spec.nodeName (the instance name is
// the node name).
func setInstanceEnv(c map[string]any) {
	ref := map[string]any{"fieldRef": map[string]any{"fieldPath": "spec.nodeName"}}
	env, _ := c["env"].([]any)
	for i, e := range env {
		m, _ := e.(map[string]any)
		if m != nil && m["name"] == "WATARI_INSTANCE" {
			env[i] = map[string]any{"name": "WATARI_INSTANCE", "valueFrom": ref}
			return
		}
	}
	c["env"] = append([]any{map[string]any{"name": "WATARI_INSTANCE", "valueFrom": ref}}, env...)
}

// ---- where the DaemonSet places pods ----

// Taints the DaemonSet controller tolerates by itself (adds to the pods).
var dsAutoTolerated = map[string]string{
	"node.kubernetes.io/not-ready":       "NoExecute",
	"node.kubernetes.io/unreachable":     "NoExecute",
	"node.kubernetes.io/disk-pressure":   "NoSchedule",
	"node.kubernetes.io/memory-pressure": "NoSchedule",
	"node.kubernetes.io/pid-pressure":    "NoSchedule",
	"node.kubernetes.io/unschedulable":   "NoSchedule",
}

// dsPlacement is a node's room for a DaemonSet instance: place: a new pod
// will be scheduled; keep: a running pod stays (a NoSchedule taint does not
// evict); reasons: why not. Readiness and cordon do not matter: a DaemonSet
// tolerates them.
type dsPlacement struct {
	place, keep bool
	reasons     []nodeReason
}

func dsPlace(n *kNode, tmpl kPodSpecLite, selector map[string]string, excluded []string, prefix string) dsPlacement {
	var p dsPlacement
	add := func(kind string, text i18n.Message) { p.reasons = append(p.reasons, nodeReason{kind, text}) }
	noSchedOnly := true
	name := n.Metadata.Name
	if slices.Contains(excluded, name) {
		add(reasonExcluded, i18n.M("scaling.node.ds_excluded"))
		noSchedOnly = false
	}
	if !slotNameRe.MatchString(name) {
		add(reasonName, i18n.M("scaling.node.ds_bad_name", "name", strconv.Quote(truncate(name, 80))))
		noSchedOnly = false
	} else if ordinal(prefix, name) >= 0 {
		add(reasonName, i18n.M("scaling.node.ds_sts_name", "name", strconv.Quote(name)))
		noSchedOnly = false
	}
	for _, t := range n.Spec.Taints {
		if t.Effect != "NoSchedule" && t.Effect != "NoExecute" {
			continue
		}
		if eff, ok := dsAutoTolerated[t.Key]; ok && (eff == t.Effect || eff == "NoExecute") {
			continue
		}
		if slices.ContainsFunc(tmpl.Tolerations, func(tl kToleration) bool { return tolerates(tl, t) }) {
			continue
		}
		kind := reasonTaint
		if maintTaintRe.MatchString(t.Key) || maintTaintRe.MatchString(t.Value) {
			kind = reasonMaint
		}
		add(kind, i18n.M("scaling.node.taint", "taint", taintString(t)))
		if t.Effect == "NoExecute" {
			noSchedOnly = false
		}
	}
	for _, k := range sortedKeysOf(selector) {
		if v, ok := n.Metadata.Labels[k]; !ok || v != selector[k] {
			add(reasonSelector, i18n.M("scaling.node.label_selector", "key", k, "value", selector[k]))
			noSchedOnly = false
		}
	}
	for _, k := range sortedKeysOf(tmpl.NodeSelector) {
		if v, ok := n.Metadata.Labels[k]; !ok || v != tmpl.NodeSelector[k] {
			add(reasonSelector, i18n.M("scaling.node.label_pod", "key", k, "value", tmpl.NodeSelector[k]))
			noSchedOnly = false
		}
	}
	if a := tmpl.Affinity; a != nil && a.NodeAffinity != nil && a.NodeAffinity.Required != nil {
		terms := a.NodeAffinity.Required.NodeSelectorTerms
		if !slices.ContainsFunc(terms, func(t kNodeSelectorTerm) bool { return termMatches(t, n) }) {
			add(reasonAffinity, i18n.M("scaling.node.affinity"))
			noSchedOnly = false
		}
	}
	p.place = len(p.reasons) == 0
	p.keep = p.place || noSchedOnly
	return p
}

// Reasons of the DaemonSet only.
const (
	reasonExcluded = "excluded"
	reasonName     = "name"
)

// podNodeIntent is the node of a DaemonSet pod: spec.nodeName, and before
// scheduling, matchFields metadata.name In [node] from nodeAffinity (set by
// the DaemonSet controller).
func podNodeIntent(p *kPod) string {
	if p.Spec.NodeName != "" {
		return p.Spec.NodeName
	}
	a := p.Spec.Affinity
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.Required == nil {
		return ""
	}
	for _, t := range a.NodeAffinity.Required.NodeSelectorTerms {
		for _, f := range t.MatchFields {
			if f.Key == "metadata.name" && f.Operator == "In" && len(f.Values) == 1 {
				return f.Values[0]
			}
		}
	}
	return ""
}

// ownedBy: the pod has an owner of this kind with this UID (or name, if there
// is no UID).
func ownedBy(p *kPod, kind, name, uid string) bool {
	for _, o := range p.Metadata.OwnerReferences {
		if o.Kind != "" && o.Kind != kind {
			continue
		}
		if uid != "" && o.UID == uid || uid == "" && o.Name == name && o.Name != "" {
			return true
		}
	}
	return false
}

// ---- mutating calls ----

func (s *scaler) dsPath(name string) string {
	p := "/apis/apps/v1/namespaces/" + s.ns + "/daemonsets"
	if name != "" {
		p += "/" + url.PathEscape(name)
	}
	return p
}

// createDaemonSet POSTs the object.
func (k *kubeClient) createDaemonSet(ctx context.Context, path string, obj map[string]any) error {
	return k.do(ctx, http.MethodPost, path+"?fieldManager="+fieldManager, obj, nil)
}

// updateDaemonSet PUTs with resourceVersion (optimistic locking).
func (k *kubeClient) updateDaemonSet(ctx context.Context, path, rv string, obj map[string]any) error {
	cp := maps.Clone(obj)
	meta := maps.Clone(obj["metadata"].(map[string]any))
	meta["resourceVersion"] = rv
	cp["metadata"] = meta
	return k.do(ctx, http.MethodPut, path+"?fieldManager="+fieldManager, cp, nil)
}

// deleteDaemonSet DELETEs with a UID precondition (someone else's object with
// the same name is not deleted); the garbage collector removes the pods.
func (k *kubeClient) deleteDaemonSet(ctx context.Context, path, uid string) error {
	body := map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "propagationPolicy": "Background",
		"preconditions": map[string]any{"uid": uid}}
	return k.do(ctx, http.MethodDelete, path, body, nil)
}

// evictPod evicts a pod through the Eviction API: unlike a plain DELETE, it
// respects the PDB (429: the budget does not allow it now). With a UID the
// eviction has it as its precondition: a pod of the same name created since
// the decision (the successor) is not evicted, the API answers 409 (#102).
func (k *kubeClient) evictPod(ctx context.Context, ns, name, uid string) error {
	body := map[string]any{"apiVersion": "policy/v1", "kind": "Eviction",
		"metadata": map[string]any{"name": name, "namespace": ns}}
	if uid != "" {
		body["deleteOptions"] = map[string]any{"preconditions": map[string]any{"uid": uid}}
	}
	return k.do(ctx, http.MethodPost, "/api/v1/namespaces/"+ns+"/pods/"+url.PathEscape(name)+"/eviction", body, nil)
}

func isTooMany(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Code == http.StatusTooManyRequests
}

func isNotFound(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Code == http.StatusNotFound
}

func isAlreadyExists(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Code == http.StatusConflict && ae.Reason == "AlreadyExists"
}

// podReadySince is since when the pod is ready (zero: not ready).
func podReadySince(p *kPod) time.Time {
	c := p.cond("Ready")
	if c == nil || c.Status != "True" {
		return time.Time{}
	}
	if c.LastTransitionTime != nil {
		return *c.LastTransitionTime
	}
	return time.Time{}
}

// podProblemMsg tells why the instance's container does not start (for
// people); the zero Message: nothing visible. Kubernetes' own message is
// appended as received.
func podProblemMsg(p *kPod) i18n.Message {
	for _, cs := range p.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" && w.Reason != "ContainerCreating" && w.Reason != "PodInitializing" {
			t := i18n.M("scaling.pod.container_waiting", "container", cs.Name, "reason", w.Reason)
			switch w.Reason {
			case "ErrImagePull", "ImagePullBackOff", "InvalidImageName":
				t = i18n.M("scaling.pod.image_pull", "reason", w.Reason)
			case "CrashLoopBackOff":
				t = i18n.M("scaling.pod.crashloop", "restarts", cs.RestartCount)
				if lt := cs.LastState.Terminated; lt != nil {
					t = i18n.M("scaling.pod.crashloop_exit", "restarts", cs.RestartCount, "reason", lt.Reason, "code", lt.ExitCode)
				}
			case "CreateContainerConfigError":
				t = i18n.M("scaling.pod.config_error")
			}
			if w.Message != "" {
				t = withDetail(t, truncate(w.Message, 200))
			}
			return t
		}
		if tm := cs.State.Terminated; tm != nil {
			return i18n.M("scaling.pod.terminated", "container", cs.Name, "reason", tm.Reason, "code", tm.ExitCode)
		}
	}
	return i18n.Message{}
}

// withDetail appends a detail to a message: "<text>: <detail>". The detail
// may be a Message, an error or a plain string (rendered as is).
func withDetail(text i18n.Message, detail any) i18n.Message {
	return i18n.M("scaling.detail", "text", text, "detail", detail)
}
