// Package operator is the Egress operator: from an object of the custom type
// it creates and runs the proxy instances (ConfigMap, StatefulSet, Service,
// PDB, NetworkPolicy) and the controller (a Deployment of the same image,
// `watari controller`), which does the rest: the number of instances and the
// DaemonSet, rollouts, slots on the VPN servers, the verdict. The operator
// reads the controller state and writes it into the object status.
//
// Human-readable texts (condition and event messages, status.message) are
// catalog messages (keys op.*) rendered in the operator language
// (Options.Lang); reasons are CamelCase constants (reasons.go). Logs are
// English.
package operator

import (
	"github.com/ifZenElse-team/watari/internal/apigroup"
	"github.com/ifZenElse-team/watari/internal/controller"
)

// Labels and annotations of the operator (derived from the single group
// constant).
var (
	// LabelEgress carries the Egress name on every object created for it.
	LabelEgress = apigroup.Key("egress")
	// AnnPromote is the rollout promotion on the Egress object (overrides
	// spec.rollout.promote).
	AnnPromote = controller.PromoteAnnotation
	// Finalizer: release the slots at the bannin agents before deletion.
	Finalizer = apigroup.Key("release-slots")
	// AnnFingerprint is the client key fingerprint on the Secret the operator
	// created.
	AnnFingerprint = apigroup.Key("key-fingerprint")
	// AnnPreviousConfigs, on the StatefulSet and the Deployment, lists the
	// ConfigMaps that earlier pod templates of the object mounted and that
	// pods started from them may still read (comma-separated). The operator
	// deletes them once no such pod is left (configs.go).
	AnnPreviousConfigs = apigroup.Key("previous-configs")
)

const (
	managedBy      = "egress-operator"
	operatorApp    = "egress-operator" // app.kubernetes.io/name of the operator pods (chart)
	copiesApp      = "egress"
	controllerApp  = "egress-controller"
	replicasOwner  = "egress-replicas" // field manager that gets spec.replicas on creation
	adminPort      = 9090
	uiPort         = 8080
	metricsPort    = 9091 // spec.metrics.enabled: only GET /metrics
	copiesConfDir  = "/etc/egress/config"
	tunnelsDir     = "/etc/egress/tunnels"
	telegramDir    = "/etc/egress/telegram"
	redisDir       = "/etc/egress/redis"
	redisCADir     = "/etc/egress/redis-ca"
	stateDir       = "/run/egress/state"
	ctlConfDir     = "/etc/egress-controller/config"
	ctlPeersTLSDir = "/etc/egress-controller/peers-tls"
	ctlPeersCADir  = "/etc/egress-controller/peers-ca"
	// One file per server that has agent.joinTokenSecretRef, named after the server.
	ctlPeersJoinDir = "/etc/egress-controller/peers-join"
	ctlTelegramDir  = "/etc/egress-controller/telegram"
	ctlUIDir        = "/etc/egress-controller/ui"
)

// ControllerSAPrefix starts the name of every controller ServiceAccount.
const ControllerSAPrefix = "egress-controller-"

// names are the object names of one Egress.
type names struct {
	ns, egress string
}

// copiesConfig and controllerConfig are the bases of the ConfigMap names: the
// operator writes <base>-<config generation> (configs.go); the bare base is
// the name operators before 1.8 used.
func (n names) copies() string             { return n.egress }
func (n names) daemonSet() string          { return n.egress + "-node" }
func (n names) copiesConfig() string       { return n.egress + "-config" }
func (n names) proxyService() string       { return n.egress }
func (n names) headless() string           { return n.egress + "-headless" }
func (n names) pdb() string                { return n.egress }
func (n names) netpol() string             { return n.egress + "-clients" }
func (n names) controller() string         { return n.egress + "-controller" }
func (n names) controllerConfig() string   { return n.egress + "-controller-config" }
func (n names) controllerHeadless() string { return n.egress + "-controller-headless" }
func (n names) controllerNetpol() string   { return n.egress + "-controller" }
func (n names) ui() string                 { return n.egress + "-controller-ui" }
func (n names) uiSession() string          { return n.egress + "-controller-ui-session" }
func (n names) peersClient() string        { return n.egress + "-peers-client" }

// controllerSA is the controller's ServiceAccount and RoleBinding (one per
// Egress, owned by it). The prefix keeps the name distinctive: the chart's
// ValidatingAdmissionPolicy recognizes the controllers by it.
func (n names) controllerSA() string     { return ControllerSAPrefix + n.egress }
func (n names) svcDNS(svc string) string { return svc + "." + n.ns + ".svc.cluster.local." }

// commonLabels are the labels of all objects of this Egress.
func (n names) commonLabels(app string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       app,
		"app.kubernetes.io/instance":   n.egress,
		"app.kubernetes.io/managed-by": managedBy,
		"app.kubernetes.io/part-of":    "egress",
		LabelEgress:                    n.egress,
	}
}

// selector is the default pod selector (new installation).
func (n names) selector(app string) map[string]string {
	return map[string]string{"app.kubernetes.io/name": app, "app.kubernetes.io/instance": n.egress}
}
