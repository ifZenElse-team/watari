// Command bannin is the slot agent on an AmneziaWG server (see README).
//
//	bannin serve     [-config F] [-read-only]
//	bannin check     [-config F]
//	bannin egress    [-config F] [-json]
//	bannin list      [-config F] [-json] [-no-live]
//	bannin reconcile [-config F] [-dry-run] [-json]
//	bannin delete    [-config F] (-all -yes | -cluster C -yes | cluster/instance…)
//	bannin client add    [-config F] -name N -key sha256:… -cluster C [-max-slots N] [-source CIDR] [-update]
//	bannin client list   [-config F] [-json]
//	bannin client remove [-config F] [-delete-slots -yes] NAME
//	bannin token create  [-config F] -cluster C -source CIDR [-name N] [-max-slots N] [-ttl D]
//	bannin token list    [-config F] [-json]
//	bannin token revoke  [-config F] ID
//	bannin rejected  [-config F] [-json]
//	bannin keygen    [-client] -cert F -key F [-name N] [-host H …] [-alg A] [-client-ca F] [-force]
//	bannin keygen    -client-ca F [-force]
//	bannin fingerprint FILE…
//	bannin version
//
// Every command also accepts -lang en|ru (or `bannin -lang ru <command>`).
// Human-readable output is rendered through internal/i18n; the service log
// is always English.
package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/agent"
	"github.com/ifZenElse-team/watari/bannin/internal/amnezia"
	"github.com/ifZenElse-team/watari/bannin/internal/api"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/host"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
	"github.com/ifZenElse-team/watari/bannin/internal/metrics"
	"github.com/ifZenElse-team/watari/bannin/internal/rejected"
	"github.com/ifZenElse-team/watari/bannin/internal/seen"
	"github.com/ifZenElse-team/watari/bannin/internal/state"
	"github.com/ifZenElse-team/watari/bannin/internal/tokens"
	"github.com/ifZenElse-team/watari/bannin/internal/version"
)

const defaultConfig = "/etc/bannin/config.yaml"

// configPollInterval is how often the service checks whether the config
// files changed (a stat and a read of a few small files): a hand edit is
// applied within it. `bannin client add/remove` also tells the running
// service at once (POST /reload on the local port).
const configPollInterval = time.Second

// legacyPollInterval is how often an agent older than 1.9.0-rc.4 checks its
// config files (it does not take POST /reload).
const legacyPollInterval = 10 * time.Second

// getenv reads the environment (replaced in tests).
var getenv = os.Getenv

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// cli is one command invocation: the language and the output streams.
type cli struct {
	lang   i18n.Lang
	stdout io.Writer
	stderr io.Writer
}

// say prints a catalog message and a newline.
func (c *cli) say(w io.Writer, key string, kv ...any) {
	fmt.Fprintln(w, i18n.Message{Key: key, Args: kv}.In(c.lang))
}

// errText renders an error in the command language.
func (c *cli) errText(err error) string { return i18n.Text(c.lang, err) }

// langFor picks the language of a command: -lang, BANNIN_LANG, the config
// file's "language", then (one-off commands only) the locale, then English.
// It runs before flag parsing so that flag help is already localized.
func langFor(cmd string, args []string) i18n.Lang {
	args = flagArgs(cmd, args)
	src := i18n.Sources{Flag: scanFlag(args, "lang"), Env: getenv(i18n.EnvVar)}
	if usesConfig(cmd) {
		path := scanFlag(args, "config")
		if path == "" {
			path = defaultConfig
		}
		src.Config = config.PeekLanguage(path)
	}
	if cmd != "serve" {
		src.Locale = getenv
	}
	return i18n.Resolve(src)
}

// flagArgs returns where the flags of a command start: after the subcommand
// for `bannin client <subcommand>` and `bannin token <subcommand>`.
func flagArgs(cmd string, args []string) []string {
	if (cmd == "client" || cmd == "token") && len(args) > 0 {
		return args[1:]
	}
	return args
}

func usesConfig(cmd string) bool {
	switch cmd {
	case "serve", "check", "egress", "list", "reconcile", "delete", "client", "token", "rejected":
		return true
	}
	return false
}

// scanFlag finds "-name v", "-name=v", "--name v" or "--name=v" in args
// before the first non-flag argument.
func scanFlag(args []string, name string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || !strings.HasPrefix(a, "-") {
			return ""
		}
		a = strings.TrimLeft(a, "-")
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			return v
		}
		if a == name && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func (c *cli) usage(w io.Writer) {
	c.say(w, "cli.usage", "config", defaultConfig)
}

func run(args []string, stdout, stderr io.Writer) int {
	// Global -lang before the command: bannin -lang ru check.
	global := ""
	for len(args) > 0 && strings.HasPrefix(args[0], "-") && strings.TrimLeft(args[0], "-") != "" &&
		(strings.TrimLeft(args[0], "-") == "lang" || strings.HasPrefix(strings.TrimLeft(args[0], "-"), "lang=")) {
		a := strings.TrimLeft(args[0], "-")
		if v, ok := strings.CutPrefix(a, "lang="); ok {
			global, args = v, args[1:]
		} else if len(args) > 1 {
			global, args = args[1], args[2:]
		} else {
			args = args[1:]
		}
	}
	cmd, rest := "", []string(nil)
	if len(args) > 0 {
		cmd, rest = args[0], args[1:]
	}
	lang := langFor(cmd, rest)
	if l, ok := i18n.Parse(global); ok && scanFlag(flagArgs(cmd, rest), "lang") == "" {
		lang = l
	}
	c := &cli{lang: lang, stdout: stdout, stderr: stderr}
	switch cmd {
	case "":
		c.usage(stderr)
		return 2
	case "version", "-version", "--version":
		fmt.Fprintf(stdout, "bannin %s (%s, %s/%s)\n", version.Version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return 0
	case "serve":
		return c.serve(rest)
	case "check":
		return c.check(rest)
	case "egress":
		return c.egress(rest)
	case "list":
		return c.list(rest)
	case "reconcile":
		return c.reconcile(rest)
	case "delete":
		return c.delete(rest)
	case "client":
		return c.client(rest)
	case "token":
		return c.token(rest)
	case "rejected":
		return c.rejected(rest)
	case "keygen":
		return c.keygen(rest)
	case "fingerprint":
		return c.fingerprint(rest)
	case "help", "-h", "--help":
		c.usage(stdout)
		return 0
	default:
		c.say(stderr, "cli.unknown_command", "cmd", fmt.Sprintf("%q", cmd))
		fmt.Fprintln(stderr)
		c.usage(stderr)
		return 2
	}
}

// flags creates a flag set with localized help and the common -lang flag.
func (c *cli) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	fs.String("lang", "", i18n.T(c.lang, "flag.lang", "env", i18n.EnvVar))
	fs.Usage = func() {
		c.say(c.stderr, "cli.flags_usage", "cmd", name)
		fs.VisitAll(func(f *flag.Flag) {
			kind, usage := flag.UnquoteUsage(f)
			line := "  -" + f.Name
			if kind != "" {
				line += " " + kind
			}
			fmt.Fprintln(c.stderr, line)
			if f.DefValue != "" && f.DefValue != "false" {
				usage += " " + i18n.T(c.lang, "cli.flag_default", "value", f.DefValue)
			}
			fmt.Fprintln(c.stderr, "    \t"+usage)
		})
	}
	return fs
}

func (c *cli) configFlag(fs *flag.FlagSet) *string {
	return fs.String("config", defaultConfig, i18n.T(c.lang, "flag.config"))
}

// ctx returns a context with the command language (for messages rendered by the agent).
func (c *cli) ctx(parent context.Context) context.Context { return i18n.WithLang(parent, c.lang) }

// logLevel is the log level; it changes on config reload.
var logLevel = new(slog.LevelVar)

func setLogLevel(level string) {
	var l slog.Level
	_ = l.UnmarshalText([]byte(level))
	logLevel.Set(l)
}

func newLogger(level string, w io.Writer) *slog.Logger {
	setLogLevel(level)
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: logLevel}))
}

// env is everything the commands need.
type env struct {
	cfg   *config.Config
	log   *slog.Logger
	m     *metrics.Metrics
	res   *host.DockerResolver
	store *state.Store
	ag    *agent.Agent
}

// newExecutor runs the host commands (replaced in tests).
var newExecutor = func(cfg *config.Config) host.Executor {
	return host.OSExecutor{Env: []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "DOCKER_CONFIG=" + cfg.State.Dir + "/docker"}}
}

func setup(path string, readOnly bool, logW io.Writer) (*env, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	e := &env{cfg: cfg, log: newLogger(cfg.LogLevel, logW), m: metrics.New()}
	e.m.SetVersion(version.Version)
	a := cfg.Amnezia
	e.res = &host.DockerResolver{
		Exec:      newExecutor(cfg),
		DockerCmd: a.Docker,
		Container: a.Container,
		Pattern:   regexp.MustCompile(a.ContainerPattern),
		Interface: a.Interface,
		AWGCmd:    a.AWG,
		ConfPath:  a.ConfigPath,
		TablePath: a.TablePath(),
	}
	e.store = &state.Store{Dir: cfg.State.Dir}
	e.ag = agent.New(agent.Options{Config: cfg, Resolver: timeoutResolver{e.res, a.ExecTimeout}, Store: e.store,
		Log: e.log, Metrics: e.m, Version: version.Version, ReadOnly: readOnly})
	return e, nil
}

// timeoutResolver applies the per-command Docker timeout (amnezia.exec_timeout).
type timeoutResolver struct {
	r *host.DockerResolver
	d time.Duration
}

func (t timeoutResolver) Resolve(ctx context.Context) (*host.Target, error) {
	tg, err := t.r.Resolve(ctx)
	if err != nil {
		return nil, err
	}
	return &host.Target{Host: timeoutHost{tg.Host, t.d}, ConfPath: tg.ConfPath, TablePath: tg.TablePath}, nil
}

func (t timeoutResolver) Invalidate() { t.r.Invalidate() }

type timeoutHost struct {
	h host.Host
	d time.Duration
}

func (t timeoutHost) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, t.d)
}
func (t timeoutHost) Check(ctx context.Context) error {
	c, cancel := t.ctx(ctx)
	defer cancel()
	return t.h.Check(c)
}
func (t timeoutHost) ReadFile(ctx context.Context, p string) ([]byte, error) {
	c, cancel := t.ctx(ctx)
	defer cancel()
	return t.h.ReadFile(c, p)
}
func (t timeoutHost) WriteFile(ctx context.Context, p string, b []byte, e string) error {
	c, cancel := t.ctx(ctx)
	defer cancel()
	return t.h.WriteFile(c, p, b, e)
}
func (t timeoutHost) Dump(ctx context.Context) ([]byte, error) {
	c, cancel := t.ctx(ctx)
	defer cancel()
	return t.h.Dump(c)
}
func (t timeoutHost) SetPeer(ctx context.Context, pub, psk string, addr netip.Addr) error {
	c, cancel := t.ctx(ctx)
	defer cancel()
	return t.h.SetPeer(c, pub, psk, addr)
}
func (t timeoutHost) RemovePeer(ctx context.Context, pub string) error {
	c, cancel := t.ctx(ctx)
	defer cancel()
	return t.h.RemovePeer(c, pub)
}
func (t timeoutHost) Describe() string { return t.h.Describe() }

func (c *cli) serve(args []string) int {
	fs := c.flags("serve")
	path := c.configFlag(fs)
	ro := fs.Bool("read-only", false, i18n.T(c.lang, "flag.read_only"))
	if fs.Parse(args) != nil {
		return 2
	}
	e, err := setup(*path, *ro, os.Stdout)
	if err != nil {
		fmt.Fprintln(c.stderr, c.errText(err))
		return 1
	}
	if err := e.store.EnsureDir(); err != nil {
		e.log.Error("state directory", "error", err.Error())
		return 1
	}
	if _, err := e.store.Load(); err != nil {
		e.log.Error("state is unreadable; not starting so as not to lose own entries", "error", err.Error())
		return 1
	}
	srv, err := api.New(e.cfg, e.ag, e.log, e.m)
	if err != nil {
		e.log.Error("certificates", "error", err.Error())
		return 1
	}
	// The recently refused source addresses, for `bannin rejected` and
	// `bannin client add` without -source: the state directory is fixed for
	// the life of the service (a change of state.dir needs a restart).
	// The refusals of the last day before this start are kept (a restart,
	// an update); the file is rewritten at once when older ones were left
	// out, so that `bannin rejected` does not list them (#118).
	rec := rejected.NewRecorder(e.cfg.State.Dir, func(err error) {
		e.log.Warn("list of rejected source addresses not written", "path", rejected.Path(e.cfg.State.Dir), "error", err.Error())
	})
	if f, ok, err := rejected.Read(e.cfg.State.Dir); err != nil {
		e.log.Warn("list of rejected source addresses not read; it starts empty", "path", rejected.Path(e.cfg.State.Dir), "error", err.Error())
	} else if ok {
		ns, ni, _ := rec.RestoreFile(f) // a failed write is logged by the recorder
		e.log.Info("list of rejected source addresses restored", "path", rejected.Path(e.cfg.State.Dir),
			"sources", ns, "identities", ni, "max_age", rejected.RestoreMaxAge.String(),
			"dropped", len(f.Sources)-ns+len(f.Identities)-ni)
	}
	srv.RecordRejected(rec)
	// When each client last reached the agent, for `bannin client list` and
	// `bannin check` (written at most once a minute per client that keeps
	// coming; kept across restarts).
	seenRec := seen.NewRecorder(e.cfg.State.Dir, func(err error) {
		e.log.Warn("list of clients last seen not written", "path", seen.Path(e.cfg.State.Dir), "error", err.Error())
	})
	if f, ok, err := seen.Read(e.cfg.State.Dir); err != nil {
		e.log.Warn("list of clients last seen not read; it starts empty", "path", seen.Path(e.cfg.State.Dir), "error", err.Error())
	} else if ok {
		seenRec.Restore(f)
	}
	srv.RecordSeen(seenRec)
	ln, err := srv.Listen()
	if err != nil {
		e.log.Error("API port", "error", err.Error())
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// Live config reload: SIGHUP (systemctl reload bannin), file polling and
	// the local POST /reload of `bannin client add/remove`.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	rl := &api.Reloader{Path: *path, Srv: srv, Agent: e.ag, Log: e.log, M: e.m,
		OnApply: func(c *config.Config) { setLogLevel(c.LogLevel) }}
	rl.Init()
	local := &http.Server{Addr: e.cfg.Listen.Local, Handler: api.LocalHandler(e.ag, e.m, rl.Notify), ReadHeaderTimeout: 5 * time.Second}
	// Join tokens: an unknown client may present one to POST /v1/join (see
	// api/join.go); the registration is applied by the same reload.
	srv.EnableJoin(api.JoinOptions{ConfigPath: *path, Tokens: &tokens.Store{Dir: e.cfg.State.Dir}, Reload: rl.Reload})
	hs := srv.HTTPServer()
	errc := make(chan error, 2)
	go func() { errc <- hs.Serve(ln) }()
	go func() { errc <- local.ListenAndServe() }()
	go e.ag.Run(ctx)
	go rl.Run(ctx, configPollInterval, hup)
	e.log.Info("bannin started", "version", version.Version, "api", e.cfg.Listen.API, "local", e.cfg.Listen.Local,
		"read_only", e.ag.ReadOnly(), "server", e.cfg.Server.Name, "tls_mode", e.cfg.TLS.Mode, "language", string(e.cfg.Lang()),
		"max_connections", srv.MaxConnections())
	if open := e.cfg.Unlimited(); len(open) > 0 {
		e.log.Warn("several clients share this server and some have no max_slots: one of them can take every slot",
			"clients", strings.Join(open, ", "), "peers_max_slots", e.cfg.Peers.MaxSlots)
	}
	if e.cfg.NoClients() {
		e.log.Warn(api.NoClientsLog)
	}
	code := 0
	select {
	case <-ctx.Done():
	case err := <-errc:
		e.log.Error("server stopped", "error", err.Error())
		code = 1
	}
	sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = hs.Shutdown(sctx)
	_ = local.Shutdown(sctx)
	_ = rec.Sync()     // the refusals of the last second (errors are logged by the recorder)
	_ = seenRec.Sync() // the requests since the last write
	e.log.Info("bannin stopped")
	return code
}

func (c *cli) check(args []string) int {
	fs := c.flags("check")
	path := c.configFlag(fs)
	if fs.Parse(args) != nil {
		return 2
	}
	failed := false
	line := func(tag string, m i18n.Message) { fmt.Fprintf(c.stdout, "%-6s%s\n", tag, m.In(c.lang)) }
	ok := func(m i18n.Message) { line("OK", m) }
	warn := func(m i18n.Message) { line("WARN", m) }
	bad := func(m i18n.Message) { failed = true; line("FAIL", m) }

	// hint follows a failed line with what to do about it.
	hint := func(m i18n.Message) { line("", m) }
	// unreadable: a file the service needs cannot be read by this process
	// (run as the service user, as the README says) — say how to fix it.
	unreadable := func(err error) {
		if p := unreadablePath(err); p != "" {
			hint(i18n.M("check.config_unreadable", "path", p, "user", serviceAccount))
		}
	}

	e, err := setup(*path, true, io.Discard)
	if err != nil {
		bad(i18n.M("check.config_failed", "path", *path, "error", c.errText(err)))
		unreadable(err)
		return 1
	}
	ok(i18n.M("check.config_ok", "path", *path))
	if files := e.cfg.Files(); len(files) > 0 {
		ok(i18n.M("check.config_included", "n", len(files), "files", strings.Join(files, ", ")))
	}
	// Run as root, the command reads everything; the service does not. The
	// files it reads must be readable by its account (root:bannin 0640).
	if geteuid() == 0 {
		if uid, gid, found := lookupService(); found {
			need := []string{*path}
			for _, f := range e.cfg.Files() {
				need = append(need, e.cfg.Abs(f))
			}
			need = append(need, e.cfg.TLS.CertFile, e.cfg.TLS.KeyFile)
			if e.cfg.TLS.UsesCA() {
				need = append(need, e.cfg.TLS.ClientCAFile)
			}
			for _, p := range need {
				if owner, mode, cannot := unreadableByService(p, uid, gid); cannot {
					bad(i18n.M("check.service_cannot_read", "path", p, "user", serviceAccount, "owner", owner, "mode", mode))
				}
			}
		}
	}
	if e.cfg.NoClients() {
		warn(i18n.M("check.no_clients"))
	}
	// Client files that nothing reads: clients.d has files, the config has
	// no include that matches them.
	if stray, _ := filepath.Glob(clientPath(*path, "*")); len(stray) > 0 && !e.cfg.Includes(stray[0]) {
		warn(i18n.M("check.config_not_included", "n", len(stray), "dir", filepath.Dir(stray[0]), "line", includeLine))
	}
	if e.cfg.ReadOnly {
		warn(i18n.M("check.read_only"))
	}
	if open := e.cfg.Unlimited(); len(open) > 0 {
		warn(i18n.M("check.clients_unlimited", "n", len(e.cfg.Clients), "clients", strings.Join(open, ", "), "max", e.cfg.Peers.MaxSlots))
	}

	// TLS
	ok(i18n.M("check.tls_mode", "mode", e.cfg.TLS.Mode))
	// A client CA installed (bannin keygen -client-ca) while the mode is
	// still pinned: the step that switches the config was missed. The
	// reverse (ca without client_ca_file) is a config error.
	if p := unusedClientCA(*path, e.cfg); p != "" {
		warn(i18n.M("check.client_ca_unused", "path", p))
	}
	if cert, _, err := api.LoadServerTLS(e.cfg.TLS); err != nil {
		bad(i18n.M("check.tls_error", "error", c.errText(err)))
		unreadable(err)
	} else {
		if e.cfg.TLS.UsesCA() {
			left := time.Until(cert.Leaf.NotAfter)
			switch {
			case left <= 0:
				bad(i18n.M("check.cert_expired", "at", cert.Leaf.NotAfter.UTC().Format(time.RFC3339)))
			case left < time.Hour:
				warn(i18n.M("check.cert_expiring", "left", left.Round(time.Minute)))
			default:
				ok(i18n.M("check.cert_ok", "until", cert.Leaf.NotAfter.UTC().Format(time.RFC3339),
					"dns", fmt.Sprint(cert.Leaf.DNSNames), "ips", fmt.Sprint(cert.Leaf.IPAddresses)))
			}
			if !hasServerAuth(cert.Leaf) {
				bad(i18n.M("check.cert_no_server_auth"))
			}
			// tls.mode says how the agent verifies its clients; how a
			// controller verifies the agent depends on this certificate.
			if selfSigned(cert.Leaf) {
				ok(i18n.M("check.cert_self_signed", "pin", client.PinOf(cert.Leaf)))
			} else {
				ok(i18n.M("check.cert_ca_issued", "issuer", cert.Leaf.Issuer.String()))
			}
		}
		// The agent key fingerprint — the controller pins it in pinned mode.
		ok(i18n.M("check.agent_key", "pin", client.PinOf(cert.Leaf)))
		if e.cfg.TLS.UsesCA() {
			ok(i18n.M("check.client_ca", "path", e.cfg.TLS.ClientCAFile))
		}
		if e.cfg.TLS.UsesPins() {
			n := 0
			for _, cl := range e.cfg.Clients {
				n += len(cl.Pins())
			}
			ok(i18n.M("check.pinned_count", "n", n))
		}
	}
	// The agent's private key matters in every TLS mode (#114: it was
	// checked in pinned and mixed modes only), and also when the pair did
	// not load.
	if st, err := os.Stat(e.cfg.TLS.KeyFile); err == nil && st.Mode().Perm()&0o007 != 0 {
		bad(i18n.M("check.key_world_readable", "path", e.cfg.TLS.KeyFile, "mode", st.Mode().Perm()))
	}

	// State
	if st, err := os.Stat(e.cfg.State.Dir); err != nil {
		warn(i18n.M("check.state_dir_missing", "path", e.cfg.State.Dir, "error", err))
	} else if st.Mode().Perm()&0o077 != 0 {
		warn(i18n.M("check.state_dir_perms", "path", e.cfg.State.Dir, "mode", st.Mode().Perm()))
	} else {
		ok(i18n.M("check.state_dir_ok", "path", e.cfg.State.Dir))
	}
	st, err := e.store.Load()
	if err != nil {
		bad(i18n.M("check.state_error", "error", c.errText(err)))
	} else {
		ok(i18n.M("check.state_ok", "slots", len(st.Slots), "retired", len(st.Retired)))
		c.checkSeen(e.cfg, st, ok, warn)
	}

	// Join tokens: while one is active, its sources may complete TLS with an
	// unknown key and call POST /v1/join.
	if list, err := (&tokens.Store{Dir: e.cfg.State.Dir}).List(); err == nil {
		now, n := time.Now(), 0
		var from []string
		for i := range list {
			if list[i].State(now) == tokens.StateActive {
				n++
				from = append(from, list[i].Sources...)
			}
		}
		if n > 0 {
			warn(i18n.M("check.join_tokens", "n", n, "sources", strings.Join(from, ", ")))
		}
	}

	// Server
	ctx, cancel := context.WithTimeout(c.ctx(context.Background()), time.Minute)
	defer cancel()
	tg, err := e.res.Resolve(ctx)
	if err != nil {
		bad(i18n.M("check.server_error", "error", c.errText(err)))
		return 1
	}
	ok(i18n.M("check.server_ok", "target", tg.Host.Describe()))
	if err := tg.Host.Check(ctx); err != nil {
		bad(i18n.M("check.container_error", "error", c.errText(err)))
		return 1
	}
	ok(i18n.M("check.container_ok"))
	raw, err := tg.Host.ReadFile(ctx, tg.ConfPath)
	if err != nil {
		bad(i18n.M("check.conf_error", "path", tg.ConfPath, "error", c.errText(err)))
		return 1
	}
	conf := amnezia.ParseConf(raw)
	info, err := conf.Info()
	if err != nil {
		bad(i18n.M("check.conf_error", "path", tg.ConfPath, "error", c.errText(err)))
		return 1
	}
	ok(i18n.M("check.conf_ok", "path", tg.ConfPath, "subnet", info.Subnet, "port", info.ListenPort,
		"peers", len(conf.Peers()), "params", len(info.Params)))
	if traw, err := tg.Host.ReadFile(ctx, tg.TablePath); errors.Is(err, host.ErrNotExist) {
		warn(i18n.M("check.table_missing", "path", tg.TablePath))
	} else if err != nil {
		bad(i18n.M("check.table_error", "path", tg.TablePath, "error", c.errText(err)))
	} else if t, err := amnezia.ParseTable(traw); err != nil {
		bad(i18n.M("check.table_error", "path", tg.TablePath, "error", c.errText(err)))
	} else {
		ok(i18n.M("check.table_ok", "path", tg.TablePath, "entries", len(t.Entries)))
	}
	if d, err := tg.Host.Dump(ctx); err != nil {
		bad(i18n.M("check.live_error", "error", c.errText(err)))
	} else if dump, err := amnezia.ParseDump(d); err != nil {
		bad(i18n.M("check.live_error", "error", c.errText(err)))
	} else {
		ok(i18n.M("check.live_ok", "peers", len(dump.Peers), "port", dump.ListenPort))
		if dump.PublicKey != info.PublicKey {
			warn(i18n.M("check.live_key_mismatch"))
		}
	}
	if _, err := os.Stat(e.cfg.State.Dir); err != nil {
		warn(i18n.M("check.dry_skipped"))
	} else if st != nil && !failed {
		rep, err := e.ag.Reconcile(ctx, true)
		if err != nil {
			bad(i18n.M("check.dry_error", "error", c.errText(err)))
		} else if len(rep.Actions) == 0 {
			ok(i18n.M("check.dry_ok"))
		} else {
			warn(i18n.M("check.dry_actions", "n", len(rep.Actions)))
		}
	}
	if failed {
		return 1
	}
	return 0
}

func hasServerAuth(c *x509.Certificate) bool {
	for _, u := range c.ExtKeyUsage {
		if u == x509.ExtKeyUsageServerAuth {
			return true
		}
	}
	return false
}

func (c *cli) list(args []string) int {
	fs := c.flags("list")
	path := c.configFlag(fs)
	asJSON := fs.Bool("json", false, i18n.T(c.lang, "flag.json"))
	noLive := fs.Bool("no-live", false, i18n.T(c.lang, "flag.no_live"))
	cluster := fs.String("cluster", "", i18n.T(c.lang, "flag.cluster"))
	if fs.Parse(args) != nil {
		return 2
	}
	if *cluster != "" && !validCluster(*cluster) {
		c.say(c.stderr, "delete.invalid_cluster", "cluster", fmt.Sprintf("%q", *cluster))
		return 2
	}
	// nil: every slot
	var filter func(client.Slot) bool
	if *cluster != "" {
		filter = func(s client.Slot) bool { return s.Cluster == *cluster }
	}
	e, err := setup(*path, true, io.Discard)
	if err != nil {
		fmt.Fprintln(c.stderr, c.errText(err))
		return 1
	}
	// JSON is for automation: machine-stable English.
	lang := c.lang
	if *asJSON {
		lang = i18n.Default
	}
	ctx, cancel := context.WithTimeout(i18n.WithLang(context.Background(), lang), time.Minute)
	defer cancel()
	var l *client.PeerList
	if *noLive {
		st, err := e.store.Load()
		if err != nil {
			fmt.Fprintln(c.stderr, c.errText(err))
			return 1
		}
		l = &client.PeerList{Server: e.cfg.Server.Name}
		for _, name := range st.SortedSlots() {
			sl := st.Slots[name]
			s, _ := client.ParseSlot(name)
			if filter != nil && !filter(s) {
				continue
			}
			l.Peers = append(l.Peers, client.Peer{Slot: s, PublicKey: sl.PublicKey, PresharedKey: sl.PresharedKey != "",
				Address: sl.Address.String() + "/32", CreatedAt: sl.CreatedAt, ConfirmedAt: sl.ConfirmedAt,
				ExpiresAt: sl.ExpiresAt(e.cfg.Peers.LeaseTTL)})
		}
	} else if l, err = e.ag.List(ctx, filter); err != nil {
		fmt.Fprintln(c.stderr, c.errText(err))
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(c.stdout)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		_ = enc.Encode(l)
		return 0
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, i18n.T(c.lang, "list.header"))
	for _, p := range l.Peers {
		hs, traffic := "-", "-"
		if p.Live != nil {
			if !p.Live.Present {
				hs = i18n.T(c.lang, "list.not_in_interface")
			} else if p.Live.LatestHandshake != nil {
				hs = i18n.T(c.lang, "list.ago", "duration", time.Since(*p.Live.LatestHandshake).Round(time.Second))
			} else {
				hs = i18n.T(c.lang, "list.never")
			}
			traffic = fmt.Sprintf("%d/%d", p.Live.ReceiveBytes, p.Live.TransmitBytes)
		}
		psk := i18n.T(c.lang, "list.no")
		if p.PresharedKey {
			psk = i18n.T(c.lang, "list.yes")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", p.Slot, p.Address, p.PublicKey, psk,
			p.ConfirmedAt.Local().Format("2006-01-02 15:04"), p.ExpiresAt.Local().Format("2006-01-02 15:04"), hs, traffic)
	}
	_ = tw.Flush()
	if l.LiveError != "" {
		c.say(c.stderr, "list.live_error", "error", l.LiveError)
	}
	return 0
}

func (c *cli) reconcile(args []string) int {
	fs := c.flags("reconcile")
	path := c.configFlag(fs)
	dry := fs.Bool("dry-run", false, i18n.T(c.lang, "flag.dry_run"))
	asJSON := fs.Bool("json", false, i18n.T(c.lang, "flag.json"))
	if fs.Parse(args) != nil {
		return 2
	}
	e, err := setup(*path, false, c.stderr)
	if err != nil {
		fmt.Fprintln(c.stderr, c.errText(err))
		return 1
	}
	ctx, cancel := context.WithTimeout(c.ctx(context.Background()), 2*time.Minute)
	defer cancel()
	rep, err := e.ag.Reconcile(ctx, *dry)
	if rep != nil {
		if *asJSON {
			// JSON is for automation: actions in machine-stable English.
			actions := make([]string, 0, len(rep.Actions))
			for _, a := range rep.Actions {
				actions = append(actions, a.String())
			}
			enc := json.NewEncoder(c.stdout)
			enc.SetIndent("", "  ")
			enc.SetEscapeHTML(false)
			_ = enc.Encode(map[string]any{"dry_run": rep.DryRun, "drift": rep.Drift, "remaining": rep.Remain, "actions": actions, "applied": rep.Applied})
		} else {
			c.printReport(rep)
		}
	}
	if err != nil {
		c.say(c.stderr, "reconcile.failed", "error", c.errText(err))
		return 1
	}
	return 0
}

func (c *cli) printReport(rep *agent.Report) {
	w := c.stdout
	if rep.DryRun {
		c.say(w, "reconcile.dry_run")
	}
	if len(rep.Drift) == 0 {
		c.say(w, "reconcile.no_drift")
	} else {
		keys := make([]string, 0, len(rep.Drift))
		for k := range rep.Drift {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		c.say(w, "reconcile.drift_header")
		for _, k := range keys {
			name := k
			if name == "" {
				name = i18n.T(c.lang, "reconcile.server_wide")
			}
			fmt.Fprintf(w, "  %s: %s\n", name, strings.Join(rep.Drift[k], ", "))
		}
	}
	if len(rep.Actions) > 0 {
		if rep.DryRun {
			c.say(w, "reconcile.would_do")
		} else {
			c.say(w, "reconcile.done")
		}
		for _, a := range rep.Actions {
			fmt.Fprintln(w, "  "+a.In(c.lang))
		}
	}
}

func (c *cli) delete(args []string) int {
	fs := c.flags("delete")
	path := c.configFlag(fs)
	all := fs.Bool("all", false, i18n.T(c.lang, "flag.all"))
	cluster := fs.String("cluster", "", i18n.T(c.lang, "flag.cluster"))
	yes := fs.Bool("yes", false, i18n.T(c.lang, "flag.yes"))
	if fs.Parse(args) != nil {
		return 2
	}
	e, err := setup(*path, false, c.stderr)
	if err != nil {
		fmt.Fprintln(c.stderr, c.errText(err))
		return 1
	}
	var slots []client.Slot
	selectors := fs.NArg()
	if *all {
		selectors++
	}
	if *cluster != "" {
		selectors++
	}
	if selectors > 1 && (*all || *cluster != "") {
		c.say(c.stderr, "delete.one_selector")
		return 2
	}
	if *cluster != "" && !validCluster(*cluster) {
		c.say(c.stderr, "delete.invalid_cluster", "cluster", fmt.Sprintf("%q", *cluster))
		return 2
	}
	if *all || *cluster != "" {
		// -all: every own slot; -cluster: the slots of one cluster (a
		// cluster that is gone and will not delete them itself).
		st, err := e.store.Load()
		if err != nil {
			fmt.Fprintln(c.stderr, c.errText(err))
			return 1
		}
		slots = slotsOf(st, *cluster)
		switch {
		case *all && !*yes:
			c.say(c.stderr, "delete.all_needs_yes")
			return 2
		case *cluster != "" && len(slots) == 0:
			c.say(c.stdout, "delete.cluster_empty", "cluster", *cluster)
			return 0
		case *cluster != "" && !*yes:
			c.say(c.stderr, "delete.cluster_needs_yes", "cluster", *cluster, "n", len(slots))
			return 2
		}
	} else {
		if fs.NArg() == 0 {
			c.say(c.stderr, "delete.need_slots")
			return 2
		}
		for _, a := range fs.Args() {
			s, err := client.ParseSlot(a)
			if err != nil {
				c.say(c.stderr, "delete.invalid_slot", "slot", fmt.Sprintf("%q", a))
				return 2
			}
			slots = append(slots, s)
		}
	}
	ctx, cancel := context.WithTimeout(c.ctx(context.Background()), 5*time.Minute)
	defer cancel()
	// a bulk deletion also finishes removing retired keys, if anything is left
	return c.deleteSlots(ctx, e, slots, *all || *cluster != "")
}

// validCluster reports whether v is a cluster name ([a-z0-9-]{1,40}).
func validCluster(v string) bool {
	_, err := client.MakeSlot(v, "x")
	return err == nil
}

// slotsOf returns the own slots in name order: all of them, or those of one
// cluster.
func slotsOf(st *state.State, cluster string) []client.Slot {
	var out []client.Slot
	for _, n := range st.SortedSlots() {
		if s, err := client.ParseSlot(n); err == nil && (cluster == "" || s.Cluster == cluster) {
			out = append(out, s)
		}
	}
	return out
}

func (c *cli) keygen(args []string) int {
	fs := c.flags("keygen")
	certFile := fs.String("cert", "", i18n.T(c.lang, "flag.cert"))
	keyFile := fs.String("key", "", i18n.T(c.lang, "flag.key"))
	forClient := fs.Bool("client", false, i18n.T(c.lang, "flag.client"))
	name := fs.String("name", "", i18n.T(c.lang, "flag.name"))
	alg := fs.String("alg", client.AlgEd25519, i18n.T(c.lang, "flag.alg"))
	force := fs.Bool("force", false, i18n.T(c.lang, "flag.force"))
	var hosts multiFlag
	fs.Var(&hosts, "host", i18n.T(c.lang, "flag.host"))
	clientCA := fs.String("client-ca", "", i18n.T(c.lang, "flag.client_ca"))
	if fs.Parse(args) != nil {
		return 2
	}
	if *clientCA != "" && *certFile == "" && *keyFile == "" && fs.NArg() == 0 && !*forClient {
		// Only the client CA (installed later, or a new CA).
		return c.installClientCA(*clientCA, defaultTLSDir, *force)
	}
	if *certFile == "" || *keyFile == "" || fs.NArg() != 0 || (*clientCA != "" && *forClient) {
		c.say(c.stderr, "keygen.need_files")
		return 2
	}
	if *clientCA != "" {
		// The CA first: a file that is not a CA certificate stops the
		// command before a key pair is written.
		if code := c.installClientCA(*clientCA, filepath.Dir(*certFile), *force); code != 0 {
			return code
		}
	}
	o := client.KeygenOptions{Name: *name, Algorithm: *alg, Usage: client.UsageServer, Hosts: hosts}
	if *forClient {
		o.Usage = client.UsageClient
		if o.Name == "" {
			o.Name = "watari-controller"
		}
	} else if o.Name == "" {
		h, _ := os.Hostname()
		o.Name = strings.Split(h, ".")[0]
	}
	pin, err := client.WriteKeyPair(*certFile, *keyFile, o, *force)
	if err != nil {
		c.say(c.stderr, "keygen.failed", "error", c.errText(err))
		return 1
	}
	// The explanation (stderr) comes first and the fingerprint (stdout, the
	// only thing there, for PIN=$(bannin keygen …)) last: in a terminal the
	// fingerprint is the last line before the next command.
	code := c.keygenOwner(*keyFile, *certFile, *forClient)
	settleStderr(c.stdout, c.stderr)
	fmt.Fprintln(c.stdout, pin.String())
	return code
}

// stderrSettle is how long settleStderr waits; pause waits (replaced in
// tests).
var (
	stderrSettle = 100 * time.Millisecond
	pause        = time.Sleep
)

// settleStderr makes what was written to stderr come out before what is
// written to stdout next, also when the two are separate pipes read by
// another process: over ssh without a terminal sshd reads them separately
// and forwards whichever it finds first, so `ssh host bannin keygen … 2>&1`
// could print the fingerprint before the explanation. The writes are
// unbuffered; when stderr is a pipe or a socket of its own (not the file
// stdout is, not a terminal), a short pause lets the reader take it first.
// Nothing waits when they are one file (2>&1 on the server) or stderr is a
// terminal.
func settleStderr(stdout, stderr io.Writer) {
	so, ok1 := stdout.(*os.File)
	se, ok2 := stderr.(*os.File)
	if !ok1 || !ok2 {
		return
	}
	es, err := se.Stat()
	if err != nil || es.Mode()&os.ModeCharDevice != 0 || es.Mode().IsRegular() {
		return
	}
	if os2, err := so.Stat(); err == nil && os.SameFile(os2, es) {
		return
	}
	pause(stderrSettle)
}

// keygenOwner gives the agent pair made by root on an installed server to
// the service (root:bannin, the key 0640) and says where the files are.
// Anything else (a client pair, no service account, not root) keeps the
// owner of the caller and the key 0600.
func (c *cli) keygenOwner(keyFile, certFile string, forClient bool) int {
	if !forClient && geteuid() == 0 {
		if _, gid, found := lookupService(); found {
			for _, f := range []string{keyFile, certFile} {
				if err := chown(f, 0, gid); err != nil {
					c.say(c.stderr, "keygen.failed", "error", c.errText(err))
					return 1
				}
			}
			if err := os.Chmod(keyFile, 0o640); err != nil { // #nosec G302 -- root:bannin 0640: the service account reads its key
				c.say(c.stderr, "keygen.failed", "error", c.errText(err))
				return 1
			}
			c.say(c.stderr, "keygen.done_service", "key", keyFile, "cert", certFile, "group", serviceAccount)
			return 0
		}
	}
	c.say(c.stderr, "keygen.done", "key", keyFile, "cert", certFile)
	return 0
}

func (c *cli) fingerprint(args []string) int {
	files := args
	// accept -lang here too (fingerprint has no other flags)
	for len(files) > 0 && strings.HasPrefix(files[0], "-") {
		a := strings.TrimLeft(files[0], "-")
		switch {
		case a == "lang" && len(files) > 1:
			files = files[2:]
		case strings.HasPrefix(a, "lang="):
			files = files[1:]
		case files[0] == "--":
			files = files[1:]
			goto done
		default:
			goto done
		}
	}
done:
	if len(files) == 0 {
		c.say(c.stderr, "fingerprint.usage")
		return 2
	}
	code := 0
	for _, f := range files {
		pin, err := client.FingerprintFile(f)
		if err != nil {
			fmt.Fprintln(c.stderr, c.errText(err))
			code = 1
			continue
		}
		if len(files) == 1 {
			fmt.Fprintln(c.stdout, pin.String())
		} else {
			fmt.Fprintf(c.stdout, "%s  %s\n", pin.String(), f)
		}
	}
	return code
}

// multiFlag is a repeatable flag.
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }
