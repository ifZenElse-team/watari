package controller

import "testing"

// alert.paths.proxies takes no credentials in the address: the web UI and
// /api/config show the configuration and hide values by key name only.
func TestAlertProxiesNoCredentials(t *testing.T) {
	base := "discovery: {static: [\"127.0.0.1:9090\"]}\n"
	for _, p := range []string{"http://user:secret@proxy:3128", "https://user@proxy:3128", "http://:secret@proxy:3128"} {
		if _, err := ParseConfig([]byte(base + "alert: {paths: {proxies: [\"" + p + "\"]}}\n")); err == nil {
			t.Errorf("%s: accepted", p)
		}
	}
	for _, p := range []string{"http://proxy:3128", "https://proxy.example:443"} {
		if _, err := ParseConfig([]byte(base + "alert: {paths: {proxies: [\"" + p + "\"]}}\n")); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}
