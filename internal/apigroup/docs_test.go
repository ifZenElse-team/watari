package apigroup

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Commands that change or delete Egress objects, in the documentation, the
// chart notes, the examples and the message catalogs, use the full resource
// name (Resource): the short name "egress" may name the kind of another API
// group installed in the same cluster, and a "kubectl delete egress --all -A"
// would hit those objects. Read-only commands (get, describe, wait, explain)
// may use the short name.
func TestChangingCommandsUseFullResource(t *testing.T) {
	root := filepath.Join("..", "..")
	var files []string
	for _, pattern := range []string{
		"*.md", "docs/*.md", "charts/watari/README.md", "charts/watari/templates/NOTES.txt",
		"bannin/*.md", "examples/*.yaml", "deploy/k8s/*.yaml", "internal/i18n/messages_*.go",
	} {
		m, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	if len(files) < 10 {
		t.Fatalf("too few files: %v", files)
	}
	checked := 0
	for _, f := range files {
		if strings.Contains(filepath.Base(f), "CHANGELOG") {
			continue // history
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(root, f)
		for _, c := range commandCandidates(rel, string(raw)) {
			checked++
			if bad := shortResourceCommand(c.text); bad != "" {
				t.Errorf("%s:%d: %q changes Egress objects by the short name %q; use %s", rel, c.line, c.text, bad, Resource)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no kubectl command found: the scan is broken")
	}
}

func TestShortResourceCommand(t *testing.T) {
	for cmd, want := range map[string]string{
		"kubectl -n watari delete egress watari --wait":                                           "egress",
		"kubectl delete egresses --all -A":                                                        "egresses",
		"kubectl -n <ns> annotate egress/<name> " + Key("promote") + "-":                          "egress/<name>",
		"kubectl --context x -n a patch egress e --type merge -p '{}'":                            "egress",
		"kubectl -n watari delete " + Resource + " watari --wait":                                 "",
		"kubectl -n <ns> annotate " + Resource + " egress " + Key("promote") + "=v1":              "",
		"kubectl get egress -A":                                                                   "",
		"kubectl -n watari get egress watari -o yaml && kubectl -n watari describe egress watari": "",
	} {
		if got := shortResourceCommand(cmd); got != want {
			t.Errorf("%q: got %q, want %q", cmd, got, want)
		}
	}
}

type candidate struct {
	text string
	line int
}

var inlineCode = regexp.MustCompile("`[^`]+`")

// commandCandidates returns the pieces of a file that may hold a kubectl
// command: in Markdown, every line of a fenced block (with "\" continuations
// joined) and every inline code span (which may be wrapped over lines);
// elsewhere every line, continuations joined.
func commandCandidates(name, text string) []candidate {
	lines := strings.Split(text, "\n")
	var out []candidate
	add := func(s string, line int) {
		if strings.Contains(s, "kubectl") {
			out = append(out, candidate{strings.Join(strings.Fields(s), " "), line})
		}
	}
	joinContinued := func(i int) (string, int) {
		s := lines[i]
		for strings.HasSuffix(strings.TrimRight(s, " "), "\\") && i+1 < len(lines) {
			i++
			s = strings.TrimSuffix(strings.TrimRight(s, " "), "\\") + " " + lines[i]
		}
		return s, i
	}
	if !strings.HasSuffix(name, ".md") {
		for i := 0; i < len(lines); i++ {
			start := i
			var s string
			s, i = joinContinued(i)
			add(s, start+1)
		}
		return out
	}
	fence := false
	var para []string
	paraStart := 0
	flush := func() {
		if len(para) > 0 {
			for _, span := range inlineCode.FindAllString(strings.Join(para, " "), -1) {
				add(strings.Trim(span, "`"), paraStart+1)
			}
		}
		para = nil
	}
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "```") {
			flush()
			fence = !fence
			continue
		}
		if fence {
			start := i
			var s string
			s, i = joinContinued(i)
			add(s, start+1)
			continue
		}
		if trimmed == "" {
			flush()
			continue
		}
		if len(para) == 0 {
			paraStart = i
		}
		para = append(para, trimmed)
	}
	flush()
	return out
}

// changingVerbs are the kubectl verbs that change or delete objects.
var changingVerbs = []string{"delete", "annotate", "patch", "edit", "label", "scale", "replace", "set"}

// valueFlags are the kubectl flags written as "-x value" that come before or
// right after the verb in the documented commands.
var valueFlags = []string{"-n", "--namespace", "--context", "--kubeconfig", "--as", "-l", "--selector", "-o", "--output"}

// shortResourceCommand returns the resource argument of the first changing
// kubectl command in s that names the Egress kind by its short name
// (egress, egresses, egress/<name>, a list containing them), or "".
func shortResourceCommand(s string) string {
	tokens := strings.Fields(s)
	for i := 0; i < len(tokens); i++ {
		if tokens[i] != "kubectl" {
			continue
		}
		// the verb: the first argument that is not a flag
		j := skipFlags(tokens, i+1)
		if j >= len(tokens) || !slices.Contains(changingVerbs, tokens[j]) {
			continue
		}
		k := skipFlags(tokens, j+1)
		if k >= len(tokens) {
			continue
		}
		res := strings.Trim(tokens[k], "`'\"")
		for _, part := range strings.Split(res, ",") {
			kind, _, _ := strings.Cut(part, "/")
			if kind == "egress" || kind == "egresses" {
				return res
			}
		}
	}
	return ""
}

func skipFlags(tokens []string, i int) int {
	for i < len(tokens) && strings.HasPrefix(tokens[i], "-") {
		if slices.Contains(valueFlags, tokens[i]) {
			i++
		}
		i++
	}
	return i
}
