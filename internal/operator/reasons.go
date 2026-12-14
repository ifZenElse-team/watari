package operator

// Reasons of the Egress status conditions and of the Kubernetes events the
// operator writes. They are machine values: stable CamelCase strings that
// automation and alerts may rely on; they are never translated. The
// human-readable text next to a reason (condition message, event message,
// status.message) is a catalog message (keys op.*) rendered in the
// operator's language.
//
// Reasons of the Ready and Degraded conditions when the verdict is not ok
// come from the controller's issue kind (no_healthy_tunnels ->
// NoHealthyTunnels, see camel).
const (
	ReasonReconciled   = "Reconciled"
	ReasonInvalidSpec  = "InvalidSpec"
	ReasonApplyFailed  = "ApplyFailed"
	ReasonOwnedByOther = "OwnedByOther"
	// ReasonWaitingForPrevious: an object the operator needs still belongs
	// to the deleted previous Egress of the same name (deleted and created
	// again at once); the garbage collector removes it within seconds.
	// Reconciled False, a Normal event; OwnedByOther after previousWaitMax.
	ReasonWaitingForPrevious    = "WaitingForPrevious"
	ReasonSecretCreated         = "SecretCreated"
	ReasonClientKeyGenerated    = "ClientKeyGenerated"
	ReasonControllerUnreachable = "ControllerUnreachable"
	ReasonControllerStarting    = "ControllerStarting"
	ReasonAllHealthy            = "AllHealthy"
	ReasonRolloutInProgress     = "RolloutInProgress"
	ReasonRolloutWaiting        = "RolloutWaitingPromotion"
	ReasonChangeInProgress      = "ChangeInProgress"
	ReasonScalingPostponed      = "ScalingPostponed"
	ReasonStable                = "Stable"
	ReasonScalingCapacity       = "ScalingCapacity"
	ReasonCapacityFits          = "CapacityFits"
	ReasonVerdictDegraded       = "VerdictDegraded"
	// ReasonAwaitingRegistration: the controller's awaiting_registration —
	// an agent at which the cluster has never held a slot does not let it
	// in yet (a new object, a server just added). A waiting state, not a
	// failure: Ready False, Degraded False, Normal events.
	ReasonAwaitingRegistration = "AwaitingRegistration"
	// ReasonTunnelsStarting: the controller's tunnels_starting — no tunnel
	// has been healthy yet since the start or since an agent admitted the
	// cluster; the slots are being issued and the tunnels are coming up.
	// Not a failure either: Ready False, Degraded False, Normal events.
	ReasonTunnelsStarting       = "TunnelsStarting"
	ReasonSlotsReleasing        = "SlotsReleasing"
	ReasonSlotsReleased         = "SlotsReleased"
	ReasonSlotsReleaseTimeout   = "SlotsReleaseTimeout"
	ReasonSlotsReleaseSkipped   = "SlotsReleaseSkipped"
	ReasonSlotsReleaseAbandoned = "SlotsReleaseAbandoned"
	ReasonPeersClusterConflict  = "PeersClusterConflict"
	// Events about a join token (servers[].agent.joinTokenSecretRef).
	ReasonAgentJoined     = "AgentJoined"
	ReasonAgentJoinFailed = "AgentJoinFailed"
	// Events about a server added to a working object (#34): added and
	// being introduced; introduced (healthy on every instance).
	ReasonServerAdded      = "ServerAdded"
	ReasonServerIntroduced = "ServerIntroduced"
)

// States of a join token at an agent, as in the controller's /status
// (upstreams[].agent.join.state) and in status.servers[].agentJoin.
const (
	joinJoined = "joined"
	joinFailed = "failed"
)
