package v1alpha1

// EgressStatus is the observed state (written by the operator).
type EgressStatus struct {
	// Object generation this state was built for.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Verdict of the controller: ok, degraded, critical, unknown.
	Verdict string `json:"verdict,omitempty"`
	// Reason for the verdict: a machine-readable code (CamelCase).
	Reason string `json:"reason,omitempty"`
	// Reason in words, in the operator's language.
	Message string `json:"message,omitempty"`
	// A planned change is in progress (rollout, number of instances, mode switch).
	Changing bool `json:"changing,omitempty"`
	// Instances.
	Copies CopiesStatus `json:"copies,omitempty"`
	// "ready/requested" for kubectl get: "3/4" while fewer instances are ready than were asked for (including the ones the nodes cannot take, see copies.requested).
	Ready string `json:"ready,omitempty"`
	// Instance version from the template (image tag or digest prefix).
	Version string `json:"version,omitempty"`
	// Rollout.
	Rollout RolloutStatus `json:"rollout,omitempty"`
	// Upstream servers.
	Servers []ServerStatus `json:"servers,omitempty"`
	// Connection to the bannin agents.
	Peers *PeersStatus `json:"peers,omitempty"`
	// Controller.
	Controller ControllerStatus `json:"controller,omitempty"`
	// When the object was first ready (verdict ok), RFC 3339; empty: never yet. Until then the start of the object (the controller starting, instances and tunnels coming up) writes no events of its own.
	FirstReadyTime string `json:"firstReadyTime,omitempty"`
	// Conditions: Reconciled, Ready, Progressing, Degraded.
	Conditions []Condition `json:"conditions,omitempty" egress:"listMapKey=type"`
}

// CopiesStatus describes the instances.
type CopiesStatus struct {
	// Mode: fixed or daemonset.
	Mode string `json:"mode,omitempty"`
	// How many instances there should be now: what the controller keeps and judges by (in fixed mode no more than the nodes can take).
	Desired int32 `json:"desired"`
	// How many instances were asked for: spec.copies.count in fixed mode, even when the nodes can take fewer (then desired is less, condition CapacityLimited); in daemonset mode the same as desired (one per eligible node).
	Requested int32 `json:"requested"`
	// Instances visible.
	Total int32 `json:"total"`
	// Instances ready.
	Ready int32 `json:"ready"`
	// A change of the number of instances that is accepted but waits (the controller's reason and, when known, the time); absent when nothing waits.
	Pending *PendingChange `json:"pending,omitempty"`
}

// PendingChange is a change of the number of instances that waits.
type PendingChange struct {
	// Number of instances now.
	From int32 `json:"from"`
	// Number of instances after this step (a scale-down goes one instance at a time).
	To int32 `json:"to"`
	// Why it waits: the controller's code (scaling.plan.blocked_by: interval, converging, rollout, not_ready, verdict, config_wait, dry_run, ...).
	BlockedBy string `json:"blockedBy"`
	// Not earlier than this time (RFC 3339), when known in advance (spec.copies.changeInterval); empty otherwise.
	NotBefore string `json:"notBefore,omitempty"`
	// The change, why it waits and until when, in the operator's language.
	Message string `json:"message,omitempty"`
}

// RolloutStatus describes the rollout.
type RolloutStatus struct {
	// Phase: idle, pending (since 1.10.0: about to start, the set is being brought to the new template), canary, verify, waiting_promotion, promoting, done, stopped, blocked, off (no rollouts: no StatefulSet), unknown (the controller has just started and has not read the StatefulSet yet; the operator keeps the last known phase meanwhile).
	Phase string `json:"phase,omitempty"`
	// Version being rolled out.
	Target string `json:"target,omitempty"`
	// Canary instance.
	Canary string `json:"canary,omitempty"`
	// Instances updated.
	Updated int32 `json:"updated,omitempty"`
	// Instances in the rollout.
	Total int32 `json:"total,omitempty"`
	// What to do while the rollout is awaiting promotion (operator's language).
	Hint string `json:"hint,omitempty"`
	// Phase in words (operator's language).
	Message string `json:"message,omitempty"`
}

// ServerStatus is an upstream server across all instances.
type ServerStatus struct {
	// Upstream name.
	Name string `json:"name"`
	// healthy (on all instances), partial (on some), down (on none).
	State string `json:"state,omitempty"`
	// Number of instances it is healthy on.
	Healthy int32 `json:"healthy"`
	// Out of how many.
	Total int32 `json:"total"`
	// Actual exit address to the internet.
	ExitIP string `json:"exitIP,omitempty"`
	// Actual exit country.
	ExitCountry string `json:"exitCountry,omitempty"`
	// The bannin agent is reachable (null: no agent).
	AgentReachable *bool `json:"agentReachable,omitempty"`
	// Registration at the agent with the join token (agent.joinTokenSecretRef), as the running controller saw it: joined (the agent registered the controller's key), failed (the agent refused the token); empty: the token was not needed or not presented yet.
	AgentJoin string `json:"agentJoin,omitempty"`
	// Why the agent refused the join token (operator's language); never the token itself.
	AgentJoinMessage string `json:"agentJoinMessage,omitempty"`
	// The server is being added to a working object: it has not been healthy on every instance yet, and is within the start grace or its agent awaits the registration. Its own problems do not count meanwhile (a planned change instead). Absent otherwise, and from a controller older than 1.9.0.
	Introducing bool `json:"introducing,omitempty"`
	// Share of the connections through this server over the last hour that ended abnormally after being established (reset, timeout, nothing from the destination, idle timeout), in whole percent ("2%"). Absent: fewer than 50 connections in the hour, or a controller older than 1.9.0. The details are in the controller's /status (upstreams[].conn_stats).
	AbnormalRatio string `json:"abnormalRatio,omitempty"`
	// Share of the connections through this server over the last hour whose first byte from the destination came later than 8 s, in whole percent. Absent: as for abnormalRatio.
	SlowRatio string `json:"slowRatio,omitempty"`
	// Set only while the bannin agent cannot be reached or refuses this controller: a countdown — when the slots of this cluster there expire unless it is reached (RFC 3339, UTC); then the agent deletes them and the tunnels through this server stop. The leases are renewed once the agent answers. Absent in normal operation (the agent answers; the current lease is upstreams[].agent.lease_expires_at in the controller's /status), when no slot is known, and from a controller older than 1.9.0.
	SlotsExpireAt string `json:"slotsExpireAt,omitempty"`
}

// PeersStatus is the connection to the bannin agents.
type PeersStatus struct {
	// Cluster in the slot names that the controller uses (spec.peers.cluster or its default), once applied.
	Cluster string `json:"cluster,omitempty"`
	// Secret with the controller's client key pair.
	ClientSecretName string `json:"clientSecretName,omitempty"`
	// Fingerprint of the controller's client key: register it with the agent (clients[].public_key_sha256).
	ClientKeyFingerprint string `json:"clientKeyFingerprint,omitempty"`
	// How the bannin agents are to recognise this cluster, decided by the controller's certificate: key (by clientKeyFingerprint: a self-signed certificate, the pair the operator creates or a pinned pair of spec.peers.clientSecretName), uri or cn (by clientIdentity: a certificate issued by a CA, whose key changes with every reissue; the agent trusts that CA, tls.mode ca or mixed). registerCommand uses this form. Empty: not told yet (a controller older than 1.9.0 registers by the key).
	ClientIdentityKind string `json:"clientIdentityKind,omitempty"`
	// The URI SAN (clientIdentityKind uri) or the Common Name (cn) of the controller's certificate that the agents register (bannin client add -uri / -cn). Empty for key.
	ClientIdentity string `json:"clientIdentity,omitempty"`
	// The command that registers this cluster at a bannin agent, with the slot limit this object suggests (-max-slots: max(2 × count, count + eligible nodes), 2 × count while the nodes are unknown, at least 4, rounded up to a multiple of 4, at most 250; it only goes up while the object lives): it identifies the cluster as clientIdentityKind says (-key, -uri or -cn). Run it on the VPN server as root, with <address> replaced by the address the cluster connects from (the controller cannot know it; `bannin rejected` on the server lists the addresses its agent has just refused). Kept when every agent accepts the cluster: it is also the command for a server added later; whether one is needed now is told by unregistered.
	RegisterCommand string `json:"registerCommand,omitempty"`
	// Servers whose bannin agent answers but does not let this cluster in yet (its key is not registered there, or its address is not admitted): run registerCommand on them. Empty: nothing to register.
	Unregistered []string `json:"unregistered,omitempty"`
	// Servers whose bannin agent lets this cluster in but refuses slots of some instances (the slot limit of this cluster's client, the agent's limit for all clients, a cluster not allowed to the key, read-only, no free address…): one entry per server and cause, with the instances it affects and what to run on the server. Empty: no agent refuses a slot.
	Refused []PeersRefusal `json:"refused,omitempty"`
	// Servers where a slot limit is lower than what this object may need (registerCommand's -max-slots), said before it is hit: the slot limit of this cluster's client (reason AgentSlotLimitLow) or the room left under the agent's limit for all clients, peers.max_slots (AgentServerSlotsLow). Nothing is refused yet; the message says what to raise and how. Empty: the limits are enough.
	LimitWarnings []PeersLimitWarning `json:"limitWarnings,omitempty"`
	// Servers at whose bannin agent the controller has reported slots of this object's cluster, kept for the life of the object. On deletion an agent that does not answer is waited for (spec.deletion.timeout) only if it is listed here; at any other agent that does not answer or does not know the controller's key there is nothing to release, and deletion does not wait for it.
	SlotsHeldAt []string `json:"slotsHeldAt,omitempty"`
	// Servers removed from spec.servers whose slots of this cluster the controller is releasing at their bannin agents: what it needs to reach the agent (no longer in the spec) is kept here until the release is reported or spec.deletion.timeout has passed since the removal. Absent when no server is leaving.
	Leaving []PeersLeaving `json:"leaving,omitempty"`
	// Agents reachable.
	ServersReachable int32 `json:"serversReachable"`
	// Agents in total.
	Servers int32 `json:"servers"`
}

// PeersLeaving is a server removed from spec.servers whose slots are being released at its bannin agent.
type PeersLeaving struct {
	// Server (the former spec.servers[].name).
	Server string `json:"server" egress:"required"`
	// URL of its bannin agent (the former agent.url).
	AgentURL string `json:"agentURL" egress:"required"`
	// Name in the agent's certificate (the former agent.serverName).
	ServerName string `json:"serverName,omitempty"`
	// Fingerprints of the agent's public key (the former agent.pins), public values: the agent is verified by them and by spec.peers.caSecretRef, if set.
	Pins []string `json:"pins,omitempty"`
	// When the server was removed (RFC 3339).
	Since string `json:"since" egress:"required"`
}

// PeersRefusal is a bannin agent that refuses slots of this cluster for one cause.
type PeersRefusal struct {
	// Server (spec.servers[].name).
	Server string `json:"server" egress:"required"`
	// The cause, as the Ready reason it gives: AgentSlotLimit, AgentServerFull, AgentClusterNotAllowed, AgentReadOnly, AgentAddressExhausted, AgentKeyInUse, AgentRequestInvalid, AgentServerError, AgentBusy, AgentRefused, NotRegisteredAtAgent, AgentSourceNotAdmitted.
	Reason string `json:"reason" egress:"required"`
	// The agent's error code (slot_limit, forbidden_cluster, read_only…).
	Code string `json:"code,omitempty"`
	// Instances whose slots it refuses.
	Instances []string `json:"instances,omitempty"`
	// What is wrong and the command for the VPN server, in the operator's language.
	Message string `json:"message,omitempty"`
}

// PeersLimitWarning is a slot limit at a bannin agent that is lower than what the object may need.
type PeersLimitWarning struct {
	// Server (spec.servers[].name).
	Server string `json:"server" egress:"required"`
	// AgentSlotLimitLow (this cluster's client, clients[].max_slots) or AgentServerSlotsLow (the agent's limit for all clients, peers.max_slots).
	Reason string `json:"reason" egress:"required"`
	// The limits, what the object may need and the command or config key that raises it, in the operator's language.
	Message string `json:"message,omitempty"`
}

// ControllerStatus describes the controller.
type ControllerStatus struct {
	// Controller replicas ready.
	ReadyReplicas int32 `json:"readyReplicas"`
	// URL of the full state (the controller's /status) inside the cluster.
	StatusURL string `json:"statusURL,omitempty"`
	// When the operator last received the controller state (RFC 3339).
	LastPollTime string `json:"lastPollTime,omitempty"`
	// Error receiving the state.
	PollError string `json:"pollError,omitempty"`
}

// Condition is a condition in the usual Kubernetes form.
type Condition struct {
	// Type: Reconciled, Ready, Progressing, Degraded.
	Type string `json:"type" egress:"required;maxLength=316"`
	// True, False or Unknown.
	Status string `json:"status" egress:"required;enum=True|False|Unknown"`
	// Object generation it was set for.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// When the status last changed (RFC 3339).
	LastTransitionTime string `json:"lastTransitionTime" egress:"required"`
	// Machine-readable reason (CamelCase).
	Reason string `json:"reason" egress:"required;maxLength=1024"`
	// Reason in words, in the operator's language.
	Message string `json:"message,omitempty" egress:"maxLength=32768"`
}

// Condition types.
const (
	CondReconciled  = "Reconciled"
	CondReady       = "Ready"
	CondProgressing = "Progressing"
	CondDegraded    = "Degraded"
	// CondCapacityLimited is True while more instances are requested than the
	// nodes can take: the egress works, with fewer instances than asked for.
	CondCapacityLimited = "CapacityLimited"
)
