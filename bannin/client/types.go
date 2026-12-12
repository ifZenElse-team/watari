// Package client contains the API types of the bannin agent and a client for
// the watari controller.
//
// The types in this package are the only definition of request and response
// bodies: the server (internal/api) uses the same types, so the client and the
// server cannot drift apart. The human-readable description is
// api/openapi.yaml and the README.
package client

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

// ErrInvalidSlot is returned (possibly wrapped) for a slot that does not match
// the strict format "<cluster>/<instance>"; test with errors.Is.
var ErrInvalidSlot = errors.New("invalid slot")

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
		return Slot{}, fmt.Errorf("%w %q: want [a-z0-9-]{1,40}/[a-z0-9-]{1,63}", ErrInvalidSlot, truncate(cluster+"/"+instance, 120))
	}
	return s, nil
}

// ParseSlot parses "cluster/instance".
func ParseSlot(v string) (Slot, error) {
	c, i, ok := strings.Cut(v, "/")
	if !ok {
		return Slot{}, fmt.Errorf("%w %q: want cluster/instance", ErrInvalidSlot, truncate(v, 120))
	}
	return MakeSlot(c, i)
}

// MarshalText encodes a slot in JSON as the string "cluster/instance".
func (s Slot) MarshalText() ([]byte, error) {
	if !s.Valid() {
		return nil, ErrInvalidSlot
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
	// Limits are the slot limits that apply to the caller and how much of
	// them is in use; nil from an agent older than 1.8.0-rc.17.
	Limits *ClientLimits `json:"limits,omitempty"`
}

// ClientLimits is the caller's own registration at the agent and the slot
// limits that apply to its new slots (PeerList.Limits): enough for a
// controller to tell, before a slot is refused, that the limit is near, and
// to write the exact command that changes the registration.
type ClientLimits struct {
	// Client is the caller's clients[].name (its identity when it has no
	// name: URI SAN or CN).
	Client string `json:"client"`
	// Clusters are the clusters whose slots the caller manages.
	Clusters []string `json:"clusters"`
	// Sources are the caller's own allowed_sources; empty: the agent's
	// common allowed_sources apply to it.
	Sources []string `json:"sources"`
	// MaxSlots is clients[].max_slots (0: no limit of its own); Slots — the
	// slots in Clusters now.
	MaxSlots int `json:"max_slots"`
	Slots    int `json:"slots"`
	// ServerMaxSlots is peers.max_slots, the limit of the whole agent;
	// ServerSlots — the slots of every client now.
	ServerMaxSlots int `json:"server_max_slots"`
	ServerSlots    int `json:"server_slots"`
	// How the caller's own client entry identifies it, as registered
	// (`bannin client add -uri/-cn/-key`): URI — clients[].uri, CN —
	// clients[].cn, Keys — clients[].public_key_sha256. A controller repeats
	// exactly these in an -update command, so that the identification the
	// administrator chose is kept. All empty from an agent older than 1.9.0.
	URI  string   `json:"uri,omitempty"`
	CN   string   `json:"cn,omitempty"`
	Keys []string `json:"public_key_sha256,omitempty"`
}

// Identified reports whether the agent told how the client is identified
// (an agent of 1.9.0 or later).
func (l *ClientLimits) Identified() bool {
	return l != nil && (l.URI != "" || l.CN != "" || len(l.Keys) > 0)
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
	// Limit tells which limit refused a new slot (slot_limit only; absent
	// from an agent older than 1.8.0-rc.17).
	Limit *SlotLimit `json:"limit,omitempty"`
}

// SlotLimit is the limit a slot_limit error refers to.
type SlotLimit struct {
	// Scope is client (clients[].max_slots of the caller) or server
	// (peers.max_slots, the limit of the whole agent).
	Scope string `json:"scope"`
	Max   int    `json:"max"`
	// Used is the number of slots counted against the limit.
	Used int `json:"used"`
}

// Scopes of a SlotLimit.
const (
	LimitScopeClient = "client"
	LimitScopeServer = "server"
)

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

// Error codes of POST /v1/join (registration with a join token).
const (
	// CodeInvalidJoinToken — the token is not accepted: unknown, expired,
	// already used, wrong secret or presented from an address outside its
	// sources. One code for all of them: the answer does not tell which.
	CodeInvalidJoinToken = "invalid_join_token"
	// CodeAlreadyRegistered — the caller's key already belongs to a client of
	// the agent; nothing to join (the token, if any, is left untouched).
	CodeAlreadyRegistered = "already_registered"
	// CodeJoinConflict — the token is good but the registration does not fit
	// the agent's configuration (the cluster or the client name is taken);
	// the token is not consumed.
	CodeJoinConflict = "join_conflict"
	// CodeJoinUnavailable — the agent cannot register clients by itself (its
	// config does not read clients.d, or the directory is not writable); the
	// token is not consumed.
	CodeJoinUnavailable = "join_unavailable"
)

// JoinRequest is the body of POST /v1/join.
type JoinRequest struct {
	// Token is the one-time join token from `bannin token create`.
	Token string `json:"token"`
	// Cluster is the cluster the caller is going to use (optional): when set
	// it must be one of the token's clusters, otherwise forbidden_cluster.
	Cluster string `json:"cluster,omitempty"`
}

// JoinResponse is the response of POST /v1/join: the client the agent has
// registered for the caller's key.
type JoinResponse struct {
	Name     string   `json:"name"`
	Clusters []string `json:"clusters"`
	// MaxSlots is the slot limit of the client (0: no limit of its own).
	MaxSlots int `json:"max_slots"`
}
