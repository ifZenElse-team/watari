package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	iofs "io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/agent"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
	"github.com/ifZenElse-team/watari/bannin/internal/seen"
	"github.com/ifZenElse-team/watari/bannin/internal/state"
)

// `bannin client` registers the clients (controllers) of the agent without
// editing YAML by hand: one file per client in clients.d next to the main
// config. The commands only work on files; the running service picks a
// change up by its own reload (see config.Stamp).

// clientNameRe: the client name is also the file name.
var clientNameRe = config.ClientNameRe

func (c *cli) client(args []string) int {
	if len(args) == 0 {
		c.say(c.stderr, "client.usage")
		return 2
	}
	switch args[0] {
	case "add":
		return c.clientAdd(args[1:])
	case "list":
		return c.clientList(args[1:])
	case "remove":
		return c.clientRemove(args[1:])
	default:
		c.say(c.stderr, "cli.unknown_command", "cmd", fmt.Sprintf("%q", "client "+args[0]))
		c.say(c.stderr, "client.usage")
		return 2
	}
}

// clientPath is the file of a client: <config dir>/clients.d/NAME.yaml.
func clientPath(configPath, name string) string { return config.ClientPath(configPath, name) }

// includeLine is the line of the main config that makes it read clients.d.
const includeLine = "include: [" + config.DefaultInclude + "]"

func (c *cli) clientAdd(args []string) int {
	fs := c.flags("client add")
	path := c.configFlag(fs)
	name := fs.String("name", "", i18n.T(c.lang, "flag.client_name"))
	var keys, clusters, sources multiFlag
	fs.Var(&keys, "key", i18n.T(c.lang, "flag.client_key"))
	uri := fs.String("uri", "", i18n.T(c.lang, "flag.client_uri"))
	cn := fs.String("cn", "", i18n.T(c.lang, "flag.client_cn"))
	fs.Var(&clusters, "cluster", i18n.T(c.lang, "flag.client_cluster"))
	maxSlots := fs.Int("max-slots", 0, i18n.T(c.lang, "flag.client_max_slots"))
	fs.Var(&sources, "source", i18n.T(c.lang, "flag.client_source"))
	update := fs.Bool("update", false, i18n.T(c.lang, "flag.client_update"))
	// The name may also come as the argument (as in client remove).
	pos, err := parseMixed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) == 1 && (*name == "" || *name == pos[0]) {
		*name, pos = pos[0], nil
	}
	switch {
	case len(pos) != 0:
		c.say(c.stderr, "client.add.usage")
		return 2
	case !clientNameRe.MatchString(*name):
		c.say(c.stderr, "client.invalid_name", "name", fmt.Sprintf("%q", *name))
		return 2
	case len(clusters) == 0 || (len(keys) == 0 && *uri == "" && *cn == ""):
		c.say(c.stderr, "client.add.usage")
		return 2
	}
	// The whole configuration with the new file in place must be valid;
	// otherwise nothing is written.
	res, err := config.AddClient(*path, config.Client{Name: *name, URI: *uri, CN: *cn, PublicKeySHA256: keys,
		Clusters: clusters, MaxSlots: *maxSlots}, sources, config.AddOptions{Update: *update})
	if len(sources) == 0 {
		// Without -source: the addresses refused recently are the likely
		// candidates (a cluster that is not registered yet connects and is
		// closed before TLS). Said, never applied.
		cmd := []string{"-name", *name}
		if *path != defaultConfig {
			cmd = append([]string{"-config", *path}, cmd...)
		}
		for _, k := range keys {
			cmd = append(cmd, "-key", k)
		}
		if *uri != "" {
			cmd = append(cmd, "-uri", *uri)
		}
		if *cn != "" {
			cmd = append(cmd, "-cn", *cn)
		}
		for _, cl := range clusters {
			cmd = append(cmd, "-cluster", cl)
		}
		if *maxSlots > 0 {
			cmd = append(cmd, "-max-slots", strconv.Itoa(*maxSlots))
		}
		if needsSource(err) {
			// The common allowed_sources is empty, so the client needs a
			// -source of its own: what to run comes first, the reason last
			// and short.
			if !c.suggestSources(*path, *update, cmd) {
				c.say(c.stderr, "client.add.need_source", "command", "bannin client add "+strings.Join(cmd, " ")+" -source <address>")
			}
			c.say(c.stderr, "client.add.need_source_reason")
			return 1
		}
		defer c.suggestSources(*path, err == nil || *update, cmd)
	}
	if err != nil {
		c.addClientError(*path, clientPath(*path, *name), err)
		return 1
	}
	if res.Unchanged {
		// Nothing to apply: the service is not told, and logs nothing.
		c.say(c.stdout, "client.add.unchanged", "path", res.Path)
		fmt.Fprint(c.stdout, indent(res.Body))
		return 0
	}
	if res.Replaced {
		c.say(c.stdout, "client.add.updated", "path", res.Path)
	} else {
		c.say(c.stdout, "client.add.written", "path", res.Path)
	}
	fmt.Fprint(c.stdout, indent(res.Body))
	c.sayApplies(configLocal(*path))
	return 0
}

// needsSource reports whether AddClient refused only because the client
// would use the common allowed_sources and that list is empty.
func needsSource(err error) bool {
	var invalid *config.InvalidError
	var ce *config.Error
	if !errors.As(err, &invalid) || !errors.As(invalid.Err, &ce) || ce.Cause != nil || len(ce.Problems) == 0 {
		return false
	}
	for _, m := range ce.Problems {
		if m.Key != "config.allowed_sources.none" {
			return false
		}
	}
	return true
}

// addClientError reports why config.AddClient registered nothing.
func (c *cli) addClientError(configPath, file string, err error) {
	var exists *config.ClientExistsError
	var invalid *config.InvalidError
	var notIncluded *config.NotIncludedError
	switch {
	case errors.As(err, &exists):
		c.say(c.stderr, "client.add.exists", "path", exists.Path)
	case errors.As(err, &invalid):
		fmt.Fprintln(c.stderr, c.errText(invalid.Err))
		c.say(c.stderr, "client.nothing_changed")
	case errors.As(err, &notIncluded):
		c.say(c.stderr, "client.add.not_included", "config", configPath, "path", notIncluded.Path, "line", includeLine)
	default:
		c.fileError(file, err)
	}
}

// indent shows a written file in the output, without its comment lines.
func indent(b []byte) string {
	var out strings.Builder
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if strings.HasPrefix(l, "#") {
			continue
		}
		out.WriteString("  " + l + "\n")
	}
	return out.String()
}

// fileError reports a failed write or removal; a permission problem gets a
// message that says what to do.
func (c *cli) fileError(path string, err error) {
	if errors.Is(err, iofs.ErrPermission) {
		c.say(c.stderr, "client.permission", "path", path)
		return
	}
	fmt.Fprintln(c.stderr, c.errText(err))
}

// clientView is one client of the effective configuration.
type clientView struct {
	Name     string   `json:"name,omitempty"`
	URI      string   `json:"uri,omitempty"`
	CN       string   `json:"cn,omitempty"`
	Keys     []string `json:"public_key_sha256,omitempty"`
	Clusters []string `json:"clusters"`
	MaxSlots int      `json:"max_slots"`
	// Sources — the client's own allowed_sources (absent: the common list).
	Sources []string `json:"allowed_sources,omitempty"`
	// Slots — own slots in the clusters of the client by the state file;
	// null when the state cannot be read.
	Slots *int `json:"slots"`
	// File — where the client is defined; Managed — in a file of its own in
	// clients.d (`bannin client remove` can remove it).
	File    string `json:"file"`
	Managed bool   `json:"managed"`
	// LastSeen — its last request the service admitted, and the address it
	// came from (LastSource); null — not since the service keeps the list
	// (seen_since) or the list cannot be read. Added in 1.9.1.
	LastSeen   *time.Time `json:"last_seen"`
	LastSource string     `json:"last_source,omitempty"`
}

// seenThreshold: a client holding slots that has not reached the agent for
// longer is warned about by `bannin check` — a quarter of peers.lease_ttl
// (6 h by default). A watari controller asks every accounts.interval (30 s)
// and renews well within the lease, so a quarter of it without a single
// request means it does not reach the agent, and leaves three quarters of
// the lease to act before its slots expire.
func seenThreshold(cfg *config.Config) time.Duration { return cfg.Peers.LeaseTTL / 4 }

// checkSeen is the part of `bannin check` about the clients holding slots:
// a warning for each that has not reached the agent for longer than
// seenThreshold (by the list the service writes; nothing when it has none
// yet).
func (c *cli) checkSeen(cfg *config.Config, st *state.State, ok, warn func(i18n.Message)) {
	f, found, err := seen.Read(cfg.State.Dir)
	if err != nil || !found {
		return
	}
	now, limit := time.Now(), seenThreshold(cfg)
	holding, late := 0, 0
	for _, cl := range cfg.Clients {
		n := slotCount(st, cl.Clusters)
		if n == nil || *n == 0 {
			continue
		}
		holding++
		name := cmp.Or(cl.Name, cl.Identity())
		e, seenOK := f.Find(cl.Identity())
		switch {
		case seenOK && now.Sub(e.LastSeen) > limit:
			late++
			warn(i18n.M("check.client_not_seen", "client", name, "slots", *n, "at", fmtUTC(e.LastSeen),
				"source", e.Source.String(), "limit", limit.String()))
		case !seenOK && now.Sub(f.Since) > limit:
			late++
			warn(i18n.M("check.client_never_seen", "client", name, "slots", *n, "since", fmtUTC(f.Since), "limit", limit.String()))
		}
	}
	if holding > 0 && late == 0 {
		ok(i18n.M("check.clients_seen", "n", holding, "limit", limit.String()))
	}
}

// slotCount counts the own slots of the clusters by the state file; nil
// state — unknown.
func slotCount(st *state.State, clusters []string) *int {
	if st == nil {
		return nil
	}
	n := 0
	for _, k := range clusters {
		n += len(slotsOf(st, k))
	}
	return &n
}

// managedName returns the client name if file (as in Client.File) is a
// client file of clients.d: clients.d/NAME.yaml next to the main config.
func managedName(file string) (string, bool) {
	if file == "" {
		return "", false
	}
	name := strings.TrimSuffix(filepath.Base(file), ".yaml")
	if !clientNameRe.MatchString(name) || file != filepath.Join(config.ClientsDir, name+".yaml") {
		return "", false
	}
	return name, true
}

func (c *cli) clientList(args []string) int {
	fs := c.flags("client list")
	path := c.configFlag(fs)
	asJSON := fs.Bool("json", false, i18n.T(c.lang, "flag.json"))
	if fs.Parse(args) != nil {
		return 2
	}
	if fs.NArg() != 0 {
		c.say(c.stderr, "client.usage")
		return 2
	}
	cfg, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(c.stderr, c.errText(err))
		return 1
	}
	// The state is read without the live server; unreadable (another user,
	// no directory yet) — the slot numbers are simply unknown.
	st, stErr := (&state.Store{Dir: cfg.State.Dir}).Load()
	if stErr != nil {
		st = nil
	}
	// When each client last reached the service (written by it at most a
	// minute after the request); unreadable — unknown.
	sf, sfFound, sfErr := seen.Read(cfg.State.Dir)
	views := make([]clientView, 0, len(cfg.Clients))
	for _, cl := range cfg.Clients {
		v := clientView{Name: cl.Name, URI: cl.URI, CN: cl.CN, Keys: cl.PublicKeySHA256, Clusters: cl.Clusters,
			MaxSlots: cl.MaxSlots, Sources: cl.Sources, Slots: slotCount(st, cl.Clusters), File: cl.File()}
		if e, ok := sf.Find(cl.Identity()); ok && sfErr == nil {
			at := e.LastSeen.UTC()
			v.LastSeen, v.LastSource = &at, e.Source.String()
		}
		_, v.Managed = managedName(cl.File())
		if v.File == "" {
			v.File = filepath.Base(*path)
		}
		views = append(views, v)
	}
	if *asJSON {
		enc := json.NewEncoder(c.stdout)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		out := map[string]any{"config": *path, "clients": views}
		if sfFound && sfErr == nil {
			out["seen_since"] = sf.Since.UTC()
		}
		_ = enc.Encode(out)
		return 0
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, i18n.T(c.lang, "client.list.header"))
	for _, v := range views {
		name := v.Name
		if name == "" {
			name = "-"
		}
		var id []string
		if v.URI != "" {
			id = append(id, v.URI)
		}
		if v.CN != "" {
			id = append(id, "cn="+v.CN)
		}
		id = append(id, v.Keys...)
		limit, slots := "-", "?"
		if v.MaxSlots > 0 {
			limit = fmt.Sprint(v.MaxSlots)
		}
		if v.Slots != nil {
			slots = fmt.Sprint(*v.Slots)
		}
		last := "-"
		if v.LastSeen != nil {
			last = fmtUTC(*v.LastSeen) + " " + v.LastSource
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", name, strings.Join(v.Clusters, ","), slots, limit, last, v.File, strings.Join(id, ","))
	}
	_ = tw.Flush()
	if stErr != nil {
		c.say(c.stderr, "client.list.state_unreadable", "error", c.errText(stErr))
	}
	switch {
	case sfErr != nil:
		c.say(c.stderr, "client.list.seen_unreadable", "error", c.errText(sfErr))
	case sfFound:
		c.say(c.stdout, "client.list.seen_since", "since", fmtUTC(sf.Since))
	default:
		c.say(c.stdout, "client.list.seen_none")
	}
	return 0
}

// parseMixed parses flags that may come before and after positional
// arguments (bannin client remove NAME -yes) and returns the positionals.
func parseMixed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func (c *cli) clientRemove(args []string) int {
	fs := c.flags("client remove")
	flagsUsage := fs.Usage
	fs.Usage = func() { c.say(c.stderr, "client.remove.usage"); flagsUsage() }
	path := c.configFlag(fs)
	deleteSlots := fs.Bool("delete-slots", false, i18n.T(c.lang, "flag.client_delete_slots"))
	yes := fs.Bool("yes", false, i18n.T(c.lang, "flag.client_yes"))
	// The name is positional; -name is accepted too (as in client add).
	nameFlag := fs.String("name", "", i18n.T(c.lang, "flag.client_remove_name"))
	pos, err := parseMixed(fs, args)
	if err != nil {
		return 2
	}
	if *nameFlag != "" {
		if len(pos) > 1 || len(pos) == 1 && pos[0] != *nameFlag {
			c.say(c.stderr, "client.remove.usage")
			return 2
		}
		pos = []string{*nameFlag}
	}
	if len(pos) != 1 {
		c.say(c.stderr, "client.remove.usage")
		return 2
	}
	name := pos[0]
	if !clientNameRe.MatchString(name) {
		c.say(c.stderr, "client.invalid_name", "name", fmt.Sprintf("%q", name))
		return 2
	}
	if *deleteSlots && !*yes {
		c.say(c.stderr, "client.remove.needs_yes", "name", name)
		return 2
	}
	cfg, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(c.stderr, c.errText(err))
		return 1
	}
	file := clientPath(*path, name)
	rel := filepath.Join(config.ClientsDir, name+".yaml")
	if _, err := os.Stat(file); err != nil { // #nosec G703 -- the name is checked against clientNameRe, the directory comes from the config path
		// No file of its own: say where the client is, if it exists at all.
		for _, cl := range cfg.Clients {
			if cl.Name != name {
				continue
			}
			where := cl.File()
			if where == "" {
				where = *path
			} else {
				where = cfg.Abs(where)
			}
			c.say(c.stderr, "client.remove.not_managed", "name", name, "file", where)
			return 1
		}
		c.say(c.stderr, "client.remove.not_found", "name", name, "path", file)
		return 1
	}
	if !cfg.Includes(file) {
		c.say(c.stderr, "client.remove.not_included", "path", file, "config", *path)
		return 1
	}
	// The clusters of the file (normally one client).
	var clusters []string
	seen := map[string]bool{}
	for _, cl := range cfg.Clients {
		if cl.File() != rel {
			continue
		}
		for _, k := range cl.Clusters {
			if !seen[k] {
				seen[k] = true
				clusters = append(clusters, k)
			}
		}
	}
	// The configuration without the file must stay valid (the last client
	// or the only allowed_sources cannot go this way): a broken config would
	// not be applied by the service and would not start after a restart.
	if _, err := config.LoadOverlay(*path, config.Overlay{file: nil}); err != nil {
		fmt.Fprintln(c.stderr, c.errText(err))
		c.say(c.stderr, "client.remove.would_break", "path", file)
		return 1
	}
	// With -delete-slots the client goes first and its slots after the
	// service has dropped it: a controller that is still running would
	// register slots again for as long as its key gets in. Everything that
	// can fail without changing anything is done before the file is removed.
	var e *env
	reloads, running := 0, false
	if *deleteSlots {
		if e, err = setup(*path, false, c.stderr); err != nil {
			fmt.Fprintln(c.stderr, c.errText(err))
			return 1
		}
		if _, err := e.store.Load(); err != nil {
			fmt.Fprintln(c.stderr, c.errText(err))
			return 1
		}
		reloads, running = serviceReloads(cfg.Listen.Local)
	}
	if err := os.Remove(file); err != nil { // #nosec G703 -- as above: clients.d/<validated name>.yaml
		c.fileError(file, err)
		return 1
	}
	c.say(c.stdout, "client.remove.removed", "path", file)
	if *deleteSlots {
		if running {
			_ = notifyService(cfg.Listen.Local)
			c.say(c.stdout, "client.remove.waiting", "timeout", clientDropTimeout)
			if !waitServiceReload(c.ctx(context.Background()), cfg.Listen.Local, reloads) {
				c.say(c.stderr, "client.remove.not_dropped", "timeout", clientDropTimeout)
			}
		}
		// The slots as they are now, with the client gone.
		st, err := e.store.Load()
		if err != nil {
			fmt.Fprintln(c.stderr, c.errText(err))
			c.say(c.stderr, "client.remove.slots_failed", "path", file, "clusters", strings.Join(clusters, ", "))
			return 1
		}
		var slots []client.Slot
		for _, k := range clusters {
			slots = append(slots, slotsOf(st, k)...)
		}
		ctx, cancel := context.WithTimeout(c.ctx(context.Background()), 5*time.Minute)
		defer cancel()
		if code := c.deleteSlots(ctx, e, slots, true); code != 0 {
			c.say(c.stderr, "client.remove.slots_failed", "path", file, "clusters", strings.Join(clusters, ", "))
			return code
		}
		return 0
	}
	c.sayApplies(cfg.Listen.Local)
	if !*deleteSlots {
		st, err := (&state.Store{Dir: cfg.State.Dir}).Load()
		if err != nil {
			st = nil
		}
		for _, k := range clusters {
			n := slotCount(st, []string{k})
			switch {
			case n == nil:
				c.say(c.stdout, "client.remove.slots_unknown", "cluster", k)
			case *n > 0:
				c.say(c.stdout, "client.remove.slots_stay", "cluster", k, "n", *n, "ttl", cfg.Peers.LeaseTTL)
			}
		}
	}
	return 0
}

// clientDropTimeout — how long `client remove -delete-slots` waits for the
// running service to reload its config without the removed client. The
// service is told at once (notifyService); an agent older than 1.9.0-rc.4 is
// not, and it takes up to two of its polls, plus a margin.
const clientDropTimeout = 2*legacyPollInterval + 2*time.Second

// What notifyService found on the local port.
const (
	notifyAccepted = iota // the running service checks its config files now
	notifyOld             // a service answers but does not take the request (older than 1.9.0-rc.4)
	notifyNone            // nothing answers: the service is not running (or listens elsewhere)
)

// notifyService tells the running service, on its local port, that the
// config files have changed (POST /reload), so that it applies the change
// at once instead of at its next poll. Any failure is silent: the service
// polls the files by itself. Replaced in tests.
var notifyService = realNotify

func realNotify(local string) int {
	if local == "" {
		return notifyNone
	}
	hc := &http.Client{Timeout: 2 * time.Second}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+local+"/reload", nil)
	if err != nil {
		return notifyNone
	}
	resp, err := hc.Do(req)
	if err != nil {
		return notifyNone
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusAccepted {
		return notifyAccepted
	}
	return notifyOld
}

// sayApplies tells the running service about the change and says when it
// takes effect.
func (c *cli) sayApplies(local string) {
	switch notifyService(local) {
	case notifyAccepted:
		c.say(c.stdout, "client.applies_now")
	case notifyOld:
		c.say(c.stdout, "client.applies", "interval", legacyPollInterval)
	default:
		c.say(c.stdout, "client.applies_no_answer", "local", local, "interval", legacyPollInterval)
	}
}

// configLocal is the local port of the service by the config (the default
// when the config cannot be read: the change is written, the notice is
// best effort).
func configLocal(path string) string {
	if cfg, err := config.Load(path); err == nil {
		return cfg.Listen.Local
	}
	return config.Defaults().Listen.Local
}

// serviceReloads asks the running service, on its local port, how many
// config reloads it has applied (bannin_config_reloads_total{result="ok"});
// ok is false when nothing answers there — the service is not running.
// Replaced in tests.
var serviceReloads = func(local string) (n int, ok bool) {
	hc := &http.Client{Timeout: 2 * time.Second}
	resp, err := hc.Get("http://" + local + "/metrics")
	if err != nil {
		return 0, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, false
	}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if v, found := strings.CutPrefix(sc.Text(), `bannin_config_reloads_total{result="ok"} `); found {
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil {
				return 0, false
			}
			return int(f), true
		}
	}
	return 0, sc.Err() == nil // no reload applied yet: the line is absent
}

// reloadPollEvery — how often waitServiceReload asks (shortened in tests).
var reloadPollEvery = 500 * time.Millisecond

// waitServiceReload waits until the service has applied a config reload
// after the count before; false — it did not within clientDropTimeout.
func waitServiceReload(ctx context.Context, local string, before int) bool {
	ctx, cancel := context.WithTimeout(ctx, clientDropTimeout)
	defer cancel()
	t := time.NewTicker(reloadPollEvery)
	defer t.Stop()
	for {
		if n, ok := serviceReloads(local); !ok || n > before {
			// Applied — or the service stopped: nobody lets the client in.
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
	}
}

// deleteSlots deletes own slots through the agent (the path of `bannin
// delete`) and prints one line per slot; reconcile finishes removing
// retired keys after a bulk deletion.
func (c *cli) deleteSlots(ctx context.Context, e *env, slots []client.Slot, reconcile bool) int {
	code := 0
	for _, s := range slots {
		res, err := e.ag.Delete(ctx, agent.Actor{Identity: "cli", Remote: "local"}, s)
		if err != nil {
			c.say(c.stdout, "delete.error", "slot", s, "error", c.errText(err))
			code = 1
			continue
		}
		out := fmt.Sprintf("%s: %s", s, res.Result)
		if !res.Applied {
			out += " (" + res.Problem.In(c.lang) + ")"
		}
		fmt.Fprintln(c.stdout, out)
	}
	if reconcile {
		if _, err := e.ag.Reconcile(ctx, false); err != nil {
			c.say(c.stderr, "reconcile.failed", "error", c.errText(err))
			code = 1
		}
	}
	return code
}
