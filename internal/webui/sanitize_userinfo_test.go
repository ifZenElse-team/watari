package webui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Credentials in an address are not shown, whatever the key: the second
// line of defence behind the configuration checks (alert.paths.proxies
// refuses them).
func TestSanitizeStripsUserinfo(t *testing.T) {
	cfg := map[string]any{
		"alert": map[string]any{"paths": map[string]any{"proxies": []string{
			"http://user:hunter2@proxy:3128", "https://tok3n@proxy.example/x?y=1", "http://u:p%zz-hunter3@bad:1/z"}}},
		"notify": map[string]any{"url": "redis://:hunter4@redis:6379/0", "plain": "http://proxy:3128", "mail": "ops@example.org"},
	}
	b, _ := json.Marshal(treeJSON(i18n.EN, sanitizeConfig(i18n.EN, cfg)))
	out := string(b)
	for _, leak := range []string{"hunter2", "tok3n", "hunter3", "hunter4"} {
		if strings.Contains(out, leak) {
			t.Errorf("%s shown: %s", leak, out)
		}
	}
	for _, keep := range []string{"http://proxy:3128", "https://proxy.example/x?y=1", "redis://redis:6379/0", "http://bad:1/z", "ops@example.org"} {
		if !strings.Contains(out, keep) {
			t.Errorf("%s missing: %s", keep, out)
		}
	}
}
