package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
)

// do sends a request as the controller with an optional Accept-Language.
func (e *apiEnv) do(method, path, body, acceptLanguage string) (*http.Response, []byte) {
	e.t.Helper()
	l := e.clientCA.issue(e.t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour))
	c := l.tls(e.t)
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: e.tlsConfig(&c)}, Timeout: 30 * time.Second}
	req, _ := http.NewRequest(method, "https://"+e.addr+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if acceptLanguage != "" {
		req.Header.Set("Accept-Language", acceptLanguage)
	}
	resp, err := hc.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func errBody(t *testing.T, b []byte) client.ErrorInfo {
	t.Helper()
	var eb client.ErrorBody
	if err := json.Unmarshal(b, &eb); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return eb.Error
}

// TestAPILanguage: the machine code never changes; the message follows
// Accept-Language, then the config language, then English.
func TestAPILanguage(t *testing.T) {
	e := newAPIEnv(t, "")
	path := "/v1/peers/other-cluster/egress-1" // forbidden_cluster
	en := i18n.T(i18n.EN, "api.forbidden_cluster", "cluster", "other-cluster")
	ru := i18n.T(i18n.RU, "api.forbidden_cluster", "cluster", "other-cluster")
	for _, c := range []struct {
		header, want, lang string
	}{
		{"", en, "en"},
		{"ru", ru, "ru"},
		{"ru-RU,ru;q=0.9,en;q=0.8", ru, "ru"},
		{"en-US,ru;q=0.5", en, "en"},
		{"de", en, "en"},
	} {
		resp, b := e.do(http.MethodGet, path, "", c.header)
		info := errBody(t, b)
		if resp.StatusCode != http.StatusForbidden || info.Code != client.CodeForbiddenCluster {
			t.Fatalf("%q: %d %s", c.header, resp.StatusCode, b)
		}
		if info.Message != c.want || resp.Header.Get("Content-Language") != c.lang {
			t.Fatalf("%q: message %q, Content-Language %q", c.header, info.Message, resp.Header.Get("Content-Language"))
		}
	}

	// The problem field of a PUT follows the language too (interface down).
	e.fk.SetIfaceUp(false)
	pub := "x8FHr0Y4ZzpCzmlzxuFjEzwYOZdyvf9XHzK1bvtE7Bk="
	resp, b := e.do(http.MethodPut, "/v1/peers/demo/egress-9", `{"public_key":"`+pub+`"}`, "ru")
	var pr client.PutResponse
	if err := json.Unmarshal(b, &pr); err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	if pr.Applied || pr.Problem != i18n.T(i18n.RU, "agent.problem.interface_down") {
		t.Fatalf("problem: %+v", pr)
	}
	if len(pr.Server.Problems) == 0 || pr.Server.Problems[0] != i18n.T(i18n.RU, "server.problem.interface_down") {
		t.Fatalf("server problems: %q", pr.Server.Problems)
	}
	_, b = e.do(http.MethodGet, "/v1/server", "", "")
	var si client.ServerInfo
	_ = json.Unmarshal(b, &si)
	if len(si.Problems) == 0 || si.Problems[0] != i18n.T(i18n.EN, "server.problem.interface_down") {
		t.Fatalf("server problems in English: %q", si.Problems)
	}
}

// TestAPIConfigLanguage: language: ru in the config makes Russian the
// default; Accept-Language still wins.
func TestAPIConfigLanguage(t *testing.T) {
	e := newAPIEnv(t, "language: ru")
	resp, b := e.do(http.MethodGet, "/v1/nope", "", "")
	if info := errBody(t, b); info.Code != client.CodeNotFound || info.Message != i18n.T(i18n.RU, "api.no_route") ||
		resp.Header.Get("Content-Language") != "ru" {
		t.Fatalf("%s %q", b, resp.Header.Get("Content-Language"))
	}
	_, b = e.do(http.MethodGet, "/v1/nope", "", "en")
	if info := errBody(t, b); info.Message != i18n.T(i18n.EN, "api.no_route") {
		t.Fatalf("%s", b)
	}
	// The packaged client (no Accept-Language) gets the configured default;
	// the code is what it matches on.
	c := e.ctl()
	_, err := c.Get(t.Context(), slot("other/egress-1"))
	var ce *client.Error
	if !errorsAs(err, &ce) || ce.Code != client.CodeForbiddenCluster || ce.Message != i18n.T(i18n.RU, "api.forbidden_cluster", "cluster", "other") {
		t.Fatalf("%v", err)
	}
}

func errorsAs(err error, target **client.Error) bool {
	e, ok := err.(*client.Error)
	if ok {
		*target = e
	}
	return ok
}
