# Security

## Supported versions

Security fixes are made in the latest release (from 1.8.0 on); release
candidates and earlier versions are not fixed. Please check that the issue
is still there in the latest release, if you can.

## Reporting a vulnerability

Report vulnerabilities **privately** through GitHub private vulnerability
reporting of this repository — this covers the operator, the controller,
the instances, the Helm chart and the bannin agent:

- the "Report a vulnerability" button on the repository's
  [Security tab](https://github.com/ifZenElse-team/watari/security), or
  directly <https://github.com/ifZenElse-team/watari/security/advisories/new>.

The report is visible only to you and the maintainers. **Do not** open a
public issue, pull request or discussion for a vulnerability, and do not
publish details before a fixed release is out.

Include, as far as you can:

- the affected version (`watari -version`, the chart version, `bannin
  version`) and how it is installed (chart values that matter, `watch.mode`,
  whether the NetworkPolicies and admission policies are in force; for the
  agent, `tls.mode`);
- a description of the issue and its impact;
- steps to reproduce or a proof of concept;
- logs or status output, with private keys, PSKs, tokens, passwords and
  other secrets removed;
- whether you would like to be credited.

What you can expect: the report is acknowledged in the advisory, the fix is
made in a release, and the advisory is published together with it,
crediting you if you wish. There are no fixed response times; please give
the maintainers reasonable time to fix the issue before disclosing it.

## Security model (summary)

Details: `docs/operator.md`, "Permissions and threat model", and
`docs/reference.md`, "Threat model of the parameters endpoint".

- **The proxies (8888, 1080) have no authentication.** Access is decided by
  the network: by default the operator creates a NetworkPolicy that admits
  to the proxy only pods of the object's namespace and of the namespaces
  listed in `spec.proxy.networkPolicy.from`; `proxy.allowedClients` is a
  second line of defence by address. Destinations in private and
  special-purpose networks are denied (except `allowedDestinations`).
- **The service ports (9090) of instances and the controller have no
  authentication** (`/status`, `/metrics`, and `PUT /v1/tunnels/{upstream}`
  on an instance). They are closed by the same NetworkPolicy: an instance
  accepts only its controller. Spoofing tunnel parameters does not divert
  traffic (the server key is pinned in the instance configuration). It can
  replace the far-side DNS of an upstream only where `tunnels.dns` is not
  set: the operator always sets it for managed servers unless
  `spec.tunnels.dnsFromServer: true`, and even then the controller delivers
  the agent's parameters again at its next check (it compares the DNS the
  instance reports); in a file-based installation set `tunnels.dns`
  yourself. What remains otherwise is denial of service. **Without a NetworkPolicy** (the CNI does
  not support it, or a file-based installation without one) these ports are
  reachable by every pod in the cluster — close them some other way.
  Prometheus does not need them: `spec.metrics.enabled` serves `/metrics`
  alone on a separate read-only port (9091), opened to `spec.metrics.from`.
- **The controller replicas do not authenticate each other.** The leader is
  the replica with the lowest address behind the headless Service that
  answers `/healthz`, and the NetworkPolicies tell the controller by its pod
  labels. Whoever can create a pod in the namespace of an Egress can give
  it the controller's labels, pose as the leader (the real replicas stop
  renewing slots at the VPN servers, delivering parameters and alerting)
  and reach the service port of the instances: denial of service, no
  diversion of traffic and no access to keys by this alone. Keep an Egress
  in a namespace where only its administrators create pods.
- **The web UI** is read-only with password login, and itself listens on
  **HTTP**: expose it only through an Ingress/Gateway with TLS, and list
  that proxy in `ui.trusted_proxies` (`spec.ui.trustedProxies`): otherwise
  the session cookie has no `Secure` attribute (`ui.secure_cookies: always`
  forces it) and the login attempt limit sees every client as the proxy's
  one address. A logout is passed to the other controller replica (signed
  with the session key); a replica that was unreachable or started after the
  logout accepts a copied cookie until `session_ttl` — change the password
  to end all sessions at once. Store the
  password as a bcrypt hash (`watari controller ui-password`); a plain-text
  password in a Secret is accepted, but worse.
- **Secrets** come only from files mounted from Secrets; they never reach
  the log, `/status`, metrics or error texts (tests check this). The private
  tunnel key of a managed upstream is born in the instance and never leaves
  it.
- **Write access to Egress objects is namespace-admin-equivalent.** Whoever
  may create or update an Egress chooses the image of the instance pods
  (`spec.image`) and which Secrets of the namespace are mounted into them
  (`spec.tunnels.keysSecretName` and the other Secret references), so they
  can read every Secret of that namespace. The operator refuses security
  contexts that would go beyond the namespace (`privileged`,
  `allowPrivilegeEscalation`, added capabilities, `procMount`, `Unconfined`
  profiles) unless the cluster administrator set
  `allowUnsafeSecurityContext`; enforce the rest with Pod Security Admission
  `restricted` on the namespaces that hold Egress objects. Details:
  [Who may create and change Egress objects](docs/operator.md#who-may-create-and-change-egress-objects).
- **The operator** does not read Secrets (it only creates its own); its
  token allows creating workloads in the namespace — keep egress in a
  separate namespace. The controller can create DaemonSets — this is
  narrowed by the chart's ValidatingAdmissionPolicies
  (`admissionPolicy.enabled`, on by default; they only warn until
  `admissionPolicy.validationActions` is `[Deny]`).
- **A join token** (`servers[].agent.joinTokenSecretRef`) is a secret until
  the agent has used it: whoever holds it and can connect from the addresses
  it was issued for registers their own key as this cluster's client at the
  agent. It lives in a Secret, reaches the controller as a mounted file and
  never appears in the log, `/status`, the object status, events or metrics;
  the Secret can be deleted after the registration
  (`bannin/README.md`, "Registering a cluster with a join token").
- **Communication with bannin agents** uses mTLS (TLS 1.3); the agent is
  verified by a pinned key fingerprint or by a CA.
- **Telegram addresses** for sending the alert bypassing the proxy are set
  by the controller setting `alert.paths.fallback_addresses` (the default is
  addresses from Telegram's published networks); direct paths always verify
  the certificate.
