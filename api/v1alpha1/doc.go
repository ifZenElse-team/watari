// Package v1alpha1 is the API of the custom type Egress (group
// apigroup.Group, version v1alpha1): what the user describes in spec and
// what the operator reports in status.
//
// These types are the single source of the schema: hack/gen generates the
// CRD (charts/watari/templates/crd.yaml) from the types, the `egress:"..."`
// tags and the field comments (`go generate ./...`); a test checks that the
// generated files are up to date. The field comments become the
// descriptions shown by `kubectl explain`.
//
// `egress:"..."` tags (separated by ";"): enum=a|b, default=<JSON>, min=,
// max=, minLength=, maxLength=, pattern=<regular expression>, minItems=,
// maxItems=, required, listMapKey=<field> (a list keyed by that field),
// preserve (an arbitrary Kubernetes object: the API server checks its schema
// when it is applied in the StatefulSet/Deployment), duration (a Go
// duration: 30s, 5m). Defaults from the tags are applied both by the API
// server (CRD schema) and by the operator (Default), the same way.
//
//go:generate go run ../../hack/gen
package v1alpha1
