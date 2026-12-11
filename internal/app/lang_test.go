package app

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/managed"
)

func (ta *testApp) getLang(t *testing.T, path, acceptLanguage string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ta.Addr("admin")+path, nil)
	if acceptLanguage != "" {
		req.Header.Set("Accept-Language", acceptLanguage)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

// /status answers in the request language (?lang=, then Accept-Language,
// then the instance language) and says so in Content-Language and Vary; the
// texts relayed to the controller carry codes.
func TestStatusLanguage(t *testing.T) {
	t.Setenv(i18n.EnvVar, "")
	ta := startApp(t)
	waitFor(t, "both healthy", func() bool { return ta.pool.HealthyCount() == 2 })
	base, _ := readFile(ta.cfg)
	writeFile(t, ta.cfg, managedConfig(base, pubKey(t))+"log_level: bogus\n")
	waitFor(t, "reload error", func() bool { return !ta.status(t).Reload.OK })

	for _, c := range []struct {
		path, accept string
		want         i18n.Lang
	}{
		{"/status", "", i18n.EN},
		{"/status", "ru-RU,ru;q=0.9,en;q=0.5", i18n.RU},
		{"/status?lang=en", "ru", i18n.EN},
		{"/status?lang=ru", "", i18n.RU},
	} {
		resp, body := ta.getLang(t, c.path, c.accept)
		if got := resp.Header.Get("Content-Language"); got != string(c.want) {
			t.Errorf("%s (%s): Content-Language %q, want %s", c.path, c.accept, got, c.want)
		}
		if !strings.Contains(resp.Header.Get("Vary"), "Accept-Language") {
			t.Errorf("%s: Vary %q", c.path, resp.Header.Get("Vary"))
		}
		var r StatusReport
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			t.Fatal(err)
		}
		src := r.Reload.Sources[reloadConfig]
		if src.LastErrorCode == "" || r.Reload.LastErrorCode != "app.reload.source_error" {
			t.Errorf("%s: no codes: %+v", c.path, r.Reload)
		}
		// The reader re-renders the text from the code: the same as the producer's.
		if got := i18n.Decode(r.Reload.LastErrorCode, r.Reload.LastErrorParams, r.Reload.LastError).In(c.want); got != r.Reload.LastError {
			t.Errorf("%s: decoded last_error %q, sent %q", c.path, got, r.Reload.LastError)
		}
		wantPrefix := "config: " + i18n.T(c.want, "config.parse") + ": "
		if !strings.HasPrefix(r.Reload.LastError, wantPrefix) || !strings.HasPrefix(src.LastError, i18n.T(c.want, "config.parse")) {
			t.Errorf("%s: last_error %q / %q", c.path, r.Reload.LastError, src.LastError)
		}
	}

	// The instance language comes from WATARI_LANG (set from -lang) when the
	// request does not ask for one.
	t.Setenv(i18n.EnvVar, "ru")
	if resp, _ := ta.getLang(t, "/status", ""); resp.Header.Get("Content-Language") != "ru" {
		t.Errorf("WATARI_LANG=ru: Content-Language %q", resp.Header.Get("Content-Language"))
	}
	if _, body := ta.get(t, "/readyz"); !strings.HasPrefix(body, i18n.T(i18n.RU, "app.ready.ok", "n", 2)) {
		t.Errorf("/readyz in the instance language: %q", body)
	}
}

// Managed upstream texts in /status follow the request language; PUT errors
// too, while the codes stay machine values.
func TestManagedTextsLanguage(t *testing.T) {
	t.Setenv(i18n.EnvVar, "")
	ta := startApp(t)
	base, _ := readFile(ta.cfg)
	writeFile(t, ta.cfg, managedConfig(base, pubKey(t)))
	waitFor(t, "a managed", func() bool { return upstreamState(ta.status(t), "a").KeySource == "managed" })

	_, body := ta.getLang(t, "/status?lang=ru", "")
	var r struct {
		Upstreams []struct {
			Name    string          `json:"name"`
			Managed *managed.Status `json:"managed"`
		} `json:"upstreams"`
	}
	_ = json.Unmarshal([]byte(body), &r)
	var ms *managed.Status
	for _, u := range r.Upstreams {
		if u.Name == "a" {
			ms = u.Managed
		}
	}
	if ms == nil || ms.StateText != i18n.T(i18n.RU, "managed.waiting") || ms.StateTextCode != "managed.waiting" {
		t.Fatalf("managed in Russian: %+v", ms)
	}

	for _, c := range []struct {
		accept string
		want   i18n.Lang
	}{{"", i18n.EN}, {"ru", i18n.RU}} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://"+ta.Addr("admin")+"/v1/tunnels/zzz", strings.NewReader("{}"))
		if c.accept != "" {
			req.Header.Set("Accept-Language", c.accept)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var e apiError
		_ = json.NewDecoder(resp.Body).Decode(&e)
		_ = resp.Body.Close()
		if resp.StatusCode != 404 || e.Error.Code != managed.CodeUnknownUpstream ||
			e.Error.Message != i18n.T(c.want, "app.params.unknown_upstream") || resp.Header.Get("Content-Language") != string(c.want) {
			t.Errorf("%q: %d %+v %q", c.accept, resp.StatusCode, e, resp.Header.Get("Content-Language"))
		}
	}
}
