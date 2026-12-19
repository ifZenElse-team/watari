package i18n

// Rollout and planned changes of the controller (internal/controller:
// rollout.go, rollout_config.go, planned.go, planned_ds.go).
func init() {
	register(EN, "rollout", map[string]string{
		// Rollout mode (rollout.mode_text).
		"rollout.mode.unknown":          "not known yet: the controller has not read the instances' StatefulSet from the Kubernetes API (it has just started, or the API is unavailable)",
		"rollout.mode.no_statefulset":   "StatefulSet not read — no rollout is run",
		"rollout.mode.controller_short": "the controller runs the rollout",
		"rollout.mode.controller":       "the controller runs the rollout: canary, verification, gate, then the rest one by one",

		// Rollout phase (rollout.phase_text).
		"rollout.phase.mode_switch":     "mode switch in progress — the rollout starts after it",
		"rollout.phase.update_strategy": "the StatefulSet has updateStrategy {type}: the controller runs rollouts only with OnDelete — set updateStrategy.type: OnDelete in its manifest",
		// The StatefulSet's update strategy is not OnDelete (issues[] statefulset_update_strategy).
		"rollout.issue.update_strategy":           "StatefulSet {name}: updateStrategy {type} is not supported: the controller runs the rollout (canary, verification, promotion) only with OnDelete and does not start one now, while Kubernetes updates the instances by itself on every template change; in the manifest set updateStrategy.type: OnDelete and remove rollingUpdate",
		"rollout.issue.update_strategy_partition": "StatefulSet {name}: updateStrategy {type} with partition {partition} is not supported: the previous rollout scheme was removed, the controller does not follow partition and runs the rollout (canary, verification, promotion) only with OnDelete; in the manifest set updateStrategy.type: OnDelete and remove rollingUpdate.partition",
		"rollout.phase.sts_converging":            "the StatefulSet controller has not processed the new template yet",
		"rollout.phase.ds_converging":             "the DaemonSet is being updated to the StatefulSet template",
		"rollout.phase.stopped":                   "rollout {version} stopped: {reason}. The other instances run the previous version; fix it with a new version or a revert in git",
		"rollout.phase.stopped_egress":            "rollout {version} stopped: {reason}. The other instances run the previous version; fix it with a new version or by returning the previous one",
		"rollout.phase.verify_canary":             "rollout {version}: canary {instance} — {check}",
		"rollout.phase.verify_promoting":          "rollout {version}: promoting, {updated} of {total} updated; verifying {instance} — {check}",
		"rollout.phase.verify":                    "rollout {version}: verifying {instance} — {check}",
		"rollout.phase.blocked":                   "rollout {version}: {updated} of {total} updated; waiting for: {why}",
		"rollout.phase.waiting":                   "rollout {version}: canary {canary} healthy for {for}, awaiting promotion — rollout.promote: {promote} in the controller configuration",
		// Under the operator the person promotes on the Egress object: by the
		// annotation, or by spec.rollout.promote while the annotation is not set.
		"rollout.phase.waiting_egress":            "rollout {version}: canary {canary} healthy for {for}, awaiting promotion: annotate the Egress object with {annotation}={tag} (or set spec.rollout.promote: {promote})",
		"rollout.phase.waiting_egress_annotation": "rollout {version}: canary {canary} healthy for {for}, awaiting promotion: set the annotation {annotation}={tag} on the Egress object (it is {current} now and overrides spec.rollout.promote)",
		"rollout.phase.canary":                    "rollout {version}: canary {instance}",
		"rollout.phase.promoting":                 "rollout {version}: promoting, {updated} of {total} updated, next {instance}",
		"rollout.phase.with_wait":                 "{phase} — waiting for: {why}",

		// Verification of an updated instance.
		"rollout.verify.waiting":   "waiting for: {check} (deadline {deadline})",
		"rollout.verify.healthy":   "healthy for {for} of {need}",
		"rollout.verify.only":      "healthy for only {for} of {need}",
		"rollout.verify.holds":     "stable for {for} of {need}",
		"rollout.stopped":          "{instance} on the new version {version} did not become healthy within {timeout}: {why}",
		"rollout.proven_unhealthy": "{instance} (already on the new version) is unhealthy now: {why}",

		// Canary selection rule (rollout.canary_rule).
		"rollout.canary_rule.highest":           "the instance with the highest ordinal",
		"rollout.canary_rule.last_node":         "the last one by node name",
		"rollout.canary_rule.configured":        "rollout.canary: {canary} (if it does not exist — {fallback})",
		"rollout.canary_rule.configured_egress": "spec.rollout.canary: {canary} (if it does not exist — {fallback})",

		// Who promoted the rollout (rollout.promoted_by).
		"rollout.promoted_by.auto":   "automatically (rollout.promote: auto)",
		"rollout.promoted_by.git":    "promoted in git: rollout.promote: {promote}",
		"rollout.promoted_by.revert": "return to the last released version (revert in git) — no gate",
		// The same under the operator ({source}: rollout.promote_source.*).
		"rollout.promoted_by.auto_egress":   "automatically ({source})",
		"rollout.promoted_by.egress":        "promoted on the Egress object: {source}",
		"rollout.promoted_by.revert_egress": "return to the last released version — no gate",
		"rollout.promote_source.spec":       "spec.rollout.promote: {value}",
		"rollout.promote_source.annotation": "annotation {annotation}={value}",

		// What the next step waits for (rollout.blocked_text).
		"rollout.block.recreating":           "{instance} is already being recreated",
		"rollout.block.verdict":              "verdict {verdict} — not touching instances",
		"rollout.block.api":                  "pod state from the API is unknown or stale",
		"rollout.block.api_error":            "pod state from the API is unknown or stale: {error}",
		"rollout.block.set_stale":            "{kind} data from the API is unknown or stale: the target revision may be an old one{err}",
		"rollout.block.min_available":        "healthy instances other than {instance}: {healthy}, at least {need} required (rollout.min_available)",
		"rollout.block.min_available_egress": "healthy instances other than {instance}: {healthy}, at least {need} required (spec.rollout.minAvailable)",
		"rollout.block.pdb": "PodDisruptionBudget did not allow evicting pod {pod} ({ago} ago, retry in {retry}): {error} — " +
			"check the instances' PDB: a DaemonSet needs an integer minAvailable (docs/reference.md, \"Controller permissions\", PDB)",
		"rollout.block.dry_run": "dry run ({setting}: false): reporting only",

		// Next action (scaling action reason).
		"rollout.reason.canary":  "canary {instance} → {version}",
		"rollout.reason.promote": "update {instance} → {version} ({n} of {total})",

		// Rollout history (rollout.history[].text).
		"rollout.history.superseded":      "superseded by the new version {version}",
		"rollout.history.reverted":        "cancelled: version {version} restored in git",
		"rollout.history.reverted_egress": "cancelled: version {version} restored",
		"rollout.history.done":            "rollout {version} completed: {updated} of {total} updated in {took}",

		// Instance in a rollout (rollout.copies[].text).
		"rollout.copy.updating": "being recreated",
		"rollout.copy.canary":   "canary, on the new version",
		"rollout.copy.updated":  "on the new version",
		"rollout.copy.stopping": "stopping for the update",
		"rollout.copy.outdated": "on the previous version",

		"rollout.from_build":          "build {build}",
		"rollout.promote_hint":        "check the canary {canary} and promote the rollout: rollout.promote: \"{version}\" in the controller configuration; the other instances run the previous version",
		"rollout.promote_hint_egress": "check the canary {canary} and promote the rollout: annotate the Egress object with {annotation}={version}; the other instances run the previous version",

		// Status line of the text view.
		"rollout.status.idle":  "rollout: all instances on {version}",
		"rollout.status.phase": "rollout: {text}",
		"rollout.status.trim":  "rollout ",

		// Promotion gate in words (rollout.promote_text).
		"rollout.promote.manual":        "after the canary — wait for promotion (rollout.promote: <version> in git)",
		"rollout.promote.manual_egress": "after the canary — wait for promotion (annotation {annotation}=<version> on the Egress object, or spec.rollout.promote)",
		"rollout.promote.auto":          "after the canary — continue automatically once it has been healthy for {soak}",
		"rollout.promote.version":       "version {version} promoted; any other version awaits promotion",

		// Configuration errors.
		"rollout.config.need_scaling":   "rollout: the scaling block is required — the rollout goes through the Kubernetes API",
		"rollout.config.promote":        "rollout.promote: {value} — manual, auto or a version (image tag, digest)",
		"rollout.config.promote_source": "rollout.promote_source: {value}: allowed are spec and annotation",
		"rollout.config.range":          "rollout.{name}: from {min} to {max}",
		"rollout.config.min_available":  "rollout.min_available: 0 (all other instances) or more",
		"rollout.config.canary":         "rollout.canary: {value} — an instance name",

		// controller -check.
		"rollout.check.daemonset": "daemonset mode: the instances are DaemonSet {daemonset} (created and managed by the controller; " +
			"needs permissions on daemonsets and list nodes, docs/reference.md, \"Controller permissions\"), StatefulSet {statefulset} — 0 instances",
		"rollout.check.rollout": "rollout: run by the controller if the StatefulSet has updateStrategy OnDelete (always for a DaemonSet); " +
			"{promote}; soak {soak}, pause {pause}, verify_timeout {verify_timeout}",
		"rollout.check.auto_warning": "rollout.promote: auto — after the canary the rollout continues without a human",

		// Capacity (fixed, respect_capacity).
		"planned.capacity.ignored":          "node capacity is not taken into account ({setting}: false)",
		"planned.capacity.no_anti_affinity": "the pod template has no \"one instance per node\" rule (required podAntiAffinity on kubernetes.io/hostname) — capacity does not limit",
		"planned.capacity.no_nodes":         "node list not received — capacity unknown, desired = count",
		"planned.capacity.no_nodes_error":   "node list not received: {error} — capacity unknown, desired = count",
		"planned.capacity.desired":          "requested {requested}, fits {fits}: {nodes}",
		"planned.capacity.nodes_none":       "no suitable nodes",
		"planned.capacity.nodes":            "{n} suitable {n:node|nodes} ({list})",

		// Causes of a planned change (planned.changes[].cause).
		"planned.cause.mode_switch_from_ds": "mode switch from daemonset to {mode} ({setting})",
		"planned.cause.node_fits":           "a node can take an instance: {capacity} (requested {requested})",
		"planned.cause.fewer_nodes":         "fewer nodes than instances: {capacity} (requested {requested})",
		"planned.cause.count":               "{setting} setting: {count} (controller configuration)",
		"planned.cause.count_egress":        "{setting} setting: {count} (Egress object)",
		"planned.cause.manual_replicas":     "StatefulSet spec.replicas changed outside the controller: {replicas}",
		"planned.cause.replicas":            "StatefulSet spec.replicas: {replicas}",
		"planned.cause.rollout_detail":      "rollout: {detail}",
		"planned.cause.rollout_version":     "rollout of {version}",
		"planned.cause.rollout_git":         "version {version} in git",
		"planned.cause.rollout_egress":      "version {version} of the Egress object",
		"planned.cause.stopped":             "{instance} stopped normally",
		"planned.cause.config":              "controller configuration changed",
		"planned.cause.ds_switch_away":      "mode switch to {mode} ({setting}): DaemonSet instances leave one by one",
		"planned.cause.ds_switch_to":        "mode switch to daemonset ({setting})",
		"planned.cause.ds_excluded":         "node {node} excluded from the DaemonSet",
		"planned.cause.ds_node_removed":     "node {node} removed from the cluster",
		"planned.cause.ds_node_unsuitable":  "node {node} is no longer suitable for instances",
		"planned.cause.ds_node_fits":        "node {node} is suitable for an instance",

		// A node in words.
		"planned.node.maintenance": "node {node} is under maintenance",

		"planned.note.stale_api": "StatefulSet or pod data from the Kubernetes API is stale or missing — planned changes are not recognized, states are shown as they are",
		"planned.note.disabled":  "scaling is off (no scaling block): planned changes are not recognized",

		// Phase of an instance in a planned transition.
		"planned.phase.creating":         "being created",
		"planned.phase.recreating":       "being recreated",
		"planned.phase.stopping_update":  "stopping for the update",
		"planned.phase.evicting":         "being evicted from node {node} (under maintenance)",
		"planned.phase.stopping":         "stopping",
		"planned.phase.waiting_node":     "waiting for a node: {nodes} under maintenance, no free suitable nodes",
		"planned.phase.pending":          "waiting to be scheduled",
		"planned.phase.checking":         "started, checking tunnels",
		"planned.phase.starting":         "starting",
		"planned.phase.starting_updated": "starting after the update",
		"planned.phase.refused":          "the agent at {upstream} refuses the slot: {why}",
		"planned.phase.node_down":        "node not responding (under maintenance) — the instance will come back with the node",

		// Kind of a planned change in words (instances[].planned_text).
		"planned.kind.count":       "instance count",
		"planned.kind.rollout":     "rollout",
		"planned.kind.maintenance": "node maintenance",
		"planned.instance_text":    "{kind}: {phase} ({cause}), {elapsed} of {limit}",

		// Completed planned changes (planned.recent[].text).
		"planned.event.stopped":          "{instance} stopped normally: instance count {from} → {to} ({cause}), stopping took {took}",
		"planned.event.started":          "{instance} started and ready: instance count {from} → {to} ({cause}), in {took}",
		"planned.event.updated":          "{instance} updated ({cause}), in {took}",
		"planned.event.back":             "{instance} is working again (was: {cause}), the wait took {took}",
		"planned.event.slots_removed":    "connections of {instance} removed from {upstreams}",
		"planned.event.ds_stopped":       "DaemonSet instance {instance} stopped normally: {cause}, stopping took {took}",
		"planned.event.ds_stopped_no_ds": "DaemonSet instance {instance} stopped normally ({cause}), stopping took {took}",
		"planned.event.ds_updated":       "DaemonSet instance {instance} updated ({cause}), in {took}",
		"planned.event.ds_started":       "DaemonSet instance {instance} started and ready ({cause}), in {took}",
		"planned.event.ds_node_back":     "node {node} is back, the instance is working again (wait {took})",

		// Planned changes in progress (planned.changes[].text).
		"planned.elapsed_limit":         "{elapsed} of {limit}",
		"planned.change.ds_down":        "DaemonSet instance {instances} is leaving ({cause}), {elapsed}",
		"planned.change.scale_down":     "instance count {from} → {to} ({cause}): {instances} stopping normally, {elapsed}",
		"planned.change.scale_up":       "instance count {from} → {to} ({cause}): {instances} {phases}, {elapsed}",
		"planned.change.ds_up":          "new DaemonSet instance ({cause}): {instances} {phases}, {elapsed}",
		"planned.change.rollout":        "rollout: {instances} {phases}, {elapsed}",
		"planned.change.maintenance":    "{cause}: {instances} {phases}, {elapsed}",
		"planned.change.cleanup":        "connections of {instances} are being removed from {upstreams}: the instance stopped normally",
		"planned.change.overdue":        "{text} — time limit exceeded ({limit}), the instance's problems count in the verdict again",
		"planned.change.config_wait":    "new configuration being applied: waiting for the second controller replica, {elapsed} of {wait}",
		"planned.waiting.text":          "instance count {from} → {to}{target}: waiting — {why}",
		"planned.waiting.until":         "instance count {from} → {to}{target}: waiting, not earlier than {at} — {why}",
		"planned.waiting.not_done":      "instance count {from} → {to}{target}: not done — {why}",
		"planned.waiting.target":        " (on the way to {desired})",
		"planned.change.config_overdue": "the new configuration did not reach all controller replicas within {wait} — instance count changes were applied per the leader's configuration",
		"planned.issue":                 "planned change — {text}",
	})
}
