// Command watari is the cluster's way out abroad: an HTTP and SOCKS5 proxy
// over several AmneziaWG tunnels inside the process.
//
// Modes:
//
//	watari [-config …] [-check] [-version]   — the proxy (instance);
//	watari -check-config -config …           — check only the configuration file (no keys, for CI);
//	watari controller [-config …] [-check]   — the controller watching all instances;
//	watari operator …                        — the Kubernetes operator.
//
// Every command and subcommand accepts -lang en|ru (also before the
// subcommand: watari -lang ru controller -check); the environment variable
// WATARI_LANG does the same. Services (the instance, the controller, the
// operator) take the language from -lang, WATARI_LANG, "language" in their
// configuration, then English. One-off commands (-check, -check-config,
// controller -check, -notify-test, keygen, fingerprint, ui-password, help)
// also consult the locale (LC_ALL, LC_MESSAGES, LANG) before falling back
// to English.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/awg"
	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Default configuration files.
const (
	defaultConfig           = "/etc/watari/config.yaml"
	defaultControllerConfig = "/etc/watari-controller/controller.yaml"
)

// getenv reads the environment (replaced in tests).
var getenv = os.Getenv

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// run dispatches a command line. A subcommand is only the first argument
// (after an optional global -lang): starting the proxy ("-config …") is
// unchanged.
func run(args []string, stdin *os.File, stdout, stderr io.Writer) int {
	global, rest := splitGlobalLang(args)
	if len(rest) > 0 && rest[0] == "operator" {
		if global != "" {
			// The operator reads its -lang default from WATARI_LANG.
			_ = os.Setenv(i18n.EnvVar, global)
		}
		return runOperator(rest[1:], stderr)
	}
	if len(rest) > 0 && rest[0] == "controller" {
		return runController(rest[1:], global, stdin, stdout, stderr)
	}
	return runInstance(args, stdout, stderr)
}

// splitGlobalLang removes a leading "-lang X" (or -lang=X, --lang …) when a
// subcommand follows it: watari -lang ru controller -check. Without a
// subcommand the arguments are returned as they are (the instance flag set
// has its own -lang).
func splitGlobalLang(args []string) (lang string, rest []string) {
	rest = args
	for len(rest) > 0 {
		a := strings.TrimLeft(rest[0], "-")
		switch {
		case !strings.HasPrefix(rest[0], "-"):
			if rest[0] == "operator" || rest[0] == "controller" {
				return lang, rest
			}
			return "", args
		case a == "lang" && len(rest) > 1:
			lang, rest = rest[1], rest[2:]
		case strings.HasPrefix(a, "lang="):
			lang, rest = strings.TrimPrefix(a, "lang="), rest[1:]
		default:
			return "", args
		}
	}
	return "", args
}

// cli is one command invocation: its language and output streams.
type cli struct {
	lang   i18n.Lang
	stdout io.Writer
	stderr io.Writer
}

// say prints a catalog message and a newline.
func (c *cli) say(w io.Writer, m i18n.Message) {
	_, _ = fmt.Fprintln(w, m.In(c.lang))
}

// text renders an error in the command language.
func (c *cli) text(err error) string { return i18n.Text(c.lang, err) }

// scanFlag finds the value of "-name v", "-name=v", "--name v" or
// "--name=v" anywhere in args (before "--"). It runs before flag parsing, so
// that the language of the flag help and of parse errors is already known.
func scanFlag(args []string, name string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return ""
		}
		if !strings.HasPrefix(a, "-") {
			continue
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

// commandLang picks the language of a command: -lang, WATARI_LANG,
// "language" in the configuration file (if the command reads one), then —
// for one-off commands only, never for services — the locale, then English.
func commandLang(flagValue, configPath string, service bool) i18n.Lang {
	src := i18n.Sources{Flag: flagValue, Env: getenv(i18n.EnvVar)}
	if configPath != "" {
		src.Config = config.PeekLanguage(configPath)
	}
	if !service {
		src.Locale = getenv
	}
	return i18n.Resolve(src)
}

// checkLangFlag validates an explicit -lang value: an unsupported language
// is a usage error (exit code 2), not something to ignore silently.
func (c *cli) checkLangFlag(v string) bool {
	if v == "" {
		return true
	}
	if _, err := i18n.ParseStrict(v); err != nil {
		_, _ = fmt.Fprintln(c.stderr, c.text(i18n.Wrap(err, "config.field", "field", "-lang")))
		return false
	}
	return true
}

// useServiceLang makes an explicit -lang the language of a service: it is
// put into WATARI_LANG, so that every component resolving the language with
// i18n.ServiceLang (also after a configuration reload) follows the flag.
func useServiceLang(v string) i18n.Lang {
	l, ok := i18n.Parse(v)
	if !ok {
		return ""
	}
	_ = os.Setenv(i18n.EnvVar, string(l))
	return l
}

// flags creates a flag set with localized help and the common -lang flag.
func (c *cli) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	fs.String("lang", "", i18n.T(c.lang, "flag.lang", "env", i18n.EnvVar))
	fs.Usage = func() {
		c.say(c.stderr, i18n.M("cli.flags_usage", "cmd", name))
		fs.VisitAll(func(f *flag.Flag) {
			kind, usage := flag.UnquoteUsage(f)
			line := "  -" + f.Name
			if kind != "" {
				line += " " + kind
			}
			_, _ = fmt.Fprintln(c.stderr, line)
			if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" {
				usage += " " + i18n.T(c.lang, "cli.flag_default", "value", f.DefValue)
			}
			_, _ = fmt.Fprintln(c.stderr, "    \t"+usage)
		})
	}
	return fs
}

// runInstance is the instance mode: the proxy, or -check, -check-config,
// -version.
func runInstance(args []string, stdout, stderr io.Writer) int {
	langFlag := scanFlag(args, "lang")
	cfgFlag := scanFlag(args, "config")
	if cfgFlag == "" {
		cfgFlag = defaultConfig
	}
	// Until the flags are parsed this is a one-off command (help, errors).
	c := &cli{lang: commandLang(langFlag, cfgFlag, false), stdout: stdout, stderr: stderr}
	fs := c.flags("watari")
	cfgPath := fs.String("config", defaultConfig, i18n.T(c.lang, "flag.config"))
	check := fs.Bool("check", false, i18n.T(c.lang, "flag.check"))
	checkConfig := fs.Bool("check-config", false, i18n.T(c.lang, "flag.check_config"))
	version := fs.Bool("version", false, i18n.T(c.lang, "flag.version"))
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if !c.checkLangFlag(langFlag) {
		return 2
	}
	if *version {
		_, _ = fmt.Fprintln(stdout, app.Version)
		return 0
	}
	if *checkConfig {
		return c.checkConfig(*cfgPath)
	}
	if *check {
		return c.check(*cfgPath)
	}

	// The service: no locale; -lang reaches every component through WATARI_LANG.
	useServiceLang(langFlag)
	c.lang = commandLang(langFlag, *cfgPath, true)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := app.Run(ctx, app.Options{ConfigPath: *cfgPath}); err != nil {
		_, _ = fmt.Fprintln(stderr, "watari:", c.text(err))
		return 1
	}
	return 0
}

// check validates the configuration and parses the key files of this
// instance. It never prints key values.
func (c *cli) check(path string) int {
	cfg, err := config.Load(path)
	if err != nil {
		c.say(c.stderr, i18n.M("cli.config_error", "error", err))
		return 1
	}
	inst, err := config.ResolveInstance(cfg.Instance, getenv, os.Hostname)
	if err != nil {
		_, _ = fmt.Fprintln(c.stderr, c.text(err))
		return 1
	}
	c.say(c.stdout, i18n.M("cli.check.ok", "instance", inst, "n", len(cfg.Upstreams)))
	line := func(name string, m i18n.Message) { _, _ = fmt.Fprintf(c.stdout, "  %-16s %s\n", name, m.In(c.lang)) }
	bad := 0
	for _, u := range cfg.Upstreams {
		if u.Managed() {
			// The controller delivers the key at run time: there is no file.
			line(u.Name, i18n.M("cli.check.managed"))
			continue
		}
		p := cfg.TunnelConfigPath(u, inst)
		data, err := os.ReadFile(p) //nolint:gosec // the path comes from the operator's configuration
		if err != nil {
			line(u.Name, i18n.M("cli.check.unreadable", "path", p, "error", err))
			bad++
			continue
		}
		k, err := awg.Parse(data)
		if err != nil {
			line(u.Name, i18n.M("cli.check.invalid", "path", p, "error", err))
			bad++
			continue
		}
		line(u.Name, i18n.M("cli.check.valid", "path", p, "key", k))
		line("", i18n.M("cli.check.server", "endpoint", c.describeEndpoint(u.Endpoint, k.Peers[0].Endpoint)))
	}
	if bad > 0 {
		return 2
	}
	return 0
}

// describeEndpoint describes the server address of an upstream (the
// override from the configuration or the one in the key file) and how the
// name resolves here, with the system resolver. A resolution failure is not
// a check error: DNS where -check runs may differ from the cluster DNS.
func (c *cli) describeEndpoint(override, fromKey string) string {
	src, ep := i18n.T(c.lang, "cli.endpoint.from_key"), fromKey
	if override != "" {
		src = i18n.T(c.lang, "cli.endpoint.from_config")
		host, port, _ := config.ParseEndpoint(override)
		if port == 0 {
			_, kp, _ := net.SplitHostPort(fromKey)
			ep = net.JoinHostPort(host, kp)
		} else {
			ep = net.JoinHostPort(host, strconv.Itoa(int(port)))
		}
	}
	host, _, err := net.SplitHostPort(ep)
	if err != nil {
		return ep + " " + src
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return ep + " " + src
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return i18n.T(c.lang, "cli.endpoint.not_resolved", "endpoint", ep, "source", src, "error", err)
	}
	addrs := make([]string, 0, len(ips))
	for _, a := range ips {
		addrs = append(addrs, a.Unmap().String())
	}
	return ep + " " + src + " → " + strings.Join(addrs, ", ")
}
