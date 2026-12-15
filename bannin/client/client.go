package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client calls the bannin agent API. Safe for concurrent use.
type Client struct {
	base *url.URL
	http *http.Client
}

// New creates a client. baseURL is the agent's "https://host:port"; tlsConfig
// carries the client certificate and what to trust on the agent side: a CA
// (mode ca, TLSConfigFromFiles) or key pins (mode pinned, PinnedTLSConfig);
// the general form is NewTLSConfig.
func New(baseURL string, tlsConfig *tls.Config) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("agent address: %w", err)
	}
	if u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return nil, fmt.Errorf("agent address %q: want https://host[:port] without a path", baseURL)
	}
	if tlsConfig == nil {
		return nil, errors.New("a TLS config with a client certificate is required")
	}
	tc := tlsConfig.Clone()
	if tc.ServerName == "" && tc.VerifyConnection != nil {
		// For an IP address Go sends no name (SNI) and ConnectionState.ServerName
		// is empty; CA verification (NewTLSConfig) needs the address we connect
		// to, as Go's standard verification does.
		host, verify := u.Hostname(), tc.VerifyConnection
		tc.VerifyConnection = func(cs tls.ConnectionState) error {
			if cs.ServerName == "" {
				cs.ServerName = host
			}
			return verify(cs)
		}
	}
	tr := &http.Transport{
		TLSClientConfig:       tc,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		Proxy:                 nil, // connect to the agent directly, bypassing HTTP(S)_PROXY
	}
	return NewWithHTTPClient(baseURL, &http.Client{Transport: tr, Timeout: 90 * time.Second})
}

// NewWithHTTPClient creates a client with a ready http.Client (tests, custom transports).
func NewWithHTTPClient(baseURL string, hc *http.Client) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil {
		return nil, fmt.Errorf("agent address: %w", err)
	}
	return &Client{base: u, http: hc}, nil
}

// Error is an API error with a machine-readable code.
type Error struct {
	Status  int
	Code    string
	Message string
	// Limit — which limit refused a new slot (slot_limit from an agent of
	// 1.8.0-rc.17 or newer); nil otherwise.
	Limit *SlotLimit
}

func (e *Error) Error() string {
	return fmt.Sprintf("bannin: HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

// IsCode reports whether err is an API error with the given code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// Server calls GET /v1/server.
func (c *Client) Server(ctx context.Context) (*ServerInfo, error) {
	var out ServerInfo
	return &out, c.do(ctx, http.MethodGet, "/v1/server", nil, &out)
}

// ListOption is an option of List and Get.
type ListOption func(*listOptions)

type listOptions struct{ noLive bool }

// WithoutLive skips reading the live interface (`?live=0`): no handshakes or
// counters (Peer.Live is null), the agent does not run `awg show`. For
// frequent polling that needs only slots, keys and addresses.
func WithoutLive() ListOption { return func(o *listOptions) { o.noLive = true } }

func listQuery(opts []ListOption) string {
	var o listOptions
	for _, f := range opts {
		f(&o)
	}
	if o.noLive {
		return "?live=0"
	}
	return ""
}

// List calls GET /v1/peers: the agent's slots (only of clusters allowed for this client).
func (c *Client) List(ctx context.Context, opts ...ListOption) (*PeerList, error) {
	var out PeerList
	return &out, c.do(ctx, http.MethodGet, "/v1/peers"+listQuery(opts), nil, &out)
}

// Get calls GET /v1/peers/{cluster}/{instance}.
func (c *Client) Get(ctx context.Context, s Slot, opts ...ListOption) (*Peer, error) {
	if !s.Valid() {
		return nil, ErrInvalidSlot
	}
	var out Peer
	return &out, c.do(ctx, http.MethodGet, slotPath(s)+listQuery(opts), nil, &out)
}

// Put registers a slot or replaces its key. Idempotent.
func (c *Client) Put(ctx context.Context, s Slot, req PutRequest) (*PutResponse, error) {
	if !s.Valid() {
		return nil, ErrInvalidSlot
	}
	var out PutResponse
	return &out, c.do(ctx, http.MethodPut, slotPath(s), req, &out)
}

// Delete deletes a slot. Idempotent.
func (c *Client) Delete(ctx context.Context, s Slot) (*DeleteResponse, error) {
	if !s.Valid() {
		return nil, ErrInvalidSlot
	}
	var out DeleteResponse
	return &out, c.do(ctx, http.MethodDelete, slotPath(s), nil, &out)
}

// Renew extends the lease of several slots in one request (POST /v1/renew).
// Only a failed request is an error; the per-slot outcome is in Results.
func (c *Client) Renew(ctx context.Context, slots ...Slot) (*RenewResponse, error) {
	for _, s := range slots {
		if !s.Valid() {
			return nil, ErrInvalidSlot
		}
	}
	var out RenewResponse
	return &out, c.do(ctx, http.MethodPost, "/v1/renew", RenewRequest{Slots: slots}, &out)
}

// Join presents a one-time join token (POST /v1/join): the agent registers
// the key of this client's certificate as a client with the clusters of the
// token. cluster is optional (see JoinRequest). The token is a secret: it is
// sent in the body only and never appears in errors.
func (c *Client) Join(ctx context.Context, token, cluster string) (*JoinResponse, error) {
	var out JoinResponse
	return &out, c.do(ctx, http.MethodPost, "/v1/join", JoinRequest{Token: token, Cluster: cluster}, &out)
}

func slotPath(s Slot) string {
	return "/v1/peers/" + s.Cluster + "/" + s.Instance
}

// maxResponse is the response body limit.
const maxResponse = 4 << 20

// Metrics calls GET /v1/metrics: the agent's metrics this client may read,
// in the Prometheus text format (agents of 1.10.0 and newer; an older agent
// answers 404 with the code not_found).
func (c *Client) Metrics(ctx context.Context) ([]byte, error) {
	return c.doRaw(ctx, http.MethodGet, "/v1/metrics", nil, "text/plain")
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	raw, err := c.doRaw(ctx, method, path, in, "application/json")
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("bannin: decoding response: %w", err)
	}
	return nil
}

// doRaw makes the request and returns the body of a successful answer; an
// answer of 300 or more is an *Error.
func (c *Client) doRaw(ctx context.Context, method, path string, in any, accept string) ([]byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	u := *c.base
	path, query, _ := strings.Cut(path, "?")
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawQuery = query
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxResponse {
		return nil, errors.New("bannin: response larger than 4 MiB")
	}
	if resp.StatusCode >= 300 {
		var eb ErrorBody
		if json.Unmarshal(raw, &eb) == nil && eb.Error.Code != "" {
			return nil, &Error{Status: resp.StatusCode, Code: eb.Error.Code, Message: eb.Error.Message, Limit: eb.Error.Limit}
		}
		return nil, &Error{Status: resp.StatusCode, Code: "http_" + fmt.Sprint(resp.StatusCode), Message: truncate(string(raw), 200)}
	}
	return raw, nil
}
