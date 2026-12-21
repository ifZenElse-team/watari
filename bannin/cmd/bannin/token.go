package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"net/netip"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
	"github.com/ifZenElse-team/watari/bannin/internal/tokens"
)

// `bannin token` issues one-time join tokens: the controller of a cluster
// presents a token to POST /v1/join and the agent registers it as a client
// by itself (the same file `bannin client add` writes). The commands only
// work on the tokens file of the state directory; the running service reads
// it when a connection or a join request needs it.

func (c *cli) token(args []string) int {
	if len(args) == 0 {
		c.say(c.stderr, "token.usage")
		return 2
	}
	switch args[0] {
	case "create":
		return c.tokenCreate(args[1:])
	case "list":
		return c.tokenList(args[1:])
	case "revoke":
		return c.tokenRevoke(args[1:])
	default:
		c.say(c.stderr, "cli.unknown_command", "cmd", fmt.Sprintf("%q", "token "+args[0]))
		c.say(c.stderr, "token.usage")
		return 2
	}
}

// parseSource accepts a CIDR or a single address (which becomes /32 or /128)
// and returns it as a canonical CIDR.
func parseSource(v string) (string, bool) {
	if p, err := netip.ParsePrefix(v); err == nil {
		return p.Masked().String(), true
	}
	if a, err := netip.ParseAddr(v); err == nil {
		return netip.PrefixFrom(a, a.BitLen()).String(), true
	}
	return "", false
}

func (c *cli) tokenCreate(args []string) int {
	fs := c.flags("token create")
	path := c.configFlag(fs)
	name := fs.String("name", "", i18n.T(c.lang, "flag.token_name"))
	var clusters, sources multiFlag
	fs.Var(&clusters, "cluster", i18n.T(c.lang, "flag.client_cluster"))
	fs.Var(&sources, "source", i18n.T(c.lang, "flag.token_source"))
	maxSlots := fs.Int("max-slots", 0, i18n.T(c.lang, "flag.client_max_slots"))
	ttl := fs.Duration("ttl", tokens.DefaultTTL, i18n.T(c.lang, "flag.token_ttl", "max", tokens.MaxTTL))
	if fs.Parse(args) != nil {
		return 2
	}
	if fs.NArg() != 0 || len(clusters) == 0 {
		c.say(c.stderr, "token.create.usage")
		return 2
	}
	if len(sources) == 0 {
		c.say(c.stderr, "token.create.source_required")
		return 2
	}
	for _, k := range clusters {
		if !validCluster(k) {
			c.say(c.stderr, "delete.invalid_cluster", "cluster", fmt.Sprintf("%q", k))
			return 2
		}
	}
	if *name == "" {
		*name = clusters[0]
	}
	if !clientNameRe.MatchString(*name) {
		c.say(c.stderr, "client.invalid_name", "name", fmt.Sprintf("%q", *name))
		return 2
	}
	cidrs := make([]string, 0, len(sources))
	for _, s := range sources {
		p, ok := parseSource(s)
		if !ok {
			c.say(c.stderr, "token.create.invalid_source", "value", fmt.Sprintf("%q", s))
			return 2
		}
		cidrs = append(cidrs, p)
	}
	if *ttl <= 0 || *ttl > tokens.MaxTTL {
		c.say(c.stderr, "token.create.invalid_ttl", "max", tokens.MaxTTL)
		return 2
	}
	if *maxSlots < 0 || *maxSlots > 250 {
		c.say(c.stderr, "token.create.invalid_max_slots")
		return 2
	}
	cfg, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(c.stderr, c.errText(err))
		return 1
	}
	if !cfg.TLS.UsesPins() {
		c.say(c.stderr, "token.create.ca_mode", "mode", cfg.TLS.Mode)
		return 1
	}
	// What the join will do must be possible now: the registration is checked
	// against the whole configuration with a stand-in key, so a taken cluster
	// or name and a config that does not read clients.d are refused up front.
	standIn := make([]byte, 32)
	_, _ = rand.Read(standIn)
	if _, err := config.AddClient(*path, config.Client{Name: *name, PublicKeySHA256: []string{client.Pin(sha256.Sum256(standIn)).String()},
		Clusters: clusters, MaxSlots: *maxSlots}, cidrs, config.AddOptions{DryRun: true}); err != nil {
		c.addClientError(*path, clientPath(*path, *name), err)
		return 1
	}
	// The service writes the client file by itself: its group needs write
	// access to clients.d (root gives it; anyone else is told what to check).
	dir, changed, err := config.ServiceWritable(*path)
	if err != nil {
		c.fileError(dir, err)
		return 1
	}
	if changed {
		c.say(c.stderr, "token.create.dir_writable", "dir", dir)
	}
	store := &tokens.Store{Dir: cfg.State.Dir}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	text, t, err := store.Create(ctx, tokens.Spec{Name: *name, Clusters: clusters, Sources: cidrs, MaxSlots: *maxSlots, TTL: *ttl})
	if err != nil {
		c.stateFileError(store.Path(), err)
		return 1
	}
	// The token alone on stdout (TOKEN=$(bannin token create …)); the rest —
	// on stderr.
	fmt.Fprintln(c.stdout, text)
	limit := "-"
	if t.MaxSlots > 0 {
		limit = fmt.Sprint(t.MaxSlots)
	}
	c.say(c.stderr, "token.create.done", "id", t.ID, "name", t.Name, "clusters", strings.Join(t.Clusters, ", "),
		"sources", strings.Join(t.Sources, ", "), "max", limit, "expires", t.ExpiresAt.Local().Format("2006-01-02 15:04 MST"), "ttl", *ttl)
	return 0
}

// tokenView is a token in `bannin token list -json` (never the secret, nor
// its hash).
type tokenView struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Clusters  []string   `json:"clusters"`
	Sources   []string   `json:"sources"`
	MaxSlots  int        `json:"max_slots"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	State     string     `json:"state"`
	UsedAt    *time.Time `json:"used_at,omitempty"`
	UsedBy    string     `json:"used_by,omitempty"`
	UsedFrom  string     `json:"used_from,omitempty"`
}

func (c *cli) tokenList(args []string) int {
	fs := c.flags("token list")
	path := c.configFlag(fs)
	asJSON := fs.Bool("json", false, i18n.T(c.lang, "flag.json"))
	if fs.Parse(args) != nil {
		return 2
	}
	if fs.NArg() != 0 {
		c.say(c.stderr, "token.usage")
		return 2
	}
	cfg, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(c.stderr, c.errText(err))
		return 1
	}
	store := &tokens.Store{Dir: cfg.State.Dir}
	list, err := store.List()
	if err != nil {
		c.stateFileError(store.Path(), err)
		return 1
	}
	now := time.Now()
	views := make([]tokenView, 0, len(list))
	for i := range list {
		t := &list[i]
		views = append(views, tokenView{ID: t.ID, Name: t.Name, Clusters: t.Clusters, Sources: t.Sources, MaxSlots: t.MaxSlots,
			CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt, State: t.State(now), UsedAt: t.UsedAt, UsedBy: t.UsedBy, UsedFrom: t.UsedFrom})
	}
	if *asJSON {
		enc := json.NewEncoder(c.stdout)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		_ = enc.Encode(map[string]any{"tokens": views})
		return 0
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, i18n.T(c.lang, "token.list.header"))
	for _, v := range views {
		used := "-"
		if v.UsedAt != nil {
			used = v.UsedBy + " " + v.UsedFrom
		}
		// The state is a machine value (active, used, expired), not translated.
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", v.ID, v.Name, strings.Join(v.Clusters, ","), strings.Join(v.Sources, ","),
			v.ExpiresAt.Local().Format("2006-01-02 15:04"), v.State, used)
	}
	_ = tw.Flush()
	return 0
}

func (c *cli) tokenRevoke(args []string) int {
	fs := c.flags("token revoke")
	path := c.configFlag(fs)
	pos, err := parseMixed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		c.say(c.stderr, "token.revoke.usage")
		return 2
	}
	// A pasted whole token is accepted too: only its id part is used. Spaces
	// and line breaks around a pasted value do not count.
	id := strings.TrimSpace(pos[0])
	if tid := tokens.IDOf(id); tid != "" {
		id = tid
	}
	cfg, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(c.stderr, c.errText(err))
		return 1
	}
	store := &tokens.Store{Dir: cfg.State.Dir}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	found, err := store.Revoke(ctx, id)
	switch {
	case err != nil:
		c.stateFileError(store.Path(), err)
		return 1
	case !found:
		c.say(c.stderr, "token.revoke.not_found", "id", fmt.Sprintf("%q", truncateArg(id)))
		return 1
	}
	c.say(c.stdout, "token.revoke.revoked", "id", id)
	return 0
}

// truncateArg keeps an echoed argument short (a pasted secret must not end
// up whole in a terminal log because of a typo).
func truncateArg(s string) string {
	if len(s) > 16 {
		return s[:16] + "…"
	}
	return s
}

// stateFileError reports a failed read or write in the state directory.
func (c *cli) stateFileError(path string, err error) {
	if errors.Is(err, iofs.ErrPermission) {
		c.say(c.stderr, "token.permission", "path", path)
		return
	}
	fmt.Fprintln(c.stderr, c.errText(err))
}
