// Package kube is a small Kubernetes API client for the operator: HTTPS with
// the ServiceAccount token (re-read on every request, as kubelet rotates
// it), the CA from a file, server-side apply, merge patch, create, delete
// with a precondition, list + watch, Lease.
//
// Why not client-go/controller-runtime (docs/operator.md, "Architecture"):
// the operator needs a dozen requests of one kind; a minimal program on
// controller-runtime is 43 MB (linux/amd64, -s -w) and 583 third-party
// packages, while all of egress is now 31 MB and 169. Our own client is
// about 400 lines.
//
// Errors are low-level diagnostics in English (like net and os errors); the
// operator wraps them in its own localizable messages.
package kube

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/internal/filestamp"
)

// Config says where and how to connect.
type Config struct {
	Server    string // "" — from inside the cluster ($KUBERNETES_SERVICE_HOST/PORT)
	TokenFile string // "" — the pod ServiceAccount token
	CAFile    string // "" — the pod ServiceAccount CA
	Insecure  bool   // tests only: do not verify the API server certificate
	Timeout   time.Duration
	// FieldManager is the server-side apply field manager name.
	FieldManager string
	// HTTPClient is a substitute client (tests); nil — our own.
	HTTPClient *http.Client
	// Log receives the warnings the API server sends with a response (the
	// Warning header: an admission policy in Warn mode, a deprecated API);
	// nil — they are dropped.
	Log *slog.Logger
}

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// Client is the API client.
type Client struct {
	cfg Config

	mu     sync.Mutex
	caStat string
	hc     *http.Client
}

// New creates a client from the configuration.
func New(cfg Config) (*Client, error) {
	if cfg.Server == "" {
		host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
		if host == "" || port == "" {
			return nil, errors.New("no API server address and the process is not in a cluster (no KUBERNETES_SERVICE_HOST)")
		}
		cfg.Server = "https://" + net.JoinHostPort(host, port)
	}
	cfg.Server = strings.TrimRight(cfg.Server, "/")
	if cfg.TokenFile == "" && cfg.HTTPClient == nil {
		cfg.TokenFile = saDir + "/token"
	}
	if cfg.CAFile == "" && !cfg.Insecure && cfg.HTTPClient == nil {
		cfg.CAFile = saDir + "/ca.crt"
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.FieldManager == "" {
		cfg.FieldManager = "watari-operator"
	}
	return &Client{cfg: cfg}, nil
}

// FieldManager is the field manager name.
func (c *Client) FieldManager() string { return c.cfg.FieldManager }

func (c *Client) client() (*http.Client, error) {
	if c.cfg.HTTPClient != nil {
		return c.cfg.HTTPClient, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	stat := ""
	if c.cfg.CAFile != "" {
		if _, err := os.Stat(c.cfg.CAFile); err != nil {
			return nil, fmt.Errorf("API server CA: %w", err)
		}
		stat = filestamp.Of(c.cfg.CAFile)
	}
	if c.hc != nil && stat == c.caStat {
		return c.hc, nil
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.cfg.Insecure {
		tc.InsecureSkipVerify = true //nolint:gosec // tests only (the Insecure flag)
	} else if c.cfg.CAFile != "" {
		pem, err := os.ReadFile(c.cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("API server CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("API server CA: no PEM certificates")
		}
		tc.RootCAs = pool
	}
	c.hc = &http.Client{Transport: &http.Transport{
		TLSClientConfig: tc, Proxy: nil,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 4, IdleConnTimeout: time.Minute, ForceAttemptHTTP2: true,
	}}
	c.caStat = stat
	return c.hc, nil
}

// Error is an API error response.
type Error struct {
	Code    int
	Reason  string
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("Kubernetes API: HTTP %d %s: %s", e.Code, e.Reason, e.Message)
}

func code(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return 0
}

// IsNotFound, IsConflict, IsAlreadyExists, IsForbidden classify API errors.
func IsNotFound(err error) bool { return code(err) == http.StatusNotFound }
func IsConflict(err error) bool { return code(err) == http.StatusConflict && !IsAlreadyExists(err) }
func IsForbidden(err error) bool {
	return code(err) == http.StatusForbidden || code(err) == http.StatusUnauthorized
}
func IsGone(err error) bool { return code(err) == http.StatusGone }

// IsDenied: the request was understood and refused by authorization (403
// only; IsForbidden also counts 401, which a rotated token can cause).
func IsDenied(err error) bool { return code(err) == http.StatusForbidden }

// IsAlreadyExists: an object with this name already exists.
func IsAlreadyExists(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == http.StatusConflict && e.Reason == "AlreadyExists"
}

// Request performs one request; out == nil discards the response body.
func (c *Client) Request(ctx context.Context, method, path string, q url.Values, contentType string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	resp, err := c.open(ctx, method, path, q, contentType, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out)
}

func (c *Client) open(ctx context.Context, method, path string, q url.Values, contentType string, body any) (*http.Response, error) {
	hc, err := c.client()
	if err != nil {
		return nil, err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	u := c.cfg.Server + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		if contentType == "" {
			contentType = "application/json"
		}
		req.Header.Set("Content-Type", contentType)
	}
	if c.cfg.TokenFile != "" {
		tok, err := os.ReadFile(c.cfg.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("ServiceAccount token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	c.warnings(method, path, resp.Header)
	if resp.StatusCode >= 300 {
		defer func() { _ = resp.Body.Close() }()
		var st struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = json.Unmarshal(b, &st)
		if st.Message == "" {
			st.Message = strings.TrimSpace(string(b))
		}
		return nil, &Error{Code: resp.StatusCode, Reason: st.Reason, Message: st.Message}
	}
	return resp, nil
}

// warnings logs the Warning headers of a response. The API server sends
// them for a request it carried out (or refused) with a note for the
// client; an admission policy in Warn mode is the one that matters here:
// the request passes, and this log is where the cluster administrator sees
// which rule it broke.
func (c *Client) warnings(method, path string, h http.Header) {
	if c.cfg.Log == nil {
		return
	}
	for _, v := range h.Values("Warning") {
		c.cfg.Log.Warn("Kubernetes API warning", "method", method, "path", path, "warning", warningText(v))
	}
}

// warningText is the text of a Warning header value as the API server
// writes it (RFC 7234: code, agent, quoted text — `299 - "text"`); any
// other form is returned as it is.
func warningText(v string) string {
	code, rest, ok := strings.Cut(strings.TrimSpace(v), " ")
	if !ok || len(code) != 3 {
		return v
	}
	if _, rest, ok = strings.Cut(rest, " "); !ok {
		return v
	}
	if t, err := strconv.Unquote(rest); err == nil {
		return t
	}
	return v
}

// Get reads an object by path.
func (c *Client) Get(ctx context.Context, path string, out any) error {
	return c.Request(ctx, http.MethodGet, path, nil, "", nil, out)
}

// NamespaceUID returns metadata.uid of a namespace (one GET by name: the
// operator derives a stable identifier of the Kubernetes cluster from the
// UID of kube-system).
func (c *Client) NamespaceUID(ctx context.Context, name string) (string, error) {
	var ns struct {
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
	}
	if err := c.Get(ctx, Path("", "v1", "", "namespaces", name), &ns); err != nil {
		return "", err
	}
	return ns.Metadata.UID, nil
}

// Create POSTs into a collection.
func (c *Client) Create(ctx context.Context, collection string, obj, out any) error {
	return c.Request(ctx, http.MethodPost, collection, url.Values{"fieldManager": {c.cfg.FieldManager}}, "", obj, out)
}

// CreateAs POSTs as another field manager (fields the operator does not own
// in later applies: spec.replicas of a StatefulSet).
func (c *Client) CreateAs(ctx context.Context, collection, manager string, obj, out any) error {
	return c.Request(ctx, http.MethodPost, collection, url.Values{"fieldManager": {manager}}, "", obj, out)
}

// Apply is a server-side apply of an object (force: fields owned by another
// manager move to the operator; this is how it "adopts" the objects of a
// previous installation).
func (c *Client) Apply(ctx context.Context, path string, obj, out any) error {
	q := url.Values{"fieldManager": {c.cfg.FieldManager}, "force": {"true"}}
	return c.Request(ctx, http.MethodPatch, path, q, "application/apply-patch+yaml", obj, out)
}

// ApplyAs is a server-side apply as another field manager (handing over the
// ownership of a field: spec.replicas of a StatefulSet).
func (c *Client) ApplyAs(ctx context.Context, path, manager string, obj, out any) error {
	q := url.Values{"fieldManager": {manager}, "force": {"true"}}
	return c.Request(ctx, http.MethodPatch, path, q, "application/apply-patch+yaml", obj, out)
}

// MergePatch applies a JSON merge patch (RFC 7386).
func (c *Client) MergePatch(ctx context.Context, path string, patch, out any) error {
	return c.Request(ctx, http.MethodPatch, path, url.Values{"fieldManager": {c.cfg.FieldManager}}, "application/merge-patch+json", patch, out)
}

// Delete deletes an object; uid != "" — only this very object (a precondition).
func (c *Client) Delete(ctx context.Context, path, uid string) error {
	body := map[string]any{"kind": "DeleteOptions", "apiVersion": "v1", "propagationPolicy": "Background"}
	if uid != "" {
		body["preconditions"] = map[string]any{"uid": uid}
	}
	err := c.Request(ctx, http.MethodDelete, path, nil, "", body, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// Event is a watch event.
type Event struct {
	Type   string          `json:"type"` // ADDED, MODIFIED, DELETED, BOOKMARK, ERROR
	Object json.RawMessage `json:"object"`
}

// Watch opens the event stream of a collection from resourceVersion; f is
// called for every event; it returns when the stream closes (normally — nil)
// or on an error.
func (c *Client) Watch(ctx context.Context, collection, rv string, timeout time.Duration, f func(Event)) error {
	q := url.Values{"watch": {"true"}, "allowWatchBookmarks": {"true"}, "resourceVersion": {rv},
		"timeoutSeconds": {fmt.Sprint(int(timeout.Seconds()))}}
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	resp, err := c.open(ctx, http.MethodGet, collection, q, "", nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		var ev Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			return fmt.Errorf("watch: %w", err)
		}
		if ev.Type == "ERROR" {
			var st struct {
				Code    int    `json:"code"`
				Reason  string `json:"reason"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal(ev.Object, &st)
			return &Error{Code: st.Code, Reason: st.Reason, Message: st.Message}
		}
		f(ev)
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// Path is a resource path: core (the "" group) — /api/v1, otherwise /apis/<group>/<version>.
func Path(group, version, ns, resource, name string, sub ...string) string {
	var b strings.Builder
	if group == "" {
		b.WriteString("/api/" + version)
	} else {
		b.WriteString("/apis/" + group + "/" + version)
	}
	if ns != "" {
		b.WriteString("/namespaces/" + url.PathEscape(ns))
	}
	b.WriteString("/" + resource)
	if name != "" {
		b.WriteString("/" + url.PathEscape(name))
	}
	for _, s := range sub {
		b.WriteString("/" + s)
	}
	return b.String()
}
