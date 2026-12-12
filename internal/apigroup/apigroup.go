// Package apigroup is the only place where the project's API group name is
// defined.
//
// Derived from it: the API group of the custom type (Egress, v1alpha1), the
// labels and annotations set by the operator and the controller
// (<group>/copies, <group>/owner, ...), the finalizer and the control
// annotations. The CRD and the chart templates are generated from the same
// value (`go generate ./...`, hack/gen): changing the project name or domain
// is a one-line edit below plus regeneration.
//
// Careful: a running installation has immutable selectors built from these
// labels (the selector of the instances' DaemonSet contains <group>/copies),
// so changing the group after installation is a separate migration
// (docs/operator.md, "Changing the API group and project name").
package apigroup

// Group is the API group and the prefix of labels and annotations.
const Group = "watari.ifzenelse.space"

// Key returns a label or annotation key in the project namespace:
// "<group>/<name>".
func Key(name string) string { return Group + "/" + name }

// Resource is the full kubectl resource name of the Egress kind,
// "egresses.<group>": unlike the short name "egress" it cannot name the kind
// of another API group installed in the same cluster. Commands that change
// or delete objects use it.
const Resource = "egresses." + Group
