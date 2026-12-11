package v1alpha1

// Rule is a CEL rule (x-kubernetes-validations) for a type schema.
type Rule struct {
	Rule    string
	Message string
	// Reason is FieldValueInvalid (default), FieldValueRequired or
	// FieldValueForbidden.
	Reason string
	// FieldPath is the field the error refers to (for kubectl).
	FieldPath string
}

// Rules are the CEL rules by Go type name: checks that the schema of a single
// field cannot express. The messages are in English: the API server shows
// them to every user, and they are not translated.
var Rules = map[string][]Rule{
	"Egress": {
		{Rule: "self.metadata.name.size() <= 40", Message: "metadata.name must be at most 40 characters (names of instances and services are derived from it)"},
		{
			Rule:    "!self.spec.servers.exists(s, has(s.keySource) && s.keySource == 'file') || (has(self.spec.tunnels) && has(self.spec.tunnels.keysSecretName) && self.spec.tunnels.keysSecretName != '')",
			Message: "spec.tunnels.keysSecretName is required when a server uses keySource: file", Reason: "FieldValueRequired", FieldPath: ".spec.tunnels.keysSecretName",
		},
		{
			Rule:    "!has(self.spec.ui) || !has(self.spec.ui.enabled) || !self.spec.ui.enabled || has(self.spec.ui.passwordSecretRef)",
			Message: "spec.ui.passwordSecretRef is required when the UI is enabled", Reason: "FieldValueRequired", FieldPath: ".spec.ui.passwordSecretRef",
		},
	},
	"ServerSpec": {
		{
			Rule:    "(has(self.keySource) && self.keySource == 'file') || (has(self.serverPublicKey) && has(self.agent))",
			Message: "keySource: managed requires serverPublicKey and agent", Reason: "FieldValueRequired",
		},
	},
	"CopiesSpec": {
		{Rule: "!has(self.count) || !has(self.min) || self.count >= self.min", Message: "count must not be less than min"},
	},
	"QueueSpec": {
		{
			Rule:    "!has(self.store) || self.store != 'redis' || (has(self.redis) && ((has(self.redis.addr) && self.redis.addr != '') || (has(self.redis.sentinelAddrs) && size(self.redis.sentinelAddrs) > 0)))",
			Message: "store: redis requires redis.addr or redis.sentinelAddrs", Reason: "FieldValueRequired",
		},
	},
}
