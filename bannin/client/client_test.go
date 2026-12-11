package client

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseKey(t *testing.T) {
	good := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	if k, err := ParseKey(good); err != nil || k != good {
		t.Fatalf("%q %v", k, err)
	}
	for _, bad := range []string{"", "abc", good + "=", good[:43], strings.Replace(good, "=", "A", 1), "$(reboot)" + good[9:],
		base64.StdEncoding.EncodeToString(make([]byte, 32)), base64.URLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abc?>?")),
		good[:42] + "\n="} {
		if _, err := ParseKey(bad); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
	// non-canonical encoding (extra bits in the last character)
	nc := []byte(good)
	nc[42] = 'R'
	if _, err := ParseKey(string(nc)); err == nil && string(nc) != good {
		t.Error("a non-canonical encoding must be rejected")
	}
}

func TestSlot(t *testing.T) {
	s, err := ParseSlot("demo/egress-1")
	if err != nil || s.Cluster != "demo" || s.Instance != "egress-1" || s.String() != "demo/egress-1" {
		t.Fatalf("%+v %v", s, err)
	}
	for _, bad := range []string{"", "a", "a/", "/b", "a/b/c", "A/b", "a/b_c", "a b/c", strings.Repeat("a", 41) + "/b", "a/" + strings.Repeat("b", 64), "a/b\n", "../etc"} {
		if _, err := ParseSlot(bad); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
	b, _ := json.Marshal(struct{ S Slot }{s})
	if string(b) != `{"S":"demo/egress-1"}` {
		t.Fatal(string(b))
	}
	var back struct{ S Slot }
	if err := json.Unmarshal([]byte(`{"S":"bad slot"}`), &back); err == nil {
		t.Fatal("an invalid slot in JSON must be an error")
	}
}

func TestValidLabel(t *testing.T) {
	for _, ok := range []string{"", "trial replica", "café Ω ✓ 試験", "egress-1 (canary) <test> \"x\""} {
		if err := ValidLabel(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"a\nb", "a\tb", "\x00", " ", " x", "x ", strings.Repeat("é", 65), string([]byte{0xff})} {
		if err := ValidLabel(bad); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
}

func TestClientErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(409)
		_, _ = w.Write([]byte(`{"error":{"code":"public_key_in_use","message":"x"}}`))
	}))
	defer srv.Close()
	c, _ := NewWithHTTPClient(srv.URL, srv.Client())
	s, _ := ParseSlot("a/b")
	_, err := c.Put(t.Context(), s, PutRequest{PublicKey: "x"})
	if !IsCode(err, CodePublicKeyInUse) {
		t.Fatalf("%v", err)
	}
	if _, err := New("http://x", nil); err == nil {
		t.Fatal("http:// and no TLS must be an error")
	}
	if _, err := c.Get(t.Context(), Slot{Cluster: "A", Instance: "b"}); err == nil {
		t.Fatal("an invalid slot must fail before the request")
	}
}
