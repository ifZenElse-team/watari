package kube

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWarningsLogged: the Warning headers of a response (an admission
// policy in Warn mode) reach the log with their text, also when the
// request itself fails; a response without them logs nothing.
func TestWarningsLogged(t *testing.T) {
	const policy = `Validation failed for ValidatingAdmissionPolicy 'watari-operator-operator-pods' with binding 'watari-operator-operator-pods': watari pod templates may not have "privileged" containers`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/warn":
			w.Header().Add("Warning", `299 - "`+strings.ReplaceAll(policy, `"`, `\"`)+`"`)
			w.Header().Add("Warning", `299 - "second"`)
			_, _ = w.Write([]byte(`{}`))
		case "/fail":
			w.Header().Add("Warning", `299 - "with an error"`)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"reason":"Forbidden","message":"no"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	var buf bytes.Buffer
	c, err := New(Config{Server: srv.URL, HTTPClient: srv.Client(), Log: slog.New(slog.NewTextHandler(&buf, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := c.Get(ctx, "/plain", &map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Fatalf("a response without warnings logged: %s", buf.String())
	}
	if err := c.Get(ctx, "/warn", &map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, "/fail", nil); !IsDenied(err) {
		t.Fatalf("want 403, got %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		`msg="Kubernetes API warning"`, `path=/warn`, `method=GET`,
		`ValidatingAdmissionPolicy 'watari-operator-operator-pods'`, `may not have \"privileged\" containers`,
		`warning=second`, `"with an error"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %s:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "Kubernetes API warning"); n != 3 {
		t.Errorf("%d warnings logged, want 3:\n%s", n, out)
	}
}

func TestWarningText(t *testing.T) {
	for in, want := range map[string]string{
		`299 - "text"`:                    "text",
		`299 - "a \"quoted\" word"`:       `a "quoted" word`,
		`299 kube-apiserver "with agent"`: "with agent",
		`not a warning header`:            "not a warning header",
		`299 - unquoted`:                  "299 - unquoted",
		`299`:                             "299",
	} {
		if got := warningText(in); got != want {
			t.Errorf("warningText(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestWarningsWithoutLog: no logger, no panic.
func TestWarningsWithoutLog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Warning", `299 - "x"`)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c, err := New(Config{Server: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), "/", &map[string]any{}); err != nil {
		t.Fatal(err)
	}
}
