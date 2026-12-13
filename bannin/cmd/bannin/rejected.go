package main

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
	"github.com/ifZenElse-team/watari/bannin/internal/rejected"
)

// `bannin rejected` lists the source addresses the service refused recently
// (<state dir>/rejected.json, written by the service): the way to learn the
// address a cluster connects from before it is registered. Nothing is ever
// admitted from this list by itself; a person picks the address and
// registers the client with -source.

// rejectedView is one entry of `bannin rejected -json`.
type rejectedView struct {
	rejected.Source
	// Admitted: the current config admits the address now (a client was
	// registered with it after the refusal).
	Admitted bool `json:"admitted"`
	// SourceFlag is the -source value for `bannin client add`.
	SourceFlag string `json:"source_flag"`
}

// sourceFlag is the -source value for one address: the address alone.
func sourceFlag(a netip.Addr) string { return netip.PrefixFrom(a, a.BitLen()).String() }

func (c *cli) rejected(args []string) int {
	fs := c.flags("rejected")
	path := c.configFlag(fs)
	asJSON := fs.Bool("json", false, i18n.T(c.lang, "flag.json"))
	if fs.Parse(args) != nil {
		return 2
	}
	if fs.NArg() != 0 {
		c.say(c.stderr, "rejected.usage")
		return 2
	}
	dir := config.PeekStateDir(*path)
	if dir == "" {
		c.say(c.stderr, "rejected.no_config", "path", *path)
		return 1
	}
	f, found, err := rejected.Read(dir)
	if err != nil {
		c.fileError(rejected.Path(dir), err)
		return 1
	}
	views, cfgErr := rejectedViews(*path, f.Sources)
	if *asJSON {
		out := struct {
			// UpdatedAt: when the service last wrote the list; CheckedAt:
			// now, when "admitted" was computed against the config.
			UpdatedAt   *time.Time     `json:"updated_at"`
			CheckedAt   time.Time      `json:"checked_at"`
			ConfigError string         `json:"config_error,omitempty"`
			Sources     []rejectedView `json:"sources"`
		}{Sources: views, CheckedAt: time.Now().UTC()}
		if found {
			out.UpdatedAt = &f.UpdatedAt
		}
		if cfgErr != nil {
			out.ConfigError = c.errText(cfgErr)
		}
		enc := json.NewEncoder(c.stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
		return 0
	}
	if len(views) == 0 {
		c.say(c.stdout, "rejected.none")
		return 0
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, i18n.T(c.lang, "rejected.header"))
	for _, v := range views {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", v.Address, fmtUTC(v.LastSeen), fmtUTC(v.FirstSeen), v.Connections, c.rejectedWhy(v))
	}
	_ = tw.Flush()
	if cfgErr != nil {
		c.say(c.stdout, "rejected.config_error", "path", *path, "error", c.errText(cfgErr))
	}
	// The advice is for an address a cluster is still refused from: none
	// when every listed one is admitted by now (or refused for a client's
	// own allowed_sources).
	for _, v := range views {
		if !v.Admitted && v.Reason == rejected.ReasonSource {
			c.say(c.stdout, "rejected.hint", "source", v.SourceFlag)
			break
		}
	}
	return 0
}

// rejectedViews marks the addresses the current config admits, as it is
// now (the list in the file says nothing about it); a config that cannot be
// loaded admits none known, and its error is returned.
func rejectedViews(configPath string, ss []rejected.Source) ([]rejectedView, error) {
	cfg, err := config.Load(configPath)
	out := make([]rejectedView, 0, len(ss))
	for _, s := range ss {
		v := rejectedView{Source: s, SourceFlag: sourceFlag(s.Address)}
		v.Admitted = cfg != nil && s.Reason == rejected.ReasonSource && cfg.SourceAllowed(s.Address)
		out = append(out, v)
	}
	return out, err
}

// rejectedWhy is the reason column in words.
func (c *cli) rejectedWhy(v rejectedView) string {
	var m i18n.Message
	switch {
	case v.Admitted:
		m = i18n.M("rejected.why.admitted_now")
	case v.Reason == rejected.ReasonClientSource:
		m = i18n.M("rejected.why.client_source", "client", v.Client)
	default:
		m = i18n.M("rejected.why.source")
	}
	return m.In(c.lang)
}

func fmtUTC(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") }

// suggestSources is said by `bannin client add` without -source: the
// recently refused addresses that the config does not admit, with the
// command that registers the client with one of them (update: the client
// file is written, so the command replaces it). Nothing is applied. It
// reports whether it said anything.
func (c *cli) suggestSources(configPath string, update bool, cmd []string) bool {
	dir := config.PeekStateDir(configPath)
	if dir == "" {
		return false
	}
	f, _, err := rejected.Read(dir)
	if err != nil {
		return false
	}
	var lines []string
	first := ""
	views, _ := rejectedViews(configPath, f.Sources)
	for _, v := range views {
		if v.Admitted || v.Reason != rejected.ReasonSource {
			continue
		}
		if first == "" {
			first = v.SourceFlag
		}
		lines = append(lines, i18n.T(c.lang, "client.add.rejected_line", "address", v.Address.String(),
			"last", fmtUTC(v.LastSeen), "n", v.Connections))
	}
	if first == "" {
		return false
	}
	if update && !containsArg(cmd, "-update") {
		cmd = append([]string{"-update"}, cmd...)
	}
	c.say(c.stderr, "client.add.rejected", "list", strings.Join(lines, "\n"),
		"command", "bannin client add "+strings.Join(cmd, " ")+" -source "+first)
	return true
}

func containsArg(args []string, a string) bool {
	for _, x := range args {
		if x == a || x == "-"+a {
			return true
		}
	}
	return false
}
