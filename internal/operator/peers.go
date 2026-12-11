package operator

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/kube"
)

// The peers cluster is the first part of the slot names at the agents
// ("<cluster>/<instance>"). A controller treats every slot of its cluster at
// an agent as its own: it deletes the ones it does not recognize (orphans)
// and, on deletion, all of them. Two Egress objects with the same cluster and
// a common agent would therefore delete each other's slots. The operator
// prevents that for the objects it sees: the second one is not applied.

// maxCluster is the length limit of a cluster name at the agent
// ([a-z0-9-]{1,40}).
const maxCluster = 40

// legacyPeersCluster is the default of the releases before the cluster
// identifier: "<namespace>-<name>" (dots of the name become dashes), shortened
// with a hash suffix when it is longer than the agent allows. It must never
// change: an object that holds this value keeps it (peersCluster).
func legacyPeersCluster(ns, name string) string {
	s := strings.ToLower(ns + "-" + strings.ReplaceAll(name, ".", "-"))
	if len(s) <= maxCluster {
		return s
	}
	h := sha256.Sum256([]byte(ns + "/" + name))
	return strings.TrimRight(s[:maxCluster-7], "-") + "-" + hex.EncodeToString(h[:3])
}

// defaultPeersCluster is the cluster of an object without
// spec.peers.cluster. Its base is "<name>" when the namespace has the same
// name, otherwise "<namespace>-<name>" (dots of the name become dashes). The
// base gets what tells Kubernetes clusters on one agent apart:
//
//   - clusterName (Options.ClusterName, the name the administrator gave the
//     Kubernetes cluster): "<clusterName>-<base>", nothing else;
//   - otherwise kubeID (the identifier the operator derives from the cluster
//     itself, Operator.kubeID): "<base>-<kubeID>";
//   - neither (the operator may not read the identifier): "<base>".
//
// A result longer than the agent allows is shortened in the base only, with a
// hash suffix: the cluster name (at most 20 characters) and the identifier
// always survive. Two objects whose defaults coincide ("a-b"/"c" and
// "a"/"b-c", or "a"/"b" and "a-b"/"a-b") are caught by the conflict check.
func defaultPeersCluster(clusterName, kubeID, ns, name string) string {
	base := strings.ToLower(strings.ReplaceAll(name, ".", "-"))
	if ns != name {
		base = strings.ToLower(ns) + "-" + base
	}
	id := ns + "/" + name
	var prefix, suffix string
	switch {
	case clusterName != "":
		prefix, id = clusterName+"-", clusterName+"/"+id
	case kubeID != "":
		suffix = "-" + kubeID
	}
	if budget := maxCluster - len(prefix) - len(suffix); len(base) > budget {
		h := sha256.Sum256([]byte(id))
		base = strings.TrimRight(base[:budget-7], "-") + "-" + hex.EncodeToString(h[:3])
	}
	return prefix + base + suffix
}

// kubeIDLen is the length of the cluster identifier in the default peers
// cluster.
const kubeIDLen = 6

// kubeIDFromUID makes the cluster identifier from the UID of the kube-system
// namespace: its first hex characters (a UUID starts with eight of them); a
// UID of another form gives the start of its hash. "" for an empty UID.
func kubeIDFromUID(uid string) string {
	if uid == "" {
		return ""
	}
	uid = strings.ToLower(uid)
	if len(uid) >= kubeIDLen && strings.Trim(uid[:kubeIDLen], "0123456789abcdef") == "" {
		return uid[:kubeIDLen]
	}
	h := sha256.Sum256([]byte(uid))
	return hex.EncodeToString(h[:])[:kubeIDLen]
}

// resolveKubeID reads the cluster identifier once: the UID of the kube-system
// namespace does not change for the life of a Kubernetes cluster and differs
// between clusters, so installations with the same namespace and object name
// get different default peers clusters without any parameter. It is not
// needed (and not read) when the cluster has a name (Options.ClusterName).
// An operator that may not read the namespace (403: watch.mode own or list
// without cluster-wide permissions) works without the identifier, and says
// so once. Any other failure is returned and the caller tries again: the
// default must not depend on a passing error.
func (o *Operator) resolveKubeID(ctx context.Context) error {
	if o.opt.ClusterName != "" {
		return nil
	}
	o.idMu.Lock()
	defer o.idMu.Unlock()
	// Resolved without a value (no permission): asked again now and then,
	// the permission may be given without an operator restart.
	if o.idKnown && (o.id != "" || o.now().Sub(o.idAt) < kubeIDRetry) {
		return nil
	}
	uid, err := o.kc.NamespaceUID(ctx, kubeIDNamespace)
	o.idAt = o.now()
	switch {
	case err == nil && uid != "":
		o.id = kubeIDFromUID(uid)
		o.log.Info("cluster identifier for the default peers cluster", "id", o.id, "source", "UID of namespace "+kubeIDNamespace)
	case err == nil, kube.IsDenied(err), kube.IsNotFound(err):
		if o.idKnown {
			return nil // said once already
		}
		reason := "the namespace has no UID"
		if err != nil {
			reason = err.Error()
		}
		o.log.Warn("no cluster identifier: the default peers cluster has no suffix, so it is the same in every Kubernetes cluster with these object names; if several Kubernetes clusters use one VPN server, set the cluster name (-cluster-name, chart value clusterName) or spec.peers.cluster",
			"namespace", kubeIDNamespace, "reason", reason)
	default:
		if o.idKnown {
			return nil // works without the identifier as before; asked again later
		}
		return fmt.Errorf("cluster identifier (namespace %s): %w", kubeIDNamespace, err)
	}
	o.idKnown = true
	return nil
}

// kubeIDRetry is how often an operator without the cluster identifier asks
// for it again.
const kubeIDRetry = 5 * time.Minute

// kubeIDNamespace is the namespace whose UID identifies the Kubernetes
// cluster.
const kubeIDNamespace = "kube-system"

// kubeID is the resolved cluster identifier ("" if none, see resolveKubeID).
func (o *Operator) kubeID() string {
	o.idMu.Lock()
	defer o.idMu.Unlock()
	return o.id
}

// clusterNameRe is the format of Options.ClusterName.
var clusterNameRe = regexp.MustCompile(`^[a-z0-9-]{1,20}$`)

// ValidClusterName reports whether v can be the name of the Kubernetes
// cluster (Options.ClusterName): empty or [a-z0-9-]{1,20}.
func ValidClusterName(v string) bool { return v == "" || clusterNameRe.MatchString(v) }

// peersCluster is the cluster an object asks for: spec.peers.cluster (taken
// as is, never prefixed or suffixed) or the default.
//
// The default of an existing installation does not move by itself: an object
// that already holds (status) the default of a previous release
// (legacyPeersCluster) or the default without the identifier keeps it for as
// long as the operator has no cluster name. Otherwise an upgrade, or a
// permission to read the identifier given later, would change the cluster
// under a working controller, and its slots at the agents with it. Naming
// the cluster (Options.ClusterName) is an explicit act and gives the new
// value.
func (o *Operator) peersCluster(eg *v1.Egress) string {
	if eg.Spec.Peers != nil && eg.Spec.Peers.Cluster != "" {
		return eg.Spec.Peers.Cluster
	}
	ns, name := eg.Metadata.Namespace, eg.Metadata.Name
	id := o.kubeID()
	if held := heldCluster(eg); held != "" && o.opt.ClusterName == "" &&
		(held == legacyPeersCluster(ns, name) || held == defaultPeersCluster("", "", ns, name) ||
			(id == "" && heldDefaultWithID(held, ns, name))) {
		return held
	}
	return defaultPeersCluster(o.opt.ClusterName, id, ns, name)
}

// heldDefaultWithID reports whether held is the default of this object with
// some cluster identifier ("<base>-<6 hex>"). An operator that can no longer
// read the identifier (the permission was taken away) keeps such a value:
// it was the default when it could, and the cluster must not move under a
// working controller.
func heldDefaultWithID(held, ns, name string) bool {
	if len(held) <= kubeIDLen || held[len(held)-kubeIDLen-1] != '-' {
		return false
	}
	id := held[len(held)-kubeIDLen:]
	return strings.Trim(id, "0123456789abcdef") == "" && held == defaultPeersCluster("", id, ns, name)
}

// heldCluster is the cluster the object's controller was given (status), ""
// if none yet.
func heldCluster(eg *v1.Egress) string {
	if eg.Status != nil && eg.Status.Peers != nil {
		return eg.Status.Peers.Cluster
	}
	return ""
}

// agentKeys identify the agents (VPN servers) of an object's managed servers:
// the agent address (scheme, lowercase host, port) and the pinned server key
// (one server reachable under two addresses is still one server).
func agentKeys(s *v1.EgressSpec) map[string]string {
	out := map[string]string{}
	for _, sv := range s.Servers {
		if sv.KeySource == "file" || sv.Agent == nil {
			continue
		}
		if u, err := url.Parse(sv.Agent.URL); err == nil && u.Host != "" {
			port := cmp.Or(u.Port(), "443")
			out["agent "+strings.ToLower(u.Hostname())+":"+port] = sv.Agent.URL
		}
		if sv.ServerPublicKey != "" {
			out["key "+sv.ServerPublicKey] = sv.Agent.URL
		}
	}
	return out
}

func managedSpec(s *v1.EgressSpec) bool {
	return slices.ContainsFunc(s.Servers, func(sv v1.ServerSpec) bool { return sv.KeySource != "file" })
}

// peersConflict is another object that uses the same cluster at a common
// agent and has the right to it.
type peersConflict struct {
	other string // namespace/name
	agent string // agent URL of the common server
}

// claimCluster decides whether eg may use cluster: it looks for another
// managed Egress (in the cache) that asks for or holds the same cluster and
// shares an agent with eg. The right goes to the object that already holds
// the cluster (its controller uses it); if both or neither do, to the older
// one (creation time, then namespace/name). On success the claim is
// remembered at once, so a concurrent reconciliation of the other object sees
// it before the status is written.
func (o *Operator) claimCluster(eg *v1.Egress, cluster string) *peersConflict {
	me := key(eg.Metadata.Namespace, eg.Metadata.Name)
	mine := agentKeys(&eg.Spec)
	o.mu.Lock()
	defer o.mu.Unlock()
	holds := func(e *v1.Egress) bool {
		if heldCluster(e) == cluster {
			return true
		}
		s := o.state[key(e.Metadata.Namespace, e.Metadata.Name)]
		return s != nil && s.claim == cluster
	}
	iHold := holds(eg)
	var found *peersConflict
	for _, k := range slices.Sorted(maps.Keys(o.cache)) {
		if k == me {
			continue
		}
		e := o.cache[k]
		if !managedSpec(&e.Spec) || (o.peersCluster(e) != cluster && !holds(e)) {
			continue
		}
		var common string
		for ak, u := range agentKeys(&e.Spec) {
			if _, ok := mine[ak]; ok && (common == "" || u < common) {
				common = u
			}
		}
		if common == "" {
			continue
		}
		theyHold := holds(e)
		if (theyHold && !iHold) || (theyHold == iHold && older(e, eg)) {
			found = &peersConflict{other: k, agent: common}
			break
		}
	}
	if found == nil {
		s := o.state[me]
		if s == nil {
			s = &egState{flags: map[string]bool{}}
			o.state[me] = s
		}
		s.claim = cluster
	}
	return found
}

// older reports whether a was created before b (ties: by namespace/name).
func older(a, b *v1.Egress) bool {
	if a.Metadata.CreationTimestamp != b.Metadata.CreationTimestamp && a.Metadata.CreationTimestamp != "" && b.Metadata.CreationTimestamp != "" {
		return a.Metadata.CreationTimestamp < b.Metadata.CreationTimestamp
	}
	return key(a.Metadata.Namespace, a.Metadata.Name) < key(b.Metadata.Namespace, b.Metadata.Name)
}
