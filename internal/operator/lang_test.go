package operator

import (
	"slices"
	"strings"
	"testing"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The language of the rendered configs: spec.language, otherwise the operator
// language. spec.notifications.language goes to notify.telegram.language and
// alert.language only when set (empty: they follow the config language).
func TestRenderLanguage(t *testing.T) {
	cases := []struct {
		name, opLang, spec, notify string
		wantLang, wantNotify       string
	}{
		{"defaults", "", "", "", "en", ""},
		{"operator ru", "ru", "", "", "ru", ""},
		{"spec wins", "ru", "en", "", "en", ""},
		{"notifications", "en", "", "ru", "en", "ru"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			eg := sampleEgress()
			eg.Spec.Language = c.spec
			eg.Spec.Notifications.Language = c.notify
			eg.Spec.Notifications.Telegram = &v1.TelegramSpec{TokenSecretRef: v1.SecretKeyRef{Name: "tg", Key: "token"}, ChatID: "-100123"}
			v1.Default(&eg.Spec)
			in := sampleInput(eg)
			in.lang = i18n.Lang(c.opLang)
			text, err := copiesConfig(in)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Parse([]byte(text))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Language != c.wantLang || cfg.Notify.Telegram.Language != c.wantNotify {
				t.Errorf("instance config: language %q, telegram %q; want %q, %q", cfg.Language, cfg.Notify.Telegram.Language, c.wantLang, c.wantNotify)
			}
			if c.wantNotify == "" && strings.Contains(text, "    language:") {
				t.Errorf("notify.telegram.language rendered although empty:\n%s", text)
			}
			text, err = controllerConfig(in)
			if err != nil {
				t.Fatal(err)
			}
			ccfg, err := controller.ParseConfig([]byte(text))
			if err != nil {
				t.Fatal(err)
			}
			if ccfg.Language != c.wantLang || ccfg.Alert.Language != c.wantNotify {
				t.Errorf("controller config: language %q, alert %+v; want %q, %q", ccfg.Language, ccfg.Alert, c.wantLang, c.wantNotify)
			}
		})
	}
}

func TestValidateSpecLanguage(t *testing.T) {
	eg := sampleEgress()
	eg.Spec.Language = "de"
	eg.Spec.Notifications.Language = "fr"
	err := validateSpec(&eg.Spec)
	if err == nil {
		t.Fatal("unsupported languages accepted")
	}
	en := i18n.Text(i18n.EN, err)
	if !strings.Contains(en, "spec.language: unsupported language de") || !strings.Contains(en, "spec.notifications.language: unsupported language fr") {
		t.Fatalf("en: %s", en)
	}
	if ru := i18n.Text(i18n.RU, err); ru == en || !strings.Contains(ru, i18n.T(i18n.RU, "op.spec.language", "field", "spec.language", "lang", "de")) {
		t.Fatalf("ru: %s", ru)
	}
	eg.Spec.Language, eg.Spec.Notifications.Language = "ru", "en"
	if err := validateSpec(&eg.Spec); err != nil {
		t.Fatal(err)
	}
}

// The operator asks the controller for its own language and writes
// conditions, status.message and events in it; reasons stay the same.
func TestOperatorLanguage(t *testing.T) {
	for _, l := range []i18n.Lang{i18n.EN, i18n.RU} {
		t.Run(string(l), func(t *testing.T) {
			api, eng := newFakeAPI(t), newFakeEngine(t)
			op := newTestOperator(t, api, eng)
			op.opt.Lang = l
			eg := sampleEgress()
			eg.Spec.Peers.ClientSecretName = ""
			api.setEgress(t, eg)
			eng.set(`{"verdict":"ok","summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3}}`)
			if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
				t.Fatal(err)
			}
			eng.mu.Lock()
			asked := eng.lang
			eng.mu.Unlock()
			if asked != string(l) {
				t.Errorf("controller asked for ?lang=%q, want %q", asked, l)
			}
			st := api.egress(t, "egress", "egress").Status
			want := i18n.T(l, "op.all_healthy", "ready", 3, "desired", 3)
			if l == i18n.EN && want != "egress is up: 3 of 3 instances ready, all upstreams healthy" {
				t.Fatalf("English text: %q", want)
			}
			if st.Reason != ReasonAllHealthy || st.Message != want {
				t.Errorf("status: %s %q, want %q", st.Reason, st.Message, want)
			}
			if c := condition(st, v1.CondProgressing); c == nil || c.Reason != ReasonStable || c.Message != i18n.T(l, "op.stable") {
				t.Errorf("Progressing: %+v", c)
			}
			i := slices.IndexFunc(api.events, func(e map[string]any) bool { return e["reason"] == ReasonClientKeyGenerated })
			if i < 0 {
				t.Fatal("no ClientKeyGenerated event")
			}
			msg, _ := api.events[i]["message"].(string)
			tpl, _ := i18n.Template(l, "op.client_key_generated")
			prefix, _, _ := strings.Cut(tpl, " (")
			if !strings.HasPrefix(msg, prefix) || (l == i18n.EN && !strings.HasPrefix(msg, "created a client key pair")) {
				t.Errorf("event message %q, want prefix %q", msg, prefix)
			}
		})
	}
}

func TestWithLang(t *testing.T) {
	for in, want := range map[string]string{
		"http://c.ns.svc:9090/status":         "http://c.ns.svc:9090/status?lang=ru",
		"http://c.ns.svc:9090/status?x=1":     "http://c.ns.svc:9090/status?lang=ru&x=1",
		"http://c.ns.svc:9090/status?lang=en": "http://c.ns.svc:9090/status?lang=ru",
	} {
		if got := withLang(in, i18n.RU); got != want {
			t.Errorf("withLang(%q) = %q, want %q", in, got, want)
		}
	}
}
