# Glossary

One English word per concept, used the same way in the web UI, in
`/status` and `/check` texts, in notifications, in command output and in the
documentation. The Russian column is the wording used by the Russian
catalog and `*.ru.md` documents ([glossary.ru.md](glossary.ru.md)).

Some API field names predate this glossary and are kept for compatibility:
`spec.copies` of an `Egress` object configures **instances**, and the
`/status` contract says `instances`, `upstreams` and `servers`. Machine
values (verdicts, issue `kind` codes, `blocked_by`, states, phases,
Kubernetes condition and event reasons) are never translated.

| English | Russian | Meaning |
|---|---|---|
| instance | копия (egress), экземпляр | one egress proxy pod (`egress-0`); `/status` → `instances[]` |
| controller | контроллер (копий, состояния) | the process that polls instances, scales them, runs rollouts and talks to bannin agents |
| controller replica | копия контроллера | one of the controller pods (`/status` → `controller.replicas`) |
| leader / follower | ведущая / ведомая (копия контроллера) | the controller replica that acts (alert, agent changes) / the one that only mirrors |
| operator | оператор | the Kubernetes operator that renders everything from an `Egress` object |
| server, VPN server | сервер, VPN-сервер | an AmneziaWG server |
| upstream | выход | a server as configured for the instances (`upstreams[]`, `vpn-1`) |
| tunnel | туннель | one instance × one upstream |
| cell | ячейка | one tunnel in the instance × server table |
| exit, exit IP | фактический выход, адрес выхода | the public address and country seen from the internet through a tunnel |
| probe | проба | a health check through a tunnel |
| healthy / unhealthy | исправен / неисправен | probe state of a tunnel |
| failover | обход отказов, отказ | retrying a connection through another tunnel |
| verdict | вердикт | `ok`, `degraded`, `critical`, `unknown`, `empty` |
| issue, problem, note | проблема, замечание | `issues[]`: problems (degrade the verdict) and notes (do not) |
| selection | выборка | `/status?instance=&upstream=` |
| bannin agent, agent | агент bannin, агент | the slot agent on a VPN server |
| slot | место | an instance's peer on a server, held through a bannin agent |
| lease | аренда | how long an agent keeps a slot without renewal |
| join token | токен регистрации | a one-time secret issued on the VPN server (`bannin token create`): the cluster presents it and the agent registers the cluster's controller by itself |
| managed connection, managed key | управляемое подключение, управляемый ключ | `key_source: managed`: the key is born in the instance, the controller registers it |
| pinned keys | закреплённые ключи | trust by key fingerprint instead of a CA |
| fingerprint | отпечаток | SHA-256 of a public key |
| decommission | вывод из работы | releasing all of a cluster's slots and stopping registration |
| scaling | управление копиями | the controller keeping the number of instances (`scaling`) |
| mode `fixed` / `daemonset` | режим `fixed` / `daemonset` | a fixed count / one instance per node |
| capacity | ёмкость | how many instances the nodes can hold |
| rollout | выпуск версии | releasing a new version: canary, verification, promotion, the rest one by one |
| canary | пробная копия | the first instance updated in a rollout |
| promote, promotion | подтвердить выпуск, подтверждение выпуска | the manual (or automatic) go-ahead after the canary |
| awaiting promotion | ждёт подтверждения | rollout phase `waiting_promotion` |
| gate | ворота | the condition a rollout waits for |
| rolling update | выкатка | Kubernetes replacing pods of a StatefulSet/DaemonSet |
| planned change | плановое изменение | an expected, temporary change: an instance starting, updating or waiting for a node |
| under maintenance | на обслуживании | a node or instance taken out on purpose (cordon, a maintenance taint) |
| closed by a taint | закрыта по taint | a node that got a taint without maintenance markers: no new instances on it |
| control-plane node | нода control plane | a node with the control-plane role taint: not for instances, never "under maintenance" |
| requested (instances) | запрошено (копий) | the number asked for (`spec.copies.count`), as opposed to the number the nodes can take |
| reload | перечитывание | re-reading the config and key files without a restart |
| notification | оповещение | a Telegram message from an instance |
| alert | аварийное оповещение | the controller's Telegram message when the whole egress is down |
| web UI | веб-интерфейс | the read-only status pages of the controller |
| discrepancy | расхождение | instances disagree (exit, address, version) |
