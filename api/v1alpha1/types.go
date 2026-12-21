package v1alpha1

import (
	"encoding/json"

	"github.com/ifZenElse-team/watari/internal/apigroup"
)

// API names.
const (
	Group     = apigroup.Group
	Version   = "v1alpha1"
	Kind      = "Egress"
	ListKind  = "EgressList"
	Plural    = "egresses"
	Singular  = "egress"
	ShortName = "eg"
)

// APIVersion is "<group>/v1alpha1".
const APIVersion = Group + "/" + Version

// Egress is the cluster's way out to the internet through AmneziaWG VPN
// servers: proxy instances (HTTP and SOCKS5) with in-process tunnels and a
// controller, which the operator creates and runs from this object.
type Egress struct {
	APIVersion string        `json:"apiVersion,omitempty"`
	Kind       string        `json:"kind,omitempty"`
	Metadata   ObjectMeta    `json:"metadata"`
	Spec       EgressSpec    `json:"spec"`
	Status     *EgressStatus `json:"status,omitempty"`
}

// EgressList is a list of Egress objects (an API response).
type EgressList struct {
	Metadata struct {
		ResourceVersion string `json:"resourceVersion,omitempty"`
		// Continue: the token of the next page of a list read with a limit.
		Continue string `json:"continue,omitempty"`
	} `json:"metadata"`
	Items []Egress `json:"items"`
}

// ObjectMeta is the part of Kubernetes object metadata the operator needs.
type ObjectMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace,omitempty"`
	UID               string            `json:"uid,omitempty"`
	ResourceVersion   string            `json:"resourceVersion,omitempty"`
	Generation        int64             `json:"generation,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	Finalizers        []string          `json:"finalizers,omitempty"`
	CreationTimestamp string            `json:"creationTimestamp,omitempty"`
	DeletionTimestamp *string           `json:"deletionTimestamp,omitempty"`
}

// Duration is a duration in Go notation: 500ms, 30s, 5m, 1h30m.
type Duration string

// Object is an arbitrary Kubernetes object (tolerations, resources,
// securityContext, NetworkPolicyPeer...): the operator passes it on as is,
// and the API server checks its schema when it is applied.
type Object = json.RawMessage

// LocalObjectReference is a reference to an object in the same namespace.
type LocalObjectReference struct {
	Name string `json:"name" egress:"required;minLength=1;maxLength=253"`
}

// SecretKeyRef is a key of a Secret in the same namespace.
type SecretKeyRef struct {
	// Name of the Secret.
	Name string `json:"name" egress:"required;minLength=1;maxLength=253"`
	// Key in the Secret.
	Key string `json:"key" egress:"required;minLength=1;maxLength=253;pattern=^[-._a-zA-Z0-9]+$"`
}

// EgressSpec is the desired state.
type EgressSpec struct {
	// Image of the instances and the controller. Not set: the operator's own image of the same version.
	Image ImageSpec `json:"image,omitempty"`
	// Secrets for pulling the image (imagePullSecrets of the instance and controller pods).
	ImagePullSecrets []LocalObjectReference `json:"imagePullSecrets,omitempty" egress:"maxItems=8"`
	// Log level of the instances and the controller.
	LogLevel string `json:"logLevel,omitempty" egress:"enum=debug|info|warn|error;default=\"info\""`
	// Language of human-readable texts of the instances and the controller: /status and /check when a request does not ask for a language, the web UI default, Telegram notifications. Empty: the operator's language (chart value lang). Logs are always in English.
	Language string `json:"language,omitempty" egress:"enum=en|ru"`
	// Proxy instances: count, placement, resources.
	Copies CopiesSpec `json:"copies,omitempty"`
	// Upstream servers (AmneziaWG VPN servers). Each client connection goes out through any healthy one.
	Servers []ServerSpec `json:"servers" egress:"required;minItems=1;maxItems=16;listMapKey=name"`
	// Tunnels: DNS on the far side, MTU, key files (for keySource: file).
	Tunnels TunnelsSpec `json:"tunnels,omitempty"`
	// Connection to the bannin agents on the VPN servers (keySource: managed); every field has a default.
	Peers *PeersSpec `json:"peers,omitempty"`
	// Tunnel health checks: HTTPS requests through each tunnel.
	Health HealthSpec `json:"health,omitempty"`
	// Detection of the actual exit of each tunnel (address and country).
	ExitDetection ExitDetectionSpec `json:"exitDetection,omitempty"`
	// Proxy: ports, client admission, destination restrictions, Service, NetworkPolicy.
	Proxy ProxySpec `json:"proxy,omitempty"`
	// Rollout of a new instance version: canary, promotion gate, then the rest one at a time.
	Rollout RolloutSpec `json:"rollout,omitempty"`
	// Notifications (optional): Telegram, queue, the controller alert.
	Notifications NotificationsSpec `json:"notifications,omitempty"`
	// Web UI of the controller (read-only).
	UI UISpec `json:"ui,omitempty"`
	// Metrics: a separate read-only port with Prometheus /metrics on the instances and the controller.
	Metrics MetricsSpec `json:"metrics,omitempty"`
	// Controller (Deployment): number of replicas, resources, placement, polling intervals.
	Controller ControllerSpec `json:"controller,omitempty"`
	// What to do when the object is deleted.
	Deletion DeletionSpec `json:"deletion,omitempty"`
}

// ImageSpec is an image.
type ImageSpec struct {
	// Image repository (registry/path/name). Empty: the repository of the operator image.
	Repository string `json:"repository,omitempty" egress:"maxLength=512"`
	// Tag. Not set: the tag of the operator image (if the repository is not set either).
	Tag string `json:"tag,omitempty" egress:"maxLength=128;pattern=^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$"`
	// Digest (sha256:...); when set, the image is pulled by digest.
	Digest string `json:"digest,omitempty" egress:"pattern=^sha256:[a-f0-9]{64}$"`
	// imagePullPolicy of the pods.
	PullPolicy string `json:"pullPolicy,omitempty" egress:"enum=Always|IfNotPresent|Never;default=\"IfNotPresent\""`
}

// CopiesSpec describes the proxy instances.
type CopiesSpec struct {
	// fixed: exactly count instances (StatefulSet); daemonset: one instance on every eligible node (DaemonSet).
	Mode string `json:"mode,omitempty" egress:"enum=fixed|daemonset;default=\"fixed\""`
	// Number of instances in fixed mode.
	Count int32 `json:"count,omitempty" egress:"min=1;max=64;default=3"`
	// At least this many instances (fixed: lower bound of count; daemonset: fewer eligible nodes is a warning).
	Min int32 `json:"min,omitempty" egress:"min=1;max=64;default=1"`
	// false: dry run; the controller only shows what it would do with the number of instances and the mode.
	Manage *bool `json:"manage,omitempty" egress:"default=true"`
	// Fixed: no more instances than nodes can take (one instance per node).
	RespectCapacity *bool `json:"respectCapacity,omitempty" egress:"default=true"`
	// Labels of eligible nodes (nodeSelector of the instances).
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// tolerations of the instance pods.
	Tolerations []Object `json:"tolerations,omitempty" egress:"preserve;maxItems=32"`
	// resources of the instance container. Not set: requests 50m CPU and 64Mi memory, memory limit 256Mi.
	Resources Object `json:"resources,omitempty" egress:"preserve"`
	// priorityClassName of the instance pods.
	PriorityClassName string `json:"priorityClassName,omitempty" egress:"maxLength=253"`
	// Additional labels of the instance pods.
	PodLabels map[string]string `json:"podLabels,omitempty"`
	// Additional annotations of the instance pods.
	PodAnnotations map[string]string `json:"podAnnotations,omitempty"`
	// Pod securityContext. Not set: strict; non-root (65534), seccomp RuntimeDefault.
	PodSecurityContext Object `json:"podSecurityContext,omitempty" egress:"preserve"`
	// Container securityContext. Not set: strict; no privilege escalation, read-only root filesystem, all capabilities dropped.
	SecurityContext Object `json:"securityContext,omitempty" egress:"preserve"`
	// terminationGracePeriodSeconds. The instances let open connections run for this minus the preStop sleep (5s) and a 5s margin, at least 25s.
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty" egress:"min=1;max=600;default=35"`
	// minReadySeconds: an instance counts as updated after being ready continuously for this many seconds.
	MinReadySeconds int32 `json:"minReadySeconds,omitempty" egress:"min=0;max=3600;default=60"`
	// At most one change of the number of instances per this interval: it damps changes nobody asked for one by one (node capacity, the further steps of a scale-down); an edit of count is acted on at once.
	ChangeInterval Duration `json:"changeInterval,omitempty" egress:"duration;default=\"2m\""`
	// Time allowed for switching between fixed and daemonset mode; longer is degraded.
	SwitchGrace Duration `json:"switchGrace,omitempty" egress:"duration;default=\"20m\""`
	// Time allowed for a new instance to start and register (planned change).
	StartGrace Duration `json:"startGrace,omitempty" egress:"duration;default=\"3m\""`
	// How long an instance may wait for a node under maintenance.
	MaintenanceGrace Duration `json:"maintenanceGrace,omitempty" egress:"duration;default=\"30m\""`
}

// ServerSpec is an upstream server.
type ServerSpec struct {
	// Upstream name (in status, metrics, the slot at the agent).
	Name string `json:"name" egress:"required;pattern=^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$"`
	// AmneziaWG server address: name:port, address:port or just a name (the port then comes from the agent parameters or the key file).
	Endpoint string `json:"endpoint,omitempty" egress:"maxLength=261"`
	// Where the tunnel key comes from: managed, the key is generated in the instance and the controller registers the slot through the bannin agent; file, a file from the Secret tunnels.keysSecretName.
	KeySource string `json:"keySource,omitempty" egress:"enum=managed|file;default=\"managed\""`
	// Pinned public key of the server (base64, 32 bytes); required for managed: the instance rejects parameters with any other key.
	ServerPublicKey string `json:"serverPublicKey,omitempty" egress:"pattern=^[A-Za-z0-9+/]{42}[AEIMQUYcgkosw048]=$"`
	// The bannin agent on this server (needed for managed).
	Agent *AgentSpec `json:"agent,omitempty"`
	// Human-readable server name.
	Title string `json:"title,omitempty" egress:"maxLength=64"`
	// Hosting provider (for people).
	Hosting string `json:"hosting,omitempty" egress:"maxLength=64"`
	// City (for people).
	City string `json:"city,omitempty" egress:"maxLength=64"`
	// Expected exit country (ISO 3166-1 alpha-2); compared with the actual one.
	Country string `json:"country,omitempty" egress:"pattern=^[A-Z]{2}$"`
}

// AgentSpec is the bannin agent of a server.
type AgentSpec struct {
	// Agent address: https://host:port.
	URL string `json:"url" egress:"required;maxLength=512;pattern=^https://"`
	// Name in the agent certificate for verification against the CA (peers.caSecretRef); empty: the host from url.
	ServerName string `json:"serverName,omitempty" egress:"maxLength=253"`
	// Fingerprints of the agent public key (sha256:..., output of `bannin keygen` / `bannin fingerprint`); several while a key is being replaced.
	Pins []string `json:"pins,omitempty" egress:"maxItems=4"`
	// Secret with a one-time join token of this agent (`bannin token create` on the server). When the agent does not know the controller's key, the controller presents the token and the agent registers the key by itself; the result is in status.servers[].agentJoin and in the events AgentJoined / AgentJoinFailed. A refused token is not presented again until the value in the Secret changes. The Secret may appear later and may be deleted once the agent is joined.
	JoinTokenSecretRef *JoinTokenSecretRef `json:"joinTokenSecretRef,omitempty"`
}

// JoinTokenSecretRef is the key of a Secret (in the same namespace) that holds a join token.
type JoinTokenSecretRef struct {
	// Name of the Secret.
	Name string `json:"name" egress:"required;minLength=1;maxLength=253"`
	// Key in the Secret.
	Key string `json:"key,omitempty" egress:"minLength=1;maxLength=253;pattern=^[-._a-zA-Z0-9]+$;default=\"token\""`
}

// TunnelsSpec describes the tunnels.
type TunnelsSpec struct {
	// DNS servers on the far side of the tunnel (addresses). Empty: 1.1.1.1 and 1.0.0.1 when a server is managed (see dnsFromServer); with key files only, the DNS line of the key file, otherwise 1.1.1.1 and 1.0.0.1.
	DNS []string `json:"dns,omitempty" egress:"maxItems=4"`
	// true: with dns empty, managed tunnels use the DNS servers the bannin agent reports (its server.dns). The instance then takes them from the parameters delivered to its service port, which has no authentication: turn this on only with the NetworkPolicy of the object in force. Ignored when dns is set.
	DNSFromServer bool `json:"dnsFromServer,omitempty"`
	// Tunnel MTU; 0: from the parameters, or 1280.
	MTU int32 `json:"mtu,omitempty" egress:"min=0;max=9000"`
	// Secret with key files for keySource: file; keys "<instance>.<upstream>.conf" (raw AmneziaVPN export).
	KeysSecretName string `json:"keysSecretName,omitempty" egress:"maxLength=253"`
	// How often to re-resolve server names.
	EndpointResolveInterval Duration `json:"endpointResolveInterval,omitempty" egress:"duration;default=\"5m\""`
}

// PeersSpec is the controller's connection to the bannin agents.
type PeersSpec struct {
	// Cluster in the slot name at the agent ("<cluster>/<instance>"); the agent config must allow it for the controller's client (clients[].clusters). Empty: the operator derives it: "<namespace>-<name>" of this object and at the end a 6-character identifier of this Kubernetes cluster, for example "watari-watari-3fa9c1"; with the operator option clusterName: "<clusterName>-<namespace>-<name>" instead. A default longer than 40 characters is not shortened: the object is not applied (reason InvalidSpec) until this field is set. An object that holds a default keeps it when the operator's permission to read the identifier changes. The value in use is in status.peers.cluster. Egress objects that share an agent must use different clusters: the operator does not apply an object whose cluster is already used by another Egress with a common agent (condition Reconciled, reason PeersClusterConflict). Several Kubernetes clusters on one agent: the operator only sees its own cluster; the defaults differ by the identifier or by clusterName, explicit values must be chosen different.
	Cluster string `json:"cluster,omitempty" egress:"pattern=^[a-z0-9-]{1,40}$"`
	// Secret (kubernetes.io/tls: tls.crt, tls.key) with the controller's client key pair. Empty: the operator creates a self-signed pair in the Secret <name>-peers-client; its fingerprint is in status.peers.clientKeyFingerprint (register it with the agent).
	ClientSecretName string `json:"clientSecretName,omitempty" egress:"maxLength=253"`
	// CA used to verify the agents (unless they are verified by the agent.pins fingerprints).
	CASecretRef *SecretKeyRef `json:"caSecretRef,omitempty"`
	// Slot reconciliation interval.
	Interval Duration `json:"interval,omitempty" egress:"duration;default=\"30s\""`
	// Slot lease renewal interval.
	RenewInterval Duration `json:"renewInterval,omitempty" egress:"duration;default=\"1h\""`
	// An unused slot is deleted after this long.
	OrphanAfter Duration `json:"orphanAfter,omitempty" egress:"duration;default=\"30m\""`
	// A slot with a handshake more recent than this is not deleted.
	ActiveHandshake Duration `json:"activeHandshake,omitempty" egress:"duration;default=\"3m\""`
	// Waiting for registration longer than this is an account_pending issue.
	PendingGrace Duration `json:"pendingGrace,omitempty" egress:"duration;default=\"2m\""`
	// Timeout of a single request to an agent or an instance.
	RequestTimeout Duration `json:"requestTimeout,omitempty" egress:"duration;default=\"15s\""`
	// Human-readable slot label at the agent.
	Label string `json:"label,omitempty" egress:"maxLength=63"`
}

// HealthSpec describes the tunnel health checks.
type HealthSpec struct {
	// HTTPS probe URLs (through each tunnel); a tunnel is healthy if any of them answers. Neutral public URLs by default.
	Targets []string `json:"targets,omitempty" egress:"maxItems=8;default=[\"https://www.cloudflare.com/cdn-cgi/trace\",\"https://www.gstatic.com/generate_204\"]"`
	// Status codes that count as success; empty: any HTTP response.
	ExpectStatus []int32 `json:"expectStatus,omitempty" egress:"maxItems=16"`
	// Probe interval.
	Interval Duration `json:"interval,omitempty" egress:"duration;default=\"15s\""`
	// Timeout of a single probe request.
	Timeout Duration `json:"timeout,omitempty" egress:"duration;default=\"5s\""`
	// Consecutive failures before "unhealthy".
	Fall int32 `json:"fall,omitempty" egress:"min=1;max=10;default=2"`
	// Consecutive successes before "healthy".
	Rise int32 `json:"rise,omitempty" egress:"min=1;max=10;default=2"`
}

// ExitDetectionSpec describes the detection of the actual exit.
type ExitDetectionSpec struct {
	// Enabled.
	Enabled *bool `json:"enabled,omitempty" egress:"default=true"`
	// URL of a "where did this request come from" service.
	URL string `json:"url,omitempty" egress:"maxLength=512;default=\"https://www.cloudflare.com/cdn-cgi/trace\""`
	// Response format.
	Format string `json:"format,omitempty" egress:"enum=cloudflare-trace|plain-ip|json;default=\"cloudflare-trace\""`
	// Field names for format: json (ip, country, colo).
	JSONFields map[string]string `json:"jsonFields,omitempty"`
	// Interval.
	Interval Duration `json:"interval,omitempty" egress:"duration;default=\"5m\""`
}

// ProxySpec describes the proxy.
type ProxySpec struct {
	// HTTP proxy port (CONNECT and absolute URI).
	HTTPPort int32 `json:"httpPort,omitempty" egress:"min=1;max=65535;default=8888"`
	// SOCKS5 port; 0: disabled.
	SOCKS5Port *int32 `json:"socks5Port,omitempty" egress:"min=0;max=65535;default=1080"`
	// Limit of concurrent connections per instance.
	MaxConnections int32 `json:"maxConnections,omitempty" egress:"min=1;max=100000;default=1024"`
	// Timeout for connecting through a tunnel (DNS + TCP).
	ConnectTimeout Duration `json:"connectTimeout,omitempty" egress:"duration;default=\"5s\""`
	// Connection idle timeout: a tunnelled connection (CONNECT, SOCKS5) with no data, a keep-alive HTTP proxy connection between requests.
	IdleTimeout Duration `json:"idleTimeout,omitempty" egress:"duration;default=\"10m\""`
	// How long a plain HTTP request (not CONNECT) waits for the response headers of the destination; then the client gets 504. Not set or 0: no limit. A limit such as 60s ends requests to a destination that never answers, but a non-streaming request to an LLM API can wait minutes for its headers: set it above the slowest such request.
	ResponseHeaderTimeout Duration `json:"responseHeaderTimeout,omitempty" egress:"duration"`
	// Limit of concurrent connections of one client address per instance (an IPv6 /64 network is one client); over it the client gets HTTP 503 or a SOCKS5 failure reply. Not set or 0: no limit. About half of maxConnections keeps one client from taking the whole instance; leave it unset when the clients reach the proxy from one address (a NodePort or LoadBalancer Service that hides the client address, one busy client pod).
	MaxConnectionsPerClient *int32 `json:"maxConnectionsPerClient,omitempty" egress:"min=0;max=100000"`
	// Client networks allowed to use the proxy.
	AllowedClients []string `json:"allowedClients,omitempty" egress:"maxItems=64;default=[\"10.0.0.0/8\",\"172.16.0.0/12\",\"192.168.0.0/16\",\"fc00::/7\"]"`
	// Destination ports for CONNECT and SOCKS5.
	ConnectPorts []int32 `json:"connectPorts,omitempty" egress:"maxItems=64;default=[443,563]"`
	// Exceptions from the ban on private and special-purpose destination networks.
	AllowedDestinations []string `json:"allowedDestinations,omitempty" egress:"maxItems=64"`
	// Tunnel selection: round robin among healthy tunnels, or the lowest latency.
	Selection string `json:"selection,omitempty" egress:"enum=round_robin|least_latency;default=\"round_robin\""`
	// Proxy Service.
	Service ServiceSpec `json:"service,omitempty"`
	// Proxy NetworkPolicy (optional).
	NetworkPolicy NetworkPolicySpec `json:"networkPolicy,omitempty"`
}

// ServiceSpec is a Service.
type ServiceSpec struct {
	// Service type.
	Type string `json:"type,omitempty" egress:"enum=ClusterIP|NodePort|LoadBalancer;default=\"ClusterIP\""`
	// Service annotations.
	Annotations map[string]string `json:"annotations,omitempty"`
	// Service labels.
	Labels map[string]string `json:"labels,omitempty"`
}

// NetworkPolicySpec controls who may reach the proxy and the service ports.
type NetworkPolicySpec struct {
	// Create NetworkPolicies for the instances and the controller (yes by default): the proxy only from this Egress's own namespace (allowSameNamespace), from "from" and from this Egress's controller; the instances' service port only from the controller; the controller's service port only from its replicas and the operator namespace; the metrics port (metrics.enabled) only from metrics.from. Turn off only if the CNI does not support NetworkPolicy (the service ports are then open to every pod in the cluster).
	Enabled *bool `json:"enabled,omitempty" egress:"default=true"`
	// Who may reach the proxy besides this Egress's own namespace (NetworkPolicyPeer: namespaceSelector, podSelector, ipBlock). The peers are added to the own namespace (allowSameNamespace); they do not replace it.
	From []Object `json:"from,omitempty" egress:"preserve;maxItems=64"`
	// Pods of this Egress's own namespace may reach the proxy (yes by default). false: only the peers in "from" (and this Egress's controller).
	AllowSameNamespace *bool `json:"allowSameNamespace,omitempty" egress:"default=true"`
}

// RolloutSpec describes the rollout of a new version.
type RolloutSpec struct {
	// Gate after the canary: manual, wait for promotion; auto, continue by itself; otherwise the promoted version (tag, digest prefix of at least 12 characters, or template hash). The annotation <group>/promote on the object overrides this field.
	Promote string `json:"promote,omitempty" egress:"maxLength=128;default=\"manual\""`
	// How long the canary must stay healthy.
	Soak Duration `json:"soak,omitempty" egress:"duration;default=\"2m\""`
	// Pause before each next instance.
	Pause Duration `json:"pause,omitempty" egress:"duration;default=\"30s\""`
	// An instance that has not become healthy within this time stops the rollout.
	VerifyTimeout Duration `json:"verifyTimeout,omitempty" egress:"duration;default=\"10m\""`
	// Healthy instances required while the next one is recreated; 0: all the others.
	MinAvailable int32 `json:"minAvailable,omitempty" egress:"min=0;max=64"`
	// Which instance to update first; empty: the rule (highest ordinal / last by node name).
	Canary string `json:"canary,omitempty" egress:"maxLength=63"`
}

// NotificationsSpec describes the notifications.
type NotificationsSpec struct {
	// Language of the Telegram notifications of the instances and of the controller alert. Empty: spec.language.
	Language string `json:"language,omitempty" egress:"enum=en|ru"`
	// Telegram: instance notifications about upstreams and the controller alert.
	Telegram *TelegramSpec `json:"telegram,omitempty"`
	// Queue of the instance notifications.
	Queue QueueSpec `json:"queue,omitempty"`
}

// TelegramSpec is a Telegram bot.
type TelegramSpec struct {
	// Bot token: a Secret key.
	TokenSecretRef SecretKeyRef `json:"tokenSecretRef" egress:"required"`
	// Chat.
	ChatID string `json:"chatID" egress:"required;minLength=1;maxLength=64"`
	// Topic (message_thread_id); 0: no topic.
	ThreadID int64 `json:"threadID,omitempty"`
	// Prefix of every message (for example, the cluster name).
	Prefix string `json:"prefix,omitempty" egress:"maxLength=64"`
	// Delay before a message about a lost upstream.
	Hold Duration `json:"hold,omitempty" egress:"duration;default=\"45s\""`
	// At most one loss message per upstream per this interval.
	MinInterval Duration `json:"minInterval,omitempty" egress:"duration;default=\"10m\""`
	// Controller alert: no healthy tunnel on any instance for longer than alertHold.
	Alert *bool `json:"alert,omitempty" egress:"default=true"`
	// Delay of the alert.
	AlertHold Duration `json:"alertHold,omitempty" egress:"duration;default=\"60s\""`
	// Repeat of "still unavailable"; 0s: no repeats.
	AlertRepeat Duration `json:"alertRepeat,omitempty" egress:"duration;default=\"30m\""`
}

// QueueSpec is the queue of the instance notifications.
type QueueSpec struct {
	// memory: in the instance's memory (duplicates from several instances); redis: a shared queue with deduplication.
	Store string `json:"store,omitempty" egress:"enum=memory|redis;default=\"memory\""`
	// Redis (for store: redis).
	Redis *RedisSpec `json:"redis,omitempty"`
}

// RedisSpec is the Redis of the notification queue.
type RedisSpec struct {
	// Address host:port (or sentinelAddrs).
	Addr string `json:"addr,omitempty" egress:"maxLength=261"`
	// Sentinel addresses.
	SentinelAddrs []string `json:"sentinelAddrs,omitempty" egress:"maxItems=8"`
	// Sentinel master name.
	MasterName string `json:"masterName,omitempty" egress:"maxLength=128"`
	// User name.
	Username string `json:"username,omitempty" egress:"maxLength=128"`
	// Password: a Secret key.
	PasswordSecretRef *SecretKeyRef `json:"passwordSecretRef,omitempty"`
	// Database number.
	DB int32 `json:"db,omitempty" egress:"min=0;max=1024"`
	// Key prefix.
	KeyPrefix string `json:"keyPrefix,omitempty" egress:"maxLength=64"`
	// TLS to Redis and Sentinel. Not set: the connection is not encrypted (the password and the notification texts cross the cluster network in the clear).
	TLS *RedisTLSSpec `json:"tls,omitempty"`
}

// RedisTLSSpec is TLS to the Redis of the notification queue.
type RedisTLSSpec struct {
	// Use TLS (yes when the block is present).
	Enabled *bool `json:"enabled,omitempty" egress:"default=true"`
	// CA the server certificate is verified against: a Secret key (PEM). Empty: the system roots of the image.
	CASecretRef *SecretKeyRef `json:"caSecretRef,omitempty"`
	// Name expected in the server certificate. Empty: the host of addr (of each Sentinel address).
	ServerName string `json:"serverName,omitempty" egress:"maxLength=253"`
	// Do not verify the server certificate: encryption without authentication of the server. Off by default; for a test Redis only.
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
}

// UISpec is the controller's web UI.
type UISpec struct {
	// Enabled.
	Enabled bool `json:"enabled,omitempty"`
	// Password (plain or a bcrypt hash from `watari controller ui-password`): a Secret key; required when enabled.
	PasswordSecretRef *SecretKeyRef `json:"passwordSecretRef,omitempty"`
	// Session signing key (at least 32 bytes): a Secret key. Empty: the operator creates the Secret <name>-controller-ui-session.
	SessionSecretRef *SecretKeyRef `json:"sessionSecretRef,omitempty"`
	// Page title.
	Title string `json:"title,omitempty" egress:"maxLength=64"`
	// Session lifetime.
	SessionTTL Duration `json:"sessionTTL,omitempty" egress:"duration;default=\"12h\""`
	// Networks of reverse proxies trusted for X-Forwarded-For and X-Forwarded-Proto. Required behind an Ingress or Gateway that terminates TLS: without it the session cookie has no Secure attribute (unless secureCookies: always) and the login attempt limit counts every client as the proxy's address.
	TrustedProxies []string `json:"trustedProxies,omitempty" egress:"maxItems=16"`
	// Secure attribute of the UI cookies: auto, when the request is HTTPS according to a trusted proxy (trustedProxies); always, on every request (a login over plain HTTP, such as kubectl port-forward, then works only in browsers that treat localhost as secure); never.
	SecureCookies string `json:"secureCookies,omitempty" egress:"enum=auto|always|never;default=\"auto\""`
	// Service of the UI (<name>-controller-ui, port 8080).
	Service ServiceSpec `json:"service,omitempty"`
}

// MetricsSpec is the metrics port of the instances and the controller.
type MetricsSpec struct {
	// Serve Prometheus /metrics on a separate port (9091, container port "metrics") of the instance and controller pods. The port answers only GET /metrics; the service port with its other endpoints stays closed by the NetworkPolicies. Turning it on or off recreates the pods (the instances through the usual rollout).
	Enabled bool `json:"enabled,omitempty"`
	// Who may read the metrics port (NetworkPolicyPeer: namespaceSelector, podSelector, ipBlock). Empty: everyone who can reach the pods.
	From []Object `json:"from,omitempty" egress:"preserve;maxItems=64"`
	// Add the annotations prometheus.io/scrape, prometheus.io/port and prometheus.io/path to the instance and controller pods (when the metrics port is enabled).
	PodAnnotations *bool `json:"podAnnotations,omitempty" egress:"default=true"`
}

// ControllerSpec describes the controller.
type ControllerSpec struct {
	// Controller replicas (one leader; followers show the same state).
	Replicas int32 `json:"replicas,omitempty" egress:"min=1;max=5;default=2"`
	// Container resources. Not set: requests 10m CPU and 32Mi memory, memory limit 128Mi.
	Resources Object `json:"resources,omitempty" egress:"preserve"`
	// nodeSelector of the controller pods.
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// tolerations of the controller pods.
	Tolerations []Object `json:"tolerations,omitempty" egress:"preserve;maxItems=32"`
	// priorityClassName of the controller pods.
	PriorityClassName string `json:"priorityClassName,omitempty" egress:"maxLength=253"`
	// Instance polling interval.
	PollInterval Duration `json:"pollInterval,omitempty" egress:"duration;default=\"5s\""`
	// Discrepancy kinds that turn the verdict into degraded (for example, country_mismatch).
	DegradeOn []string `json:"degradeOn,omitempty" egress:"maxItems=16"`
}

// DeletionSpec describes the deletion of the object.
type DeletionSpec struct {
	// Release the instances' slots at the bannin agents before deletion (finalizer), and at the agent of a server removed from spec.servers.
	ReleaseSlots *bool `json:"releaseSlots,omitempty" egress:"default=true"`
	// How long to wait for the slots to be released; after that the object is deleted anyway (the agent lease releases the slots). A server removed from spec.servers is waited for as long, counted from its removal (status.peers.leaving[].since).
	Timeout Duration `json:"timeout,omitempty" egress:"duration;default=\"5m\""`
}
