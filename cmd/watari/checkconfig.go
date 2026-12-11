package main

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// checkConfig checks one proxy configuration file, for the CI of the
// manifest repository: parsing and every semantic check of config.Validate
// (unknown keys, probe targets are http(s) addresses with a host name,
// non-empty allowed_clients and connect_ports, …), all errors at once. Key
// files, the instance name, DNS and the network are not needed. Exit code:
// 0 — valid (warnings do not matter), 1 — errors.
func (c *cli) checkConfig(path string) int {
	cfg, err := config.Load(path)
	if err != nil {
		c.say(c.stderr, i18n.M("cli.check_config.invalid", "path", path))
		for _, line := range strings.Split(c.text(err), "\n") {
			_, _ = fmt.Fprintf(c.stderr, "  - %s\n", line)
		}
		return 1
	}
	for _, w := range configWarnings(cfg) {
		c.say(c.stdout, i18n.M("cli.path_warning", "path", path, "warning", w))
	}
	c.say(c.stdout, i18n.M("cli.check_config.ok", "path", path, "n", len(cfg.Upstreams), "names", upstreamNames(cfg)))
	return 0
}

// configWarnings lists what the service accepts but what is almost
// certainly a mistake in a cluster. They do not affect the exit code.
func configWarnings(cfg *config.Config) []i18n.Message {
	var w []i18n.Message
	seen := map[string]bool{}
	for _, t := range cfg.Health.Targets {
		if seen[t] {
			w = append(w, i18n.M("cli.warn.target_repeated", "target", t))
		}
		seen[t] = true
		pt, err := config.ParseTarget(t)
		if err != nil {
			continue // already a Validate error
		}
		if strings.HasPrefix(t, "http://") {
			w = append(w, i18n.M("cli.warn.target_http", "target", t))
		}
		if _, err := netip.ParseAddr(pt.Host); err == nil {
			w = append(w, i18n.M("cli.warn.target_address", "target", t))
		}
	}
	for _, u := range cfg.Upstreams {
		if u.Managed() {
			if cfg.Managed.StateDir == "" {
				w = append(w, i18n.M("cli.warn.managed_no_state_dir", "upstream", u.Name))
			}
			continue // no key file
		}
		tpl := u.ConfigFile
		if tpl == "" {
			tpl = cfg.Tunnels.ConfigFile
		}
		if !strings.Contains(tpl, config.PlaceholderInstance) {
			w = append(w, i18n.M("cli.warn.no_instance", "upstream", u.Name, "path", tpl, "placeholder", config.PlaceholderInstance))
		}
	}
	return w
}

func upstreamNames(cfg *config.Config) string {
	names := make([]string, 0, len(cfg.Upstreams))
	for _, u := range cfg.Upstreams {
		names = append(names, u.Name)
	}
	return strings.Join(names, ", ")
}
