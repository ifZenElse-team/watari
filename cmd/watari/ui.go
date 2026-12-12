package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/webui"
	"github.com/ifZenElse-team/watari/internal/webui/uiconfig"
)

// minUIPassword: a shorter password is not accepted. The interface is
// reachable over the network (if only behind a VPN), and the login is a
// single password without a user name.
const minUIPassword = 12

// oneOffLang is the language of a one-off subcommand without a
// configuration file: -lang (after the subcommand, else before it),
// WATARI_LANG, the locale, English.
func oneOffLang(args []string, global string) (string, i18n.Lang) {
	v := scanFlag(args, "lang")
	if v == "" {
		v = global
	}
	return v, commandLang(v, "", false)
}

// runUIPassword is `watari controller ui-password`: the password from
// standard input (from a terminal: without echo and twice), the output is a
// bcrypt hash for ui.password_hash or the password_file. The password is
// never printed.
func runUIPassword(args []string, global string, stdin *os.File, out, errOut io.Writer) int {
	langFlag, lang := oneOffLang(args, global)
	c := &cli{lang: lang, stdout: out, stderr: errOut}
	fs := c.flags("watari controller ui-password")
	cost := fs.Int("cost", uiconfig.DefaultCost, i18n.T(c.lang, "flag.cost", "min", uiconfig.MinCost, "max", uiconfig.MaxCost))
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !c.checkLangFlag(langFlag) {
		return 2
	}
	if *cost < uiconfig.MinCost || *cost > uiconfig.MaxCost {
		c.say(errOut, i18n.M("cli.ui.cost_range", "min", uiconfig.MinCost, "max", uiconfig.MaxCost))
		return 2
	}
	pw, err := c.readUIPassword(stdin)
	if err != nil {
		c.say(errOut, i18n.M("cli.ui.password_error", "error", err))
		return 1
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), *cost)
	if err != nil {
		c.say(errOut, i18n.M("cli.ui.hash_error", "error", err))
		return 1
	}
	_, _ = fmt.Fprintln(out, string(h))
	return 0
}

func (c *cli) readUIPassword(stdin *os.File) (string, error) {
	var pw string
	fd := int(stdin.Fd()) //nolint:gosec // the standard input descriptor
	if term.IsTerminal(fd) {
		_, _ = fmt.Fprint(c.stderr, i18n.T(c.lang, "cli.ui.prompt")+" ")
		a, err := term.ReadPassword(fd)
		_, _ = fmt.Fprintln(c.stderr)
		if err != nil {
			return "", err
		}
		_, _ = fmt.Fprint(c.stderr, i18n.T(c.lang, "cli.ui.prompt_again")+" ")
		b, err := term.ReadPassword(fd)
		_, _ = fmt.Fprintln(c.stderr)
		if err != nil {
			return "", err
		}
		if string(a) != string(b) {
			return "", i18n.Errorf("cli.ui.mismatch")
		}
		pw = string(a)
	} else {
		line, err := bufio.NewReader(io.LimitReader(stdin, 4096)).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		pw = strings.TrimRight(line, "\r\n")
	}
	switch {
	case strings.TrimSpace(pw) == "":
		return "", i18n.Errorf("cli.ui.empty")
	case utf8.RuneCountInString(pw) < minUIPassword:
		return "", i18n.Errorf("cli.ui.too_short", "n", minUIPassword)
	case len(pw) > 72:
		return "", i18n.Errorf("cli.ui.too_long")
	}
	return pw, nil
}

// uiCheckLines are the `watari controller -check` lines about the ui block:
// whether it is on, where the password comes from, warnings. Files are
// checked if they are present here; if not (CI), that is not an error.
func (c *cli) uiCheckLines(cfg *uiconfig.Config) []string {
	if cfg == nil || !cfg.Enabled {
		return []string{i18n.T(c.lang, "cli.ui.off")}
	}
	warn := func(m i18n.Message) string { return "  " + i18n.T(c.lang, "cli.warning", "warning", m) }
	l := []string{i18n.T(c.lang, "cli.ui.on", "listen", cfg.Listen, "source", cfg.PasswordSource(),
		"ttl", cfg.SessionTTL.D().String(), "idle", cfg.IdleTimeout.D().String(), "max", cfg.MaxConnections)}
	for _, f := range []struct{ name, path string }{{"password_file", cfg.PasswordFile}, {"session_secret_file", cfg.SessionSecretFile}} {
		if f.path == "" {
			continue
		}
		data, err := os.ReadFile(f.path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			l = append(l, "  "+i18n.T(c.lang, "cli.ui.file_missing", "name", f.name, "path", f.path))
		case err != nil:
			l = append(l, warn(i18n.M("cli.ui.file_unreadable", "name", f.name, "error", err)))
		case strings.TrimSpace(string(data)) == "":
			l = append(l, warn(i18n.M("cli.ui.file_empty", "name", f.name)))
		case f.name == "password_file":
			first, _, _ := strings.Cut(string(data), "\n")
			if uiconfig.IsHash(strings.TrimRight(first, "\r")) {
				l = append(l, "  "+i18n.T(c.lang, "cli.ui.password_hash"))
			} else {
				l = append(l, "  "+i18n.T(c.lang, "cli.ui.password_plain"))
			}
		case len(strings.TrimRight(string(data), "\r\n")) < uiconfig.MinSessionSecret:
			l = append(l, warn(i18n.M("cli.ui.secret_short", "n", uiconfig.MinSessionSecret)))
		}
	}
	for _, w := range cfg.WarningMessages() {
		l = append(l, warn(w))
	}
	return l
}

// runControllerWithUI is controller.Run plus the web UI (the ui block): the
// UI port is opened and closed on the fly by the configuration; without the
// block the UI listens on nothing.
func runControllerWithUI(ctx context.Context, o controller.Options) error {
	c, err := controller.New(o)
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return err
	}
	ui := webui.New(c, webui.Options{Log: c.UILogger()})
	ui.Start()
	<-ctx.Done()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ui.Shutdown(sctx)
	c.Shutdown(sctx)
	return nil
}
