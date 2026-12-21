package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
	"github.com/ifZenElse-team/watari/bannin/internal/rejected"
)

// `bannin rejected` lists the source addresses the service refused recently
// (<state dir>/rejected.json, written by the service): the way to learn the
// address a cluster connects from before it is registered. Nothing is ever
// admitted from this list by itself; a person picks the address and
// registers the client with -source. Second, it lists the keys and
// certificates refused from admitted addresses (a cluster whose key is not
// registered, or changed), with the command that registers each.

// rejectedView is one entry of `bannin rejected -json`.
type rejectedView struct {
	rejected.Source
	// Admitted: the current config admits the address now (a client was
	// registered with it after the refusal).
	Admitted bool `json:"admitted"`
	// SourceFlag is the -source value for `bannin client add`.
	SourceFlag string `json:"source_flag"`
}

// rejectedNow is the clock of the age limit of the list (Current; replaced
// in tests).
var rejectedNow = time.Now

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
	// What the service holds: not the entries it drops at its next write
	// (#118).
	f = f.Current(rejectedNow())
	views, cfgErr := rejectedViews(*path, f.Sources)
	cfg, _ := config.Load(*path)
	ids := identityViews(cfg, *path, f.Identities)
	if *asJSON {
		out := struct {
			// UpdatedAt: when the service last wrote the list; CheckedAt:
			// now, when "admitted" was computed against the config.
			UpdatedAt   *time.Time     `json:"updated_at"`
			CheckedAt   time.Time      `json:"checked_at"`
			ConfigError string         `json:"config_error,omitempty"`
			Sources     []rejectedView `json:"sources"`
			// Identities: refused keys and certificates (1.9.0-rc.5).
			Identities []identityView `json:"identities"`
		}{Sources: views, Identities: ids, CheckedAt: time.Now().UTC()}
		if found {
			out.UpdatedAt = &f.UpdatedAt
		}
		if cfgErr != nil {
			out.ConfigError = c.errText(cfgErr)
		}
		enc := json.NewEncoder(c.stdout)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false) // names of refused certificates as they are: no \u003c for <
		_ = enc.Encode(out)
		return 0
	}
	if len(views) == 0 && len(ids) == 0 {
		c.say(c.stdout, "rejected.none")
		return 0
	}
	if cfgErr != nil {
		defer c.say(c.stdout, "rejected.config_error", "path", *path, "error", c.errText(cfgErr))
	}
	defer c.printIdentities(ids)
	if len(views) == 0 {
		return 0
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, i18n.T(c.lang, "rejected.header"))
	for _, v := range views {
		why := c.rejectedWhy(v)
		if v.Admitted && keyRefused(v, ids) {
			why = i18n.T(c.lang, "rejected.why.admitted_key_refused")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", v.Address, fmtUTC(v.LastSeen), fmtUTC(v.FirstSeen), v.Connections, why)
	}
	_ = tw.Flush()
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

// keyRefused reports whether an admitted address is still refused for a
// key: an identity refused from it that is unresolved (not registered by
// now, not superseded) and was refused at or after the address's last
// refusal. An identity refused before it belongs to an earlier admission of
// the address (a previous object, a client since removed): it says nothing
// about the address now (#53).
func keyRefused(v rejectedView, ids []identityView) bool {
	for _, id := range ids {
		if id.Address == v.Address && !id.Registered && !id.Superseded && !id.LastSeen.Before(v.LastSeen) {
			return true
		}
	}
	return false
}

// markSuperseded marks the refused identities whose client has had another
// key registered that was refused from the same address later (the object
// was recreated twice, or the key changed again): the older key is not
// wanted any more, and no command is offered for it.
func markSuperseded(ids []identityView) {
	for i := range ids {
		v := &ids[i]
		if v.Registered || v.Client == "" {
			continue
		}
		for _, w := range ids {
			if w.Registered && w.RegisteredAs == v.Client && w.Address == v.Address && w.LastSeen.After(v.LastSeen) {
				v.Superseded, v.Command = true, ""
				break
			}
		}
	}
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

// identityView is one refused identity of `bannin rejected -json`.
type identityView struct {
	rejected.Identity
	// Registered: the current config knows this key (or, ca, these
	// certificate names) now; RegisteredAs is that client.
	Registered   bool   `json:"registered"`
	RegisteredAs string `json:"registered_as,omitempty"`
	// Client: a client registered with this address in its own
	// allowed_sources, with another identity — perhaps the same cluster
	// with a new key (its object was recreated), perhaps anyone else who
	// can connect from that address (a pod behind the same NAT).
	Client string `json:"client,omitempty"`
	// Command registers the identity: a new client with placeholders for
	// its name and clusters, or `bannin client add -update` of Client with
	// Placeholder in place of the identity — never the refused key itself
	// as the replacement of a registered client's key (#104).
	Command string `json:"command,omitempty"`
	// Placeholder: the word in Command to replace with the key (KEY) or
	// certificate name (URI, CN) the cluster itself reports
	// (status.peers.registerCommand of the Egress), after comparing it with
	// this one. Added in 1.10.0.
	Placeholder string `json:"placeholder,omitempty"`
	// Superseded: not registered, but Client has had another key
	// registered since that was refused from this address later: this one
	// is no longer wanted (no Command). Added in 1.9.1.
	Superseded bool `json:"superseded,omitempty"`
}

// identityViews marks the identities the current config knows by now and
// builds the command that registers each of the others; cfg nil (the
// config cannot be loaded) — nothing is known, no command.
//
// The refused key or certificate came from whoever connected from an
// admitted address: nothing proves it is the cluster's. So for a client
// registered with that address the command has a placeholder for the
// identity, to be filled with what the cluster itself reports; a ready
// command there would hand the client's clusters to whoever knocked (#104).
// A client that is not registered at all gets a ready command with the
// refused key and placeholders for its name and clusters: a new client
// takes no cluster from anyone (a cluster under two clients is refused by
// the config), the person types the name and clusters anyway, and the
// hint says to compare the key with the cluster's own first.
func identityViews(cfg *config.Config, configPath string, is []rejected.Identity) []identityView {
	out := make([]identityView, 0, len(is))
	for _, id := range is {
		// The file is written by the service, but may come from an older
		// one that kept the names as they came: clean them again.
		id.PublicKeySHA256 = rejected.Printable(id.PublicKeySHA256, rejected.MaxNameLen)
		id.CN = rejected.Printable(id.CN, rejected.MaxNameLen)
		id.URIs = rejected.PrintableList(id.URIs)
		v := identityView{Identity: id}
		if cfg == nil {
			out = append(out, v)
			continue
		}
		if cl, ok := knownIdentity(cfg, id); ok {
			v.Registered, v.RegisteredAs = true, cmp.Or(cl.Name, cl.Identity())
			out = append(out, v)
			continue
		}
		var owner *config.Client
		for i, cl := range cfg.Clients {
			if len(cl.Sources) > 0 && cfg.ClientSourceAllowed(cl, id.Address) {
				owner = &cfg.Clients[i]
				break
			}
		}
		var cmd []string
		if configPath != defaultConfig {
			cmd = append(cmd, "-config", configPath)
		}
		if owner != nil && owner.Name != "" {
			v.Client = owner.Name
			cmd = append([]string{"-update"}, cmd...)
			cmd = append(cmd, "-name", owner.Name)
			args := placeholderArgs(cfg, *owner)
			v.Placeholder = args[1]
			cmd = append(cmd, args...)
			for _, k := range owner.Clusters {
				cmd = append(cmd, "-cluster", k)
			}
			if owner.MaxSlots > 0 {
				cmd = append(cmd, "-max-slots", strconv.Itoa(owner.MaxSlots))
			}
			for _, s := range owner.Sources {
				cmd = append(cmd, "-source", s)
			}
		} else {
			cmd = append(cmd, "-name", "NAME")
			args := identityArgs(cfg, id)
			if slices.Contains([]string{"KEY", "URI", "CN"}, args[1]) {
				v.Placeholder = args[1]
			}
			cmd = append(cmd, args...)
			cmd = append(cmd, "-cluster", "CLUSTER", "-source", sourceFlag(id.Address))
		}
		v.Command = "bannin client add " + strings.Join(cmd, " ")
		out = append(out, v)
	}
	markSuperseded(out)
	return out
}

// knownIdentity finds the client the current config has for the identity:
// its key (pinned, mixed) or its certificate names (ca, mixed; the chain is
// not checked here). The names say who the client is only when the
// certificate chained to the client CA: always at a refusal in ca mode (TLS
// verifies the chain before the names are looked at), in mixed mode only
// when the agent recorded it (chain_verified) — a self-signed certificate
// may carry any name, also that of a registered client.
func knownIdentity(cfg *config.Config, id rejected.Identity) (config.Client, bool) {
	if cfg.TLS.UsesPins() {
		if p, err := client.ParsePin(id.PublicKeySHA256); err == nil {
			if cl, ok := cfg.ClientByPin(p); ok {
				return cl, true
			}
		}
	}
	verified := id.Mode == config.ModeCA || id.ChainVerified
	if cfg.TLS.UsesCA() && verified && (id.CN != "" || len(id.URIs) > 0) {
		return cfg.ClientByIdentity(id.URIs, id.CN)
	}
	return config.Client{}, false
}

// placeholderArgs are the identity flags of `bannin client add -update` of
// a registered client: the kind it is registered by, with a placeholder
// for the value.
func placeholderArgs(cfg *config.Config, owner config.Client) []string {
	switch {
	case cfg.TLS.UsesPins() && (len(owner.PublicKeySHA256) > 0 || !cfg.TLS.UsesCA()):
		return []string{"-key", "KEY"}
	case owner.URI != "":
		return []string{"-uri", "URI"}
	case owner.CN != "":
		return []string{"-cn", "CN"}
	case cfg.TLS.UsesPins():
		return []string{"-key", "KEY"}
	default:
		return []string{"-uri", "URI"}
	}
}

// identityArgs are the flags of `bannin client add` for the identity: the
// key (pinned, mixed) or the certificate's URI SAN or CN (ca). A name that
// is not a plain word for the shell (spaces, quotes, ;, $, …: it came from
// the peer) is not put in the command: a placeholder instead.
func identityArgs(cfg *config.Config, id rejected.Identity) []string {
	switch {
	case cfg.TLS.UsesPins():
		if _, err := client.ParsePin(id.PublicKeySHA256); err != nil {
			return []string{"-key", "KEY"}
		}
		return []string{"-key", id.PublicKeySHA256}
	case len(id.URIs) > 0:
		return []string{"-uri", shellWord(id.URIs[0], "URI")}
	case id.CN != "":
		return []string{"-cn", shellWord(id.CN, "CN")}
	default:
		return []string{"-key", "KEY"}
	}
}

// shellWord is s when it is a plain word for the shell, otherwise
// placeholder.
func shellWord(s, placeholder string) string {
	if s == "" || len(s) > rejected.MaxNameLen {
		return placeholder
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("-._~:/@%+=,", r):
		default:
			return placeholder
		}
	}
	return s
}

// identityText is the identity column: the key fingerprint, and the
// certificate names in ca and mixed modes (cleaned: they came from the peer).
func identityText(id rejected.Identity) string {
	parts := []string{}
	if id.Mode != config.ModeCA || (id.CN == "" && len(id.URIs) == 0) {
		parts = append(parts, rejected.Printable(id.PublicKeySHA256, rejected.MaxNameLen))
	}
	if id.Mode != config.ModePinned {
		parts = append(parts, rejected.PrintableList(id.URIs)...)
		if id.CN != "" {
			parts = append(parts, "cn="+rejected.Printable(id.CN, rejected.MaxNameLen))
		}
	}
	return strings.Join(parts, " ")
}

// printIdentities is the second table of `bannin rejected`: the keys and
// certificates refused from admitted addresses, and the command for each
// that is still not registered.
func (c *cli) printIdentities(ids []identityView) {
	if len(ids) == 0 {
		return
	}
	c.say(c.stdout, "rejected.identities.title")
	tw := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, i18n.T(c.lang, "rejected.identities.header"))
	for _, v := range ids {
		var status string
		switch {
		case v.Registered:
			status = i18n.T(c.lang, "rejected.identity.registered_now", "client", v.RegisteredAs)
		case v.Superseded:
			status = i18n.T(c.lang, "rejected.identity.superseded", "client", v.Client)
		case v.Client != "":
			status = i18n.T(c.lang, "rejected.identity.other_key", "client", v.Client)
		default:
			status = i18n.T(c.lang, "rejected.identity.unknown")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", v.Address, fmtUTC(v.LastSeen), fmtUTC(v.FirstSeen), v.Connections, identityText(v.Identity), status)
	}
	_ = tw.Flush()
	for _, v := range ids {
		switch {
		case v.Registered || v.Command == "":
		case v.Client != "":
			c.say(c.stdout, "rejected.identity.hint_update", "address", v.Address.String(), "client", v.Client,
				"identity", identityText(v.Identity), "placeholder", v.Placeholder, "command", v.Command)
		default:
			c.say(c.stdout, "rejected.identity.hint_add", "address", v.Address.String(),
				"identity", identityText(v.Identity), "command", v.Command)
		}
	}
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
	f = f.Current(rejectedNow())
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
