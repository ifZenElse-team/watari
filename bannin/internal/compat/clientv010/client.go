package clientv010

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Client calls the peers agent API. Safe for concurrent use.
type Client struct {
	base *url.URL
	http *http.Client
}

// New creates a client. baseURL is the agent's "https://host:port"; tlsConfig
// carries the client certificate and the CA that issued the agent certificate
// (see TLSConfigFromFiles).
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
	tr := &http.Transport{
		TLSClientConfig:       tlsConfig.Clone(),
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
}

func (e *Error) Error() string {
	return fmt.Sprintf("peers: HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

// IsCode reports whether err is an API error with the given code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// Server — GET /v1/server.
func (c *Client) Server(ctx context.Context) (*ServerInfo, error) {
	var out ServerInfo
	return &out, c.do(ctx, http.MethodGet, "/v1/server", nil, &out)
}

// List calls GET /v1/peers: the agent's slots (only of clusters allowed for this client).
func (c *Client) List(ctx context.Context) (*PeerList, error) {
	var out PeerList
	return &out, c.do(ctx, http.MethodGet, "/v1/peers", nil, &out)
}

// Get calls GET /v1/peers/{cluster}/{instance}.
func (c *Client) Get(ctx context.Context, s Slot) (*Peer, error) {
	if !s.Valid() {
		return nil, errors.New("invalid slot")
	}
	var out Peer
	return &out, c.do(ctx, http.MethodGet, slotPath(s), nil, &out)
}

// Put registers a slot or replaces its key. Idempotent.
func (c *Client) Put(ctx context.Context, s Slot, req PutRequest) (*PutResponse, error) {
	if !s.Valid() {
		return nil, errors.New("invalid slot")
	}
	var out PutResponse
	return &out, c.do(ctx, http.MethodPut, slotPath(s), req, &out)
}

// Delete deletes a slot. Idempotent.
func (c *Client) Delete(ctx context.Context, s Slot) (*DeleteResponse, error) {
	if !s.Valid() {
		return nil, errors.New("invalid slot")
	}
	var out DeleteResponse
	return &out, c.do(ctx, http.MethodDelete, slotPath(s), nil, &out)
}

// Renew extends the lease of several slots in one request (POST /v1/renew).
// Only a failed request is an error; the per-slot outcome is in Results.
func (c *Client) Renew(ctx context.Context, slots ...Slot) (*RenewResponse, error) {
	for _, s := range slots {
		if !s.Valid() {
			return nil, errors.New("invalid slot")
		}
	}
	var out RenewResponse
	return &out, c.do(ctx, http.MethodPost, "/v1/renew", RenewRequest{Slots: slots}, &out)
}

func slotPath(s Slot) string {
	return "/v1/peers/" + s.Cluster + "/" + s.Instance
}

// maxResponse is the response body limit.
const maxResponse = 4 << 20

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return err
	}
	if len(raw) > maxResponse {
		return errors.New("peers: response larger than 4 MiB")
	}
	if resp.StatusCode >= 300 {
		var eb ErrorBody
		if json.Unmarshal(raw, &eb) == nil && eb.Error.Code != "" {
			return &Error{Status: resp.StatusCode, Code: eb.Error.Code, Message: eb.Error.Message}
		}
		return &Error{Status: resp.StatusCode, Code: "http_" + fmt.Sprint(resp.StatusCode), Message: truncate(string(raw), 200)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("peers: decoding response: %w", err)
	}
	return nil
}

// TLSConfigFromFiles returns a client TLS config: the client certificate and
// key (reloaded when the files change — certificates are short-lived), the CA
// trusted for the agent certificate, and the expected agent name in its
// certificate (serverName; empty means the name from the address).
func TLSConfigFromFiles(certFile, keyFile, caFile, serverName string) (*tls.Config, error) {
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("CA %s: no PEM certificates", caFile)
	}
	r := &certReloader{certFile: certFile, keyFile: keyFile}
	if _, err := r.get(); err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    pool,
		ServerName: serverName,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return r.get()
		},
	}, nil
}

type certReloader struct {
	certFile, keyFile string
	mu                sync.Mutex
	cert              *tls.Certificate
	stamp             string
	checked           time.Time
}

func (r *certReloader) get() (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cert != nil && time.Since(r.checked) < 2*time.Second {
		return r.cert, nil
	}
	r.checked = time.Now()
	stamp := fileStamp(r.certFile) + "|" + fileStamp(r.keyFile)
	if r.cert != nil && stamp == r.stamp {
		return r.cert, nil
	}
	c, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		if r.cert != nil {
			return r.cert, nil // the new file is not fully written yet: keep the previous one
		}
		return nil, fmt.Errorf("client certificate: %w", err)
	}
	r.cert, r.stamp = &c, stamp
	return r.cert, nil
}

func fileStamp(p string) string {
	st, err := os.Stat(p)
	if err != nil {
		return "-"
	}
	return fmt.Sprintf("%d:%d", st.Size(), st.ModTime().UnixNano())
}
