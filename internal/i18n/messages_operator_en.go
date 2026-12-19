package i18n

// Operator area: Egress conditions, events and status.message (rendered in
// the operator language), spec checks, and the `watari operator` command
// line.
func init() {
	register(EN, "operator", map[string]string{
		// Reconciliation result (Reconciled condition).
		"op.reconciled":         "objects created and brought in line with spec (generation {generation})",
		"op.reconciled.copies":  "objects created and brought in line with spec (generation {generation}); the instances that are not on the target version yet keep the configuration written for their version, so spec changes reach them when the rollout replaces them (see status.rollout)",
		"op.reconciled.ctl":     "objects created and brought in line with spec (generation {generation}); the controller replicas of the previous version keep the configuration written for their version until the Deployment replaces them",
		"op.invalid_spec":       "spec rejected: {error}",
		"op.apply_failed":       "{kind} {name} not applied: {error}",
		"op.owned_by_other":     "{kind} {name} already belongs to another object ({owner}); leaving it alone. Rename the Egress or delete the object",
		"op.not_owned":          "{kind} {name} already exists and does not belong to this object; leaving it alone. Rename the Egress or delete the object",
		"op.waiting_previous":   "{kind} {name} still belongs to the deleted previous Egress of this name; waiting for Kubernetes to remove it (seconds)",
		"op.previous_stuck":     "{kind} {name} still belongs to the deleted previous Egress of this name after {age}: Kubernetes has not removed it (a finalizer, or the garbage collector is not running); leaving it alone. Delete the object",
		"op.rbac.role_mismatch": "RoleBinding {name} refers to {have}, not to the controller role {want} (the operator never changes or deletes RoleBindings): delete it, the operator creates it again",
		"op.peers_conflict":     "peers cluster {cluster} is already used by Egress {other} through the common agent {agent}: the slots of both would be deleted by each other's controller, so nothing of this object is applied. Set another spec.peers.cluster here (and allow it at the agent), or remove the common server",

		// Rendering the configs.
		"op.render.instance_config":   "instance config",
		"op.render.controller_config": "controller config",

		// Spec checks beyond the CRD schema.
		"op.spec.agent_unverified":        "servers[{server}]: the agent is not verified by anything; agent.pins or peers.caSecretRef is required",
		"op.spec.unsafe_security_context": "{field}: {value} is not allowed: it would give the instance pods more than a proxy needs (the cluster administrator can permit it with the operator option {option})",
		"op.spec.security_context_object": "{field}: must be an object",
		"op.spec.cluster_too_long":        "spec.peers.cluster is required: the default peers cluster {cluster} ({length} characters, \"<namespace>-<name>\" with the cluster identifier or name) is longer than the agent allows ({max}); set spec.peers.cluster to a name of at most {max} characters (a-z, 0-9, \"-\") that no other Egress at the same agents uses",
		"op.spec.language":                "{field}: unsupported language {lang} (supported: en, ru)",

		// Events.
		"op.secret_created":       "created Secret {name}: {what}",
		"op.secret.ui_session":    "UI session key",
		"op.agent_joined":         "server {server}: the bannin agent registered this cluster with the join token",
		"op.server_added":         "server {server} added: it is being introduced (registration at its agent, tunnels on every instance); its problems count once it has been healthy on every instance or the start grace is over",
		"op.server_introduced":    "server {server} is healthy on every instance",
		"op.agent_join_failed":    "server {server}: the bannin agent refused the join token: {error}",
		"op.client_key_generated": "created a client key pair for the bannin agents (Secret {name}); fingerprint {pin}, cluster {cluster}: register them at every agent, on the VPN server as root (the command is in status.peers.registerCommand)",

		// Ready, Degraded and Progressing conditions, status.message.
		"op.controller_unreachable":   "controller state not received: {error}",
		"op.controller_starting":      "the controller is starting",
		"op.all_healthy":              "egress is up: {ready} of {desired} instances ready, all upstreams healthy",
		"op.all_healthy_requested":    "egress is up: {ready} of {desired} instances ready ({requested} requested), all upstreams healthy",
		"op.rollout_in_progress":      "rollout of {version}: {phase}",
		"op.rollout_template_pending": "the instances' template has changed; the controller has not taken it yet",
		"op.rollout_waiting":          "rollout of {version}: canary {canary} has been verified and is awaiting promotion. {hint}",
		"op.change_in_progress":       "planned change in progress: {text}",
		"op.scaling_postponed":        "accepted, not made yet: {text}",
		"op.with_pending":             "{message}; {pending}",
		"op.stable":                   "no changes",
		"op.capacity_fits":            "the requested number of instances fits on the nodes",

		// Deletion (finalizer).
		"op.slots_releasing":              "the object is being deleted: releasing the instances' slots at the bannin agents ({text})",
		"op.slots_released":               "the instances' slots at the bannin agents are released ({text}); deleting the object",
		"op.slots_release_timeout":        "slots at the agents not released within {timeout} ({text}); deleting the object anyway, the agent lease will release the rest; {left}",
		"op.slots_left":                   "slots may be left at {servers}: to remove them at once, run on each of these servers as root: {command}",
		"op.slots_left_none":              "the controller reported no slots at any agent",
		"op.slots_release_skipped":        "slots at the agents are not released (spec.deletion.releaseSlots: false, no connection to the agents, or no peers cluster was ever applied)",
		"op.slots_release_abandoned":      "the controller's Deployment is deleted (the namespace is being deleted, or foreground deletion), slots at the agents not released within {timeout} ({text}); deleting the object anyway, the agent lease will release the rest; {left}",
		"op.slots_release_waiting":        "the controller is receiving the command to release the slots",
		"op.server_slots_releasing":       "server {server} removed: the controller releases the slots of {cluster} at its bannin agent once the instances stop using it (waited for up to {timeout})",
		"op.server_slots_released":        "server {server} removed: {text}",
		"op.server_slots_release_timeout": "server {server} removed: its slots at the bannin agent were not confirmed released within {timeout} ({text}); the agent lease will release the rest; to remove slots of {cluster} left there at once, run on that server as root: {command}",
		"op.server_slots_release_skipped": "server {server} removed: its slots of {cluster} at the bannin agent are not released (spec.deletion.releaseSlots: false); the agent lease will release them; to remove them at once, run on that server as root: {command}",
		"op.server_slots_no_agents":       "server {server} removed: no peers cluster was ever applied (status.peers.cluster), so the controller has no slots to release at its bannin agent",
		"op.server_slots_no_report":       "the controller has not reported it yet",
		"op.server_slots_old_controller":  "the controller (older than 1.9.0) does not release the slots of a removed server",

		// `watari operator` command line.
		"op.cli.no_image":                       "-image (WATARI_IMAGE) is not set: the controller needs the operator image",
		"op.cli.controller_role_required":       "-controller-role (WATARI_CONTROLLER_ROLE) is not set: the role the controllers are bound to",
		"op.cli.controller_role_kind":           "-controller-role-kind {kind}: ClusterRole or Role; watching all namespaces requires ClusterRole",
		"op.cli.kube_api":                       "Kubernetes API",
		"op.cli.cluster_name":                   "-cluster-name (WATARI_CLUSTER_NAME) {value}: expected [a-z0-9-]{1,20} — the name of this Kubernetes cluster in the default peers cluster",
		"op.cli.resync":                         "-resync {value}: must not be negative (0: the default, 15s)",
		"op.cli.log_level":                      "-log-level (WATARI_LOG_LEVEL) {value}: allowed values are debug, info, warn, error",
		"op.flag.watch_namespace":               "namespaces of the Egress objects, comma-separated; empty: all namespaces",
		"op.flag.namespace":                     "own namespace (leader Lease)",
		"op.flag.image":                         "own image: the image of the controller and the default image of the instances (required)",
		"op.flag.controller_role":               "role the controller of every Egress is bound to (RoleBinding in the object's namespace; required)",
		"op.flag.controller_role_kind":          "kind of -controller-role: ClusterRole | Role (a Role must exist in every watched namespace)",
		"op.flag.nodes_binding":                 "ClusterRoleBinding for reading nodes whose subjects the operator maintains; empty: the controllers do not read nodes",
		"op.flag.allow_unsafe_security_context": "apply spec.copies.securityContext and podSecurityContext as written, including privileged, allowPrivilegeEscalation, added capabilities, procMount, Unconfined seccomp/AppArmor profiles (default: such an Egress is rejected)",
		"op.flag.cluster_name":                  "name of this Kubernetes cluster, [a-z0-9-]{1,20}: the default peers cluster is <name>-<object> (<name>-<namespace>-<object> when the namespace is not named as the object); empty: <object>-<id> or <namespace>-<object>-<id>, where <id> is 6 hex characters of the UID of the kube-system namespace",
		"op.flag.lease":                         "name of the leader Lease",
		"op.flag.listen":                        "service port: /healthz /readyz /metrics",
		"op.flag.resync":                        "reconciliation period of each object (status)",
		"op.flag.kube_server":                   "API server address; empty: from inside the cluster",
		"op.flag.kube_token_file":               "token file; empty: the pod's ServiceAccount",
		"op.flag.kube_ca_file":                  "API server CA; empty: the pod's ServiceAccount",
		"op.flag.lang":                          "language of conditions, events and status.message, and the default spec.language: en | ru",
		"op.flag.log_level":                     "debug | info | warn | error",

		// /readyz of a replica that is not ready yet.
		"op.readyz.not_listed": "not ready: {scope}: Egress objects cannot be listed yet: {error}",
		"op.readyz.not_tried":  "not ready: {scope}: Egress objects not listed yet (the first attempt is in progress)",
		"op.readyz.scope_all":  "all namespaces",
		"op.readyz.scope_ns":   "namespace {namespace}",
	})
}
