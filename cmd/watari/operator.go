package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/kube"
	"github.com/ifZenElse-team/watari/internal/operator"
)

// runOperator is `watari operator`: the operator of Egress objects
// (docs/operator.md). Every flag can also be set with an environment
// variable (WATARI_...); this is how the chart passes them.
//
// The operator language (conditions, events, status.message, and the default
// spec.language of the configs it renders) is -lang, then WATARI_LANG (the
// chart value lang), then English; the locale is not used, as for every
// service. Flag help follows the rule of one-off output: -lang, WATARI_LANG,
// then the locale.
func runOperator(args []string, errOut io.Writer) int {
	fs := flag.NewFlagSet("watari operator", flag.ContinueOnError)
	fs.SetOutput(errOut)
	env := func(k, def string) string { return cmp.Or(os.Getenv(k), def) }
	hl := i18n.Resolve(i18n.Sources{Flag: langArg(args), Env: os.Getenv(i18n.EnvVar), Locale: os.Getenv})
	var o operator.Options
	watch := fs.String("watch-namespace", env("WATARI_WATCH_NAMESPACE", ""), i18n.T(hl, "op.flag.watch_namespace"))
	fs.StringVar(&o.OperatorNamespace, "namespace", env("POD_NAMESPACE", "default"), i18n.T(hl, "op.flag.namespace"))
	fs.StringVar(&o.Image, "image", env("WATARI_IMAGE", ""), i18n.T(hl, "op.flag.image"))
	fs.StringVar(&o.ControllerRole, "controller-role", env("WATARI_CONTROLLER_ROLE", ""), i18n.T(hl, "op.flag.controller_role"))
	fs.StringVar(&o.ControllerRoleKind, "controller-role-kind", env("WATARI_CONTROLLER_ROLE_KIND", "ClusterRole"), i18n.T(hl, "op.flag.controller_role_kind"))
	fs.StringVar(&o.NodesClusterRoleBinding, "nodes-cluster-role-binding", env("WATARI_NODES_CLUSTER_ROLE_BINDING", ""), i18n.T(hl, "op.flag.nodes_binding"))
	fs.StringVar(&o.ClusterName, "cluster-name", env("WATARI_CLUSTER_NAME", ""), i18n.T(hl, "op.flag.cluster_name"))
	fs.BoolVar(&o.AllowUnsafeSecurityContext, "allow-unsafe-security-context", envBool("WATARI_ALLOW_UNSAFE_SECURITY_CONTEXT"), i18n.T(hl, "op.flag.allow_unsafe_security_context"))
	fs.StringVar(&o.LeaseName, "lease", env("WATARI_LEASE", "watari-operator"), i18n.T(hl, "op.flag.lease"))
	fs.StringVar(&o.Listen, "listen", env("WATARI_LISTEN", ":9090"), i18n.T(hl, "op.flag.listen"))
	fs.DurationVar(&o.Resync, "resync", 15*time.Second, i18n.T(hl, "op.flag.resync"))
	server := fs.String("kube-server", "", i18n.T(hl, "op.flag.kube_server"))
	token := fs.String("kube-token-file", "", i18n.T(hl, "op.flag.kube_token_file"))
	ca := fs.String("kube-ca-file", "", i18n.T(hl, "op.flag.kube_ca_file"))
	lang := fs.String("lang", env(i18n.EnvVar, string(i18n.Default)), i18n.T(hl, "op.flag.lang"))
	level := fs.String("log-level", env("WATARI_LOG_LEVEL", "info"), i18n.T(hl, "op.flag.log_level"))
	if err := fs.Parse(args); err != nil {
		return 2
	}
	l, err := i18n.ParseStrict(*lang)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, i18n.Text(hl, err))
		return 2
	}
	o.Lang = l
	if o.Image == "" {
		_, _ = fmt.Fprintln(errOut, i18n.T(l, "op.cli.no_image"))
		return 2
	}
	o.Version = app.Version
	o.WatchNamespaces = splitNamespaces(*watch)
	if o.ControllerRole == "" {
		_, _ = fmt.Fprintln(errOut, i18n.T(l, "op.cli.controller_role_required"))
		return 2
	}
	if (o.ControllerRoleKind != "ClusterRole" && o.ControllerRoleKind != "Role") || (o.ControllerRoleKind == "Role" && len(o.WatchNamespaces) == 0) {
		_, _ = fmt.Fprintln(errOut, i18n.T(l, "op.cli.controller_role_kind", "kind", o.ControllerRoleKind))
		return 2
	}
	if !operator.ValidClusterName(o.ClusterName) {
		_, _ = fmt.Fprintln(errOut, i18n.T(l, "op.cli.cluster_name", "value", fmt.Sprintf("%q", o.ClusterName)))
		return 2
	}
	if o.Resync < 0 {
		_, _ = fmt.Fprintln(errOut, i18n.T(l, "op.cli.resync", "value", o.Resync.String()))
		return 2
	}
	var lv slog.Level
	if err := lv.UnmarshalText([]byte(*level)); err != nil {
		_, _ = fmt.Fprintln(errOut, i18n.T(l, "op.cli.log_level", "value", fmt.Sprintf("%q", *level)))
		return 2
	}
	o.Log = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lv})).With("component", "operator")
	o.Identity = operator.Identity()
	kc, err := kube.New(kube.Config{Server: *server, TokenFile: *token, CAFile: *ca, Log: o.Log})
	if err != nil {
		_, _ = fmt.Fprintln(errOut, i18n.Text(l, i18n.Wrap(err, "op.cli.kube_api")))
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	o.Log.Info("operator started", "version", app.Version, "lang", string(o.Lang), "image", o.Image, "watch_namespaces", cmp.Or(strings.Join(o.WatchNamespaces, ","), "*"), "identity", o.Identity, "cluster_name", o.ClusterName,
		"allow_unsafe_security_context", o.AllowUnsafeSecurityContext)
	if err := operator.New(kc, o).Run(ctx); err != nil {
		_, _ = fmt.Fprintln(errOut, "watari operator:", i18n.Text(l, err))
		return 1
	}
	return 0
}

// envBool reads a boolean environment variable (strconv.ParseBool); unset
// or unreadable is false, so a typo never lifts a check.
func envBool(k string) bool {
	v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(k)))
	return err == nil && v
}

// splitNamespaces parses the comma-separated list of watched namespaces
// (empty: all namespaces); spaces and duplicates are dropped.
func splitNamespaces(v string) []string {
	var out []string
	for ns := range strings.SplitSeq(v, ",") {
		if ns = strings.TrimSpace(ns); ns != "" && !slices.Contains(out, ns) {
			out = append(out, ns)
		}
	}
	return out
}

// langArg returns the value of -lang / --lang in args without parsing the
// rest (flag help must be rendered before the flags are parsed).
func langArg(args []string) string {
	for i, a := range args {
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || name != "lang" {
			continue
		}
		if hasVal {
			return val
		}
		if i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}
