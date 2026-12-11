package config

import (
	"bytes"
	"errors"
	"regexp"
	"slices"
	"strconv"

	"go.yaml.in/yaml/v3"
)

// Forward tolerance. A running service must survive a configuration written
// for a newer version of itself: during an upgrade the file may change
// before the binary does, and a pod pinned to an older image reads what a
// newer operator renders. So the services (instance, controller) load with
// ParseTolerant: keys this version does not know are skipped, the rest is
// applied, and the skipped keys are reported (a warning in the log,
// /status). The explicit checks (-check, -check-config, the operator's own
// validation of what it renders) keep using the strict Parse, so a typo is
// still an error where a person or CI looks for it.

// ParseTolerant is Parse that survives unknown keys: when the only thing
// wrong with the YAML is keys this version does not know, the rest is
// decoded and validated as usual and the paths of the skipped keys are
// returned (nil: none). Any other error is returned as Parse returns it.
func ParseTolerant(data []byte) (*Config, []string, error) {
	cfg, err := parse(data, true)
	if err == nil {
		return cfg, nil, nil
	}
	unknown := UnknownKeys(data, err)
	if len(unknown) == 0 {
		return nil, nil, err
	}
	cfg, err = parse(data, false)
	if err != nil {
		return nil, nil, err
	}
	return cfg, unknown, nil
}

// unknownFieldRe is how the YAML decoder reports a key that the target type
// does not have (KnownFields); TestUnknownKeysDecoderMessage pins the form.
var unknownFieldRe = regexp.MustCompile(`^line (\d+): field (.+) not found in type \S+$`)

// UnknownKeys returns the paths of the unknown keys ("listen.metrics",
// "upstreams[0].weight") when err, the error of a strict decode of data,
// consists of unknown keys only; nil when err has any other cause (a wrong
// type, broken YAML, a failed validation), so a caller never skips a real
// error. The paths are in the order of the file.
func UnknownKeys(data []byte, err error) []string {
	var te *yaml.TypeError
	if !errors.As(err, &te) || len(te.Errors) == 0 {
		return nil
	}
	type key struct {
		line int
		name string
	}
	want := map[key]bool{}
	for _, e := range te.Errors {
		m := unknownFieldRe.FindStringSubmatch(e)
		if m == nil {
			return nil
		}
		line, _ := strconv.Atoi(m[1])
		want[key{line, m[2]}] = true
	}
	var doc yaml.Node
	if yaml.NewDecoder(bytes.NewReader(data)).Decode(&doc) != nil {
		return nil
	}
	var out []string
	var walk func(n *yaml.Node, path string)
	walk = func(n *yaml.Node, path string) {
		switch n.Kind {
		case yaml.DocumentNode:
			for _, c := range n.Content {
				walk(c, path)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				k := n.Content[i]
				p := k.Value
				if path != "" {
					p = path + "." + k.Value
				}
				if want[key{k.Line, k.Value}] {
					delete(want, key{k.Line, k.Value})
					out = append(out, p)
					continue // what is under an unknown key is unknown with it
				}
				walk(n.Content[i+1], p)
			}
		case yaml.SequenceNode:
			for i, c := range n.Content {
				walk(c, path+"["+strconv.Itoa(i)+"]")
			}
		}
	}
	walk(&doc, "")
	// A key the walk did not find (an alias, a merge): its bare name.
	rest := make([]string, 0, len(want))
	for k := range want {
		rest = append(rest, k.name)
	}
	slices.Sort(rest)
	return append(out, rest...)
}
