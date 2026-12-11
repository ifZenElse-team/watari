// Package clientv020 is a frozen copy of package client as released in
// v0.2.0 (the version the egress operator builds against), used only by
// compatibility tests: the current agent must keep working with it. Wire
// behavior is that of v0.2.0; comments and error strings were translated to
// English. Do not change it — add a new frozen copy for a new version instead.
package clientv020

import (
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// APIVersion is the API path prefix.
const APIVersion = "v1"

var (
	clusterRe  = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	instanceRe = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)
)

// Slot is a stable connection identifier "<cluster>/<instance>". An entry on
// the server belongs to a slot, not to a key.
type Slot struct {
	Cluster  string
	Instance string
}

// String returns "cluster/instance".
func (s Slot) String() string { return s.Cluster + "/" + s.Instance }

// Valid reports whether the slot matches the strict format.
func (s Slot) Valid() bool {
	return clusterRe.MatchString(s.Cluster) && instanceRe.MatchString(s.Instance)
}

// MakeSlot builds a slot from its parts and validates the format.
func MakeSlot(cluster, instance string) (Slot, error) {
	s := Slot{Cluster: cluster, Instance: instance}
	if !s.Valid() {
		return Slot{}, fmt.Errorf("slot %q: want [a-z0-9-]{1,40}/[a-z0-9-]{1,63}", truncate(cluster+"/"+instance, 120))
	}
	return s, nil
}

// ParseSlot parses "cluster/instance".
func ParseSlot(v string) (Slot, error) {
	c, i, ok := strings.Cut(v, "/")
	if !ok {
		return Slot{}, fmt.Errorf("slot %q: want cluster/instance", truncate(v, 120))
	}
	return MakeSlot(c, i)
}

// MarshalText encodes a slot in JSON as the string "cluster/instance".
func (s Slot) MarshalText() ([]byte, error) {
	if !s.Valid() {
		return nil, errors.New("invalid slot")
	}
	return []byte(s.String()), nil
}

// UnmarshalText parses a slot from a string and validates the format.
func (s *Slot) UnmarshalText(b []byte) error {
	v, err := ParseSlot(string(b))
	if err != nil {
		return err
	}
	*s = v
	return nil
}

// ParseKey validates a WireGuard/AmneziaWG key (public key or preshared key):
// standard padded base64, exactly 32 bytes. It returns the canonical encoding
// (re-encoded), so that only the canonical form reaches commands and files.
func ParseKey(v string) (string, error) {
	if len(v) != 44 || !strings.HasSuffix(v, "=") {
		return "", errors.New("key: want base64 of 32 bytes (44 characters)")
	}
	b, err := base64.StdEncoding.Strict().DecodeString(v)
	if err != nil || len(b) != 32 {
		return "", errors.New("key: want base64 of 32 bytes (44 characters)")
	}
	canon := base64.StdEncoding.EncodeToString(b)
	if canon != v {
		return "", errors.New("key: non-canonical base64 encoding")
	}
	allZero := true
	for _, c := range b {
		if c != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return "", errors.New("key: all-zero key is not allowed")
	}
	return canon, nil
}

// MaxLabelRunes is the maximum length of a human-readable label.
const MaxLabelRunes = 64

// ValidLabel validates a human-readable label: printable Unicode characters,
// no control characters or line/paragraph separators, at most MaxLabelRunes.
func ValidLabel(v string) error {
	if !utf8.ValidString(v) {
		return errors.New("label: not valid UTF-8")
	}
	if utf8.RuneCountInString(v) > MaxLabelRunes {
		return fmt.Errorf("label: longer than %d characters", MaxLabelRunes)
	}
	for _, r := range v {
		if !unicode.IsPrint(r) || r == '\u2028' || r == '\u2029' {
			return errors.New("label: invalid character (control or non-printable)")
		}
	}
	if strings.TrimSpace(v) != v {
		return errors.New("label: leading or trailing whitespace")
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// PutRequest is the body of PUT /v1/peers/{cluster}/{instance}.
type PutRequest struct {
	// PublicKey is the replica's public key (base64, 32 bytes). Required.
	PublicKey string `json:"public_key"`
	// PresharedKey is an optional preshared key (base64, 32 bytes). If absent,
	// the entry has no PSK (on key replacement the previous PSK is removed).
	PresharedKey string `json:"preshared_key,omitempty"`
	// Label is an optional human-readable label (visible in the Amnezia clients table).
	Label string `json:"label,omitempty"`
}

// PUT results.
const (
	ResultCreated   = "created"
	ResultReplaced  = "replaced"
	ResultUpdated   = "updated" // same key, PSK or label changed
	ResultUnchanged = "unchanged"
	ResultDeleted   = "deleted"
	ResultAbsent    = "absent"
	ResultRenewed   = "renewed"
	ResultNotFound  = "not_found"
	ResultForbidden = "forbidden"
)

// Peer is an agent-owned slot as the controller sees it.
type Peer struct {
	Slot         Slot      `json:"slot"`
	PublicKey    string    `json:"public_key"`
	PresharedKey bool      `json:"preshared_key"` // whether a PSK is set (the key itself is never returned)
	Address      string    `json:"address"`       // tunnel address with mask, e.g. 10.8.1.12/32
	Name         string    `json:"name"`          // name in the Amnezia clients table
	Label        string    `json:"label,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	ConfirmedAt  time.Time `json:"confirmed_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	// Live is the state in the live interface; null if it could not be read
	// or was not requested (?live=0, WithoutLive).
	Live *PeerLive `json:"live"`
	// Drift lists drift found for this slot by the last reconciliation (empty
	// means no drift). Codes are listed in the README, section "Reconciliation".
	Drift []string `json:"drift"`
}

// PeerLive is what `awg show` reports about a peer.
type PeerLive struct {
	Present         bool       `json:"present"`
	LatestHandshake *time.Time `json:"latest_handshake"` // null: no handshake yet
	ReceiveBytes    uint64     `json:"rx_bytes"`
	TransmitBytes   uint64     `json:"tx_bytes"`
	Endpoint        string     `json:"endpoint,omitempty"` // replica address of the latest handshake
}

// PeerList is the response of GET /v1/peers.
type PeerList struct {
	Server            string     `json:"server"`
	ServerFingerprint string     `json:"server_fingerprint"`
	Peers             []Peer     `json:"peers"`
	LiveError         string     `json:"live_error,omitempty"`
	LastReconcileAt   *time.Time `json:"last_reconcile_at"`
	ReadOnly          bool       `json:"read_only"`
}

// PutResponse is the response of PUT.
type PutResponse struct {
	Result string `json:"result"` // created | replaced | updated | unchanged
	Peer   Peer   `json:"peer"`
	// Applied reports that the change is applied to the server (config,
	// interface, clients table). false: recorded in the agent state, the
	// reconciliation will bring the server in line; the reason is in Problem.
	Applied bool       `json:"applied"`
	Problem string     `json:"problem,omitempty"`
	Server  ServerInfo `json:"server"`
}

// DeleteResponse is the response of DELETE.
type DeleteResponse struct {
	Slot    Slot   `json:"slot"`
	Result  string `json:"result"` // deleted | absent
	Applied bool   `json:"applied"`
	Problem string `json:"problem,omitempty"`
}

// RenewRequest is the body of POST /v1/renew (batch renewal).
type RenewRequest struct {
	Slots []Slot `json:"slots"`
}

// RenewItem is the renewal result for one slot.
type RenewItem struct {
	Slot      Slot       `json:"slot"`
	Result    string     `json:"result"` // renewed | not_found | forbidden
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	PublicKey string     `json:"public_key,omitempty"`
	Address   string     `json:"address,omitempty"`
}

// RenewResponse is the response of POST /v1/renew and POST /v1/peers/{…}/renew.
type RenewResponse struct {
	// ServerFingerprint changes when the server parameters a replica needs
	// change (public key, port, obfuscation…): then the controller should
	// re-read /v1/server.
	ServerFingerprint string      `json:"server_fingerprint"`
	Results           []RenewItem `json:"results"`
}

// ServerInfo is the response of GET /v1/server: everything a replica needs for
// its tunnel config. Contains no secrets.
type ServerInfo struct {
	Name         string `json:"name"`
	AgentVersion string `json:"agent_version"`
	// Endpoint is the server address for replicas (host:port); empty if not
	// set in the agent config.
	Endpoint   string `json:"endpoint,omitempty"`
	PublicKey  string `json:"public_key"`
	ListenPort int    `json:"listen_port"`
	Subnet     string `json:"subnet"` // interface subnet, e.g. 10.8.1.0/24
	// Obfuscation holds the AmneziaWG obfuscation parameters (Jc, Jmin, Jmax,
	// S1…S4, H1…H4, I1…I5 and others) as strings, exactly as they must be
	// written into the client config.
	Obfuscation map[string]string `json:"obfuscation"`
	// Client holds the defaults for the replica config.
	Client      ClientDefaults `json:"client"`
	Fingerprint string         `json:"fingerprint"`
	// LeaseTTLSeconds is the slot lease (the agent's peers.lease_ttl) in
	// seconds: a slot not renewed for longer is deleted by the agent. The
	// controller uses it to renew with a margin. Not part of Fingerprint.
	// Since version 0.2.0 (an agent v0.1.0 reports 0).
	LeaseTTLSeconds int64 `json:"lease_ttl_seconds"`
	// Problems lists notes (for example, the live interface key differs from the file).
	Problems []string `json:"problems,omitempty"`
}

// ClientDefaults are the defaults for the replica config.
type ClientDefaults struct {
	DNS                 []string `json:"dns"`
	AllowedIPs          string   `json:"allowed_ips"`
	MTU                 int      `json:"mtu,omitempty"`
	PersistentKeepalive string   `json:"persistent_keepalive,omitempty"`
}

// ErrorBody is the uniform error format: {"error": {"code": "...", "message": "..."}}.
type ErrorBody struct {
	Error ErrorInfo `json:"error"`
}

// ErrorInfo is a machine-readable code and a human-readable message.
type ErrorInfo struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Machine-readable API error codes.
const (
	CodeBadRequest        = "bad_request"
	CodeInvalidSlot       = "invalid_slot"
	CodeInvalidPublicKey  = "invalid_public_key"
	CodeInvalidPSK        = "invalid_preshared_key"
	CodeInvalidLabel      = "invalid_label"
	CodeBodyTooLarge      = "body_too_large"
	CodeUnauthenticated   = "unauthenticated"
	CodeForbiddenSource   = "forbidden_source"
	CodeForbiddenCluster  = "forbidden_cluster"
	CodeNotFound          = "not_found"
	CodeMethodNotAllowed  = "method_not_allowed"
	CodePublicKeyInUse    = "public_key_in_use"
	CodeSlotLimit         = "slot_limit"
	CodeAddressExhausted  = "address_pool_exhausted"
	CodeReadOnly          = "read_only"
	CodeServerUnavailable = "server_unavailable"
	CodeServerState       = "server_state_invalid"
	CodeRateLimited       = "rate_limited"
	CodeBusy              = "busy"
	CodeInternal          = "internal"
)
