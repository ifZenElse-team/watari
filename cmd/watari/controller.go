package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// runController is the controller mode: no tunnels and no proxy, only
// polling the instances and the service port. global is a -lang given before
// the subcommand (watari -lang ru controller …); a -lang after it wins.
func runController(args []string, global string, stdin *os.File, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "ui-password":
			return runUIPassword(args[1:], global, stdin, stdout, stderr)
		case "keygen":
			return runKeygen(args[1:], global, stdout, stderr)
		case "fingerprint":
			return runFingerprint(args[1:], global, stdout, stderr)
		}
	}
	langFlag := scanFlag(args, "lang")
	if langFlag == "" {
		langFlag = global
	}
	cfgFlag := scanFlag(args, "config")
	if cfgFlag == "" {
		cfgFlag = defaultControllerConfig
	}
	c := &cli{lang: commandLang(langFlag, cfgFlag, false), stdout: stdout, stderr: stderr}
	fs := c.flags("watari controller")
	cfgPath := fs.String("config", defaultControllerConfig, i18n.T(c.lang, "flag.controller_config"))
	check := fs.Bool("check", false, i18n.T(c.lang, "flag.controller_check"))
	notifyTest := fs.Bool("notify-test", false, i18n.T(c.lang, "flag.notify_test"))
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !c.checkLangFlag(langFlag) {
		return 2
	}
	explicit, _ := i18n.Parse(langFlag)
	if *notifyTest {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		o := controller.Options{ConfigPath: *cfgPath, Version: app.Version, Lang: commandLang(langFlag, *cfgPath, false)}
		if err := controller.NotifyTest(ctx, o, stdout); err != nil {
			c.say(stderr, i18n.M("cli.notify_test_failed", "error", err))
			return 1
		}
		return 0
	}
	if *check {
		return c.controllerCheck(*cfgPath)
	}
	// The service: no locale; -lang reaches every component through WATARI_LANG.
	useServiceLang(langFlag)
	c.lang = commandLang(langFlag, *cfgPath, true)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	// WATARI_CONFIGMAP: the ConfigMap the file is mounted from (the operator
	// sets it), watched through the API so that a change applies at once.
	o := controller.Options{ConfigPath: *cfgPath, Version: app.Version, Lang: explicit, ConfigMap: os.Getenv("WATARI_CONFIGMAP")}
	if err := runControllerWithUI(ctx, o); err != nil {
		_, _ = io.WriteString(stderr, "watari controller: "+c.text(err)+"\n")
		return 1
	}
	return 0
}

// controllerCheck is `watari controller -check`: the configuration and what
// it turns on, without the network (neither DNS nor instances are queried).
func (c *cli) controllerCheck(path string) int {
	cfg, err := controller.LoadConfig(path)
	if err != nil {
		c.say(c.stderr, i18n.M("cli.config_error", "error", err))
		return 1
	}
	out := c.stdout
	warn := func(w string) { c.say(out, i18n.M("cli.warning", "warning", w)) }
	if sc := cfg.Scaling; sc != nil {
		c.say(out, i18n.M("cli.ctl.ok_scaling", "mode", sc.Mode, "statefulset", sc.StatefulSet, "n", len(cfg.Upstreams)))
		if sc.Manage {
			c.say(out, i18n.M("cli.ctl.scaling_manage"))
		} else {
			c.say(out, i18n.M("cli.ctl.scaling_dry_run"))
		}
		lines, warns := controller.ScalingCheckLinesIn(cfg, c.lang)
		for _, l := range lines {
			_, _ = io.WriteString(out, l+"\n")
		}
		for _, w := range warns {
			warn(w)
		}
	} else {
		c.say(out, i18n.M("cli.ctl.ok", "expected", cfg.ExpectedInstances, "n", len(cfg.Upstreams)))
	}
	if a := cfg.Alert; a.Enabled {
		peers := i18n.M("cli.ctl.single_replica")
		if a.Peers.DNS != "" {
			peers = i18n.Plain(a.Peers.DNS)
		}
		c.say(out, i18n.M("cli.ctl.alert_on", "chat", a.ChatID, "hold", a.Hold.D().String(), "repeat", a.Repeat.D().String(),
			"fallback", len(a.Paths.FallbackAddresses), "proxies", len(a.Paths.Proxies), "peers", peers))
	} else {
		c.say(out, i18n.M("cli.ctl.alert_off"))
	}
	for _, l := range c.uiCheckLines(cfg.UI) {
		_, _ = io.WriteString(out, l+"\n")
	}
	lines, warns := controller.AccountsCheckLinesIn(cfg, c.lang)
	for _, l := range lines {
		_, _ = io.WriteString(out, l+"\n")
	}
	for _, w := range warns {
		warn(w)
	}
	return 0
}
