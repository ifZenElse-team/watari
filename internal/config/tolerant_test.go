package config

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// A configuration written for a newer version: the keys this version does
// not know are skipped and named by their path, everything else is applied.
// The strict Parse (-check, -check-config, the operator) still refuses it.
func TestParseTolerantSkipsUnknownKeys(t *testing.T) {
	text := `
future_block:
  a: 1
  b: [x, y]
listen:
  http: ":8888"
  quic: ":8443"
upstreams:
  - name: vpn-1
    weight: 3
  - name: vpn-2
selection:
  policy: round_robin
`
	if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), "quic") {
		t.Fatalf("the strict parser must refuse unknown keys: %v", err)
	}
	cfg, unknown, err := ParseTolerant([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"future_block", "listen.quic", "upstreams[0].weight"}; !slices.Equal(unknown, want) {
		t.Fatalf("unknown keys: %v, want %v", unknown, want)
	}
	if cfg.Listen.HTTP != ":8888" || len(cfg.Upstreams) != 2 || cfg.Upstreams[1].Name != "vpn-2" || cfg.Selection.Policy != "round_robin" {
		t.Fatalf("the known part is not applied: %+v", cfg)
	}
	// The defaults are those of a strict parse of the same file without the
	// unknown keys.
	if cfg.Health.Interval != Default().Health.Interval {
		t.Fatalf("defaults lost: %+v", cfg.Health)
	}
}

func TestParseTolerantKnownConfigUnchanged(t *testing.T) {
	cfg, unknown, err := ParseTolerant([]byte(previousProduction))
	if err != nil || len(unknown) != 0 {
		t.Fatalf("unknown %v, err %v", unknown, err)
	}
	strict, err := Parse([]byte(previousProduction))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != strict.Listen || len(cfg.Upstreams) != len(strict.Upstreams) {
		t.Fatal("the tolerant and the strict parse differ on a known configuration")
	}
}

// Tolerance covers unknown keys only: a wrong type, a duplicate key, broken
// YAML, a second document or a failed validation stay errors, also next to
// an unknown key.
func TestParseTolerantKeepsRealErrors(t *testing.T) {
	for name, c := range map[string]struct{ text, want string }{
		"wrong type":              {"upstreams: [{name: a}]\nfuture: 1\nlisten: [1]\n", "config.Listen"},
		"wrong type only":         {"upstreams: [{name: a}]\nproxy: {max_connections: many}\n", "many"},
		"duplicate key":           {"upstreams: [{name: a}]\nfuture: 1\nlog_level: info\nlog_level: debug\n", "already defined"},
		"broken yaml":             {"upstreams: [{name: a}\nfuture: 1\n", ""},
		"second document":         {"upstreams: [{name: a}]\nfuture: 1\n---\nupstreams: []\n", ""},
		"validation":              {"upstreams: [{name: a}]\nfuture: 1\nselection: {policy: nope}\n", "nope"},
		"validation, no upstream": {"future: 1\n", "upstreams"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, unknown, err := ParseTolerant([]byte(c.text))
			if err == nil || cfg != nil || unknown != nil {
				t.Fatalf("accepted: cfg %v, unknown %v", cfg != nil, unknown)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q does not mention %q", err, c.want)
			}
		})
	}
}

// UnknownKeys recognizes the decoder's "unknown field" errors by their text;
// this pins the text, so an update of the YAML library that rewords it fails
// here and not in a cluster.
func TestUnknownKeysDecoderMessage(t *testing.T) {
	_, err := Parse([]byte("upstreams: [{name: a}]\nfuture: 1\n"))
	var te *yaml.TypeError
	if !errors.As(err, &te) || len(te.Errors) != 1 {
		t.Fatalf("not a yaml.TypeError with one entry: %v", err)
	}
	if m := unknownFieldRe.FindStringSubmatch(te.Errors[0]); m == nil || m[1] != "2" || m[2] != "future" {
		t.Fatalf("the decoder message changed: %q", te.Errors[0])
	}
	if got := UnknownKeys([]byte("a: 1\n"), errors.New("line 1: field a not found in type x")); got != nil {
		t.Fatalf("an error of another type is not an unknown key: %v", got)
	}
}
