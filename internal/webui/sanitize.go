package webui

import (
	"net/url"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The sanitized configuration: the whole effective controller configuration
// in field order, but secret values (password, hash, keys, tokens) are
// replaced by a "set" mark. Paths to secret files are shown — their contents
// are not. The rule goes by key name, not by a list of known fields, so that
// a new block (including a future one) with a field like api_token does not
// leak. A second rule goes by value: an address with credentials
// (scheme://user:password@host) is shown without them, whatever its key.

// treeNode is a tree node: a value (Kind=scalar), an object (map) or a list.
// A redacted value carries only redactedSet or "" (not set); it is rendered
// in the reader's language.
type treeNode struct {
	Key      string     `json:"key,omitempty"`
	Kind     string     `json:"kind"`
	Value    string     `json:"value,omitempty"`
	Redacted bool       `json:"redacted,omitempty"`
	Children []treeNode `json:"children,omitempty"`
}

// redactedSet is the Value of a redacted node whose secret is set (the empty
// Value means "not set").
const redactedSet = "set"

// secretKey reports whether the value of this key must not be shown.
func secretKey(k string) bool {
	k = strings.ToLower(k)
	if strings.HasSuffix(k, "_file") || strings.HasSuffix(k, "_path") || strings.HasSuffix(k, "_dir") {
		return false
	}
	for _, s := range []string{"password", "passwd", "secret", "token", "private", "credential", "apikey", "api_key"} {
		if strings.Contains(k, s) {
			return true
		}
	}
	return k == "key" || strings.HasSuffix(k, "_key") || k == "hash" || strings.HasSuffix(k, "_hash")
}

// sanitizeConfig is the configuration tree without secrets. Any error gives
// a tree with one explaining node in language l (the UI must not fail
// because of the configuration).
func sanitizeConfig(l i18n.Lang, cfg any) []treeNode {
	bad := []treeNode{{Kind: "scalar", Key: i18n.T(l, "ui.config.error_key"), Value: i18n.T(l, "ui.config.error")}}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return bad
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Content) == 0 {
		return bad
	}
	return toTree(doc.Content[0], false).Children
}

func toTree(n *yaml.Node, redact bool) treeNode {
	switch n.Kind {
	case yaml.MappingNode:
		t := treeNode{Kind: "map"}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i].Value
			c := toTree(n.Content[i+1], redact || secretKey(k))
			c.Key = k
			t.Children = append(t.Children, c)
		}
		return t
	case yaml.SequenceNode:
		t := treeNode{Kind: "list"}
		for _, c := range n.Content {
			t.Children = append(t.Children, toTree(c, redact))
		}
		return t
	case yaml.AliasNode:
		if n.Alias != nil {
			return toTree(n.Alias, redact)
		}
	}
	v := n.Value
	if n.Tag == "!!null" {
		v = ""
	}
	if redact {
		if v == "" {
			return treeNode{Kind: "scalar", Redacted: true}
		}
		return treeNode{Kind: "scalar", Value: redactedSet, Redacted: true}
	}
	if v == "" && n.Tag == "!!str" {
		v = `""`
	}
	return treeNode{Kind: "scalar", Value: withoutUserinfo(v)}
}

// withoutUserinfo is v without the user and password when v is a URL that
// carries them (scheme://user:password@host/...); any other value is
// returned as it is.
func withoutUserinfo(v string) string {
	if !strings.Contains(v, "@") || !strings.Contains(v, "://") {
		return v
	}
	u, err := url.Parse(strings.TrimSpace(v))
	if err != nil {
		// Not a URL by the parser, but it may still hold credentials in
		// the authority part: everything up to the last @ of it is cut.
		scheme, rest, _ := strings.Cut(v, "://")
		auth, path := rest, ""
		if i := strings.IndexAny(rest, "/?#"); i >= 0 {
			auth, path = rest[:i], rest[i:]
		}
		if i := strings.LastIndex(auth, "@"); i >= 0 {
			return scheme + "://" + auth[i+1:] + path
		}
		return v
	}
	if u.User == nil {
		return v
	}
	u.User = nil
	return u.String()
}

// treeJSON is the tree as a plain JSON object (for /api/config); redacted
// values are marked in language l.
func treeJSON(l i18n.Lang, nodes []treeNode) map[string]any {
	m := make(map[string]any, len(nodes))
	for _, n := range nodes {
		m[n.Key] = nodeJSON(l, n)
	}
	return m
}

func nodeJSON(l i18n.Lang, n treeNode) any {
	switch n.Kind {
	case "map":
		return treeJSON(l, n.Children)
	case "list":
		out := make([]any, 0, len(n.Children))
		for _, c := range n.Children {
			out = append(out, nodeJSON(l, c))
		}
		return out
	}
	if n.Redacted {
		return redactedText(l, n.Value)
	}
	return n.Value
}

// redactedText is the mark shown instead of a secret value.
func redactedText(l i18n.Lang, v string) string {
	if v == redactedSet {
		return i18n.T(l, "ui.config.redacted_set")
	}
	return i18n.T(l, "ui.config.redacted_empty")
}
