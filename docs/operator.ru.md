# Оператор watari

English: [operator.md](operator.md)

Оператор ставится в любой кластер одним `helm install` и ведёт объекты
собственного типа `Egress` (группа `watari.ifzenelse.space`, версия `v1alpha1`):
по каждому объекту он создаёт копии-прокси, контроллер копий и всё вокруг
них и приводит их к `spec`. Обязательных внешних зависимостей нет: ни
GitOps, ни хранилища секретов, ни cert-manager, ни Ingress, ни Redis, ни
Telegram — всё это необязательные интеграции.

Содержание: [Устройство](#устройство) · [Быстрый старт](#быстрый-старт) ·
[Раскладка и режимы наблюдения](#раскладка-и-режимы-наблюдения) ·
[Справочник Egress](#справочник-egress) · [Чарт](#чарт) ·
[Права и модель угроз](#права-и-модель-угроз) · [Эксплуатация](#эксплуатация) ·
[Переезд оператора в свой namespace](#переезд-оператора-в-свой-namespace) ·
[Миграция с файловой установки](#миграция-с-файловой-установки) ·
[Проектные решения](#проектные-решения) · [Языки](#языки) ·
[Сквозной прогон](#сквозной-прогон-k3d) · [Ограничения](#ограничения)

## Устройство

```
 kubectl apply ── Egress (любой namespace) ──► оператор (свой namespace watari-system:
                                                Deployment, 2 копии, ведущая — Lease)
                              │ server-side apply, ownerReferences, финализатор
                              ▼ всё ниже создаётся в namespace объекта Egress
   ┌──────── ConfigMap <имя>-config-<пок> ────► копии-прокси: StatefulSet <имя>
   │                                              (или DaemonSet <имя>-node — его ведёт контроллер)
   │                                              HTTP :8888, SOCKS5 :1080, туннели AmneziaWG внутри процесса
   ├──────── Service <имя>, <имя>-headless, PDB <имя>, NetworkPolicy <имя>-clients
   │
   └──────── ConfigMap <имя>-controller-config-<пок> ► контроллер копий: Deployment <имя>-controller
                                                  (тот же образ, `watari controller`)
                                                  число копий, DaemonSet, выпуск версии,
                                                  места на VPN-серверах, вердикт, /status, интерфейс
                                                          │ mTLS
                                                          ▼
                                                 агент bannin на каждом VPN-сервере
 оператор ◄── GET /status контроллера ── status объекта Egress (вердикт, копии, выпуск, условия)
```

- **Оператор** — тонкий: строит объекты из `spec` и применяет их
  (server-side apply, менеджер полей `egress-operator`), пишет `status`,
  снимает места при удалении. Секретов не читает. Живёт в своём namespace
  (по умолчанию `watari-system`) и ведёт объекты Egress в любых namespace,
  как CloudNativePG: всё нужное объекту создаётся рядом с ним
  ([Раскладка и режимы наблюдения](#раскладка-и-режимы-наблюдения)).
- **Контроллер копий** — тот же код, что в файловой установке (`egress
  controller`, `docs/reference.ru.md`): опрос копий, число копий и режим
  fixed/daemonset, выпуск версии с пробной копией и воротами, управляемые
  подключения у агентов bannin, вердикт, `/status`, `/check`, веб-интерфейс.
  Его конфигурацию оператор пишет в ConfigMap, контроллер перечитывает её на
  лету. По объекту — свой контроллер (свои поды): объекты независимы,
  поломка одного не задевает другие.
- **Копии** — прокси с туннелями AmneziaWG внутри процесса (без tun, без
  привилегий, без root); `docs/reference.ru.md`.
- **Агент bannin** на VPN-сервере заводит места копий по запросу контроллера
  (ключ туннеля рождается в копии и не покидает её).

Имена объектов для `Egress` с именем `X`:

| Объект | Имя | Кто ведёт |
|---|---|---|
| StatefulSet копий | `X` | оператор (шаблон), контроллер (`spec.replicas` через `scale`) |
| DaemonSet копий (режим daemonset) | `X-node` | контроллер (наследует владельца от StatefulSet) |
| ConfigMap копий / контроллера | `X-config-<пок>` / `X-controller-config-<пок>` | оператор; `<пок>` — поколение конфигурации сборки оператора ([Обновления и расхождение версий](#обновления-и-расхождение-версий)) |
| Service прокси / безголовый копий | `X` / `X-headless` | оператор |
| Deployment контроллера, его Service, безголовый | `X-controller`, `X-controller`, `X-controller-headless` | оператор |
| Service интерфейса | `X-controller-ui` | оператор (при `spec.ui.enabled`) |
| PDB копий / контроллера | `X` / `X-controller` | оператор |
| NetworkPolicy копий / контроллера | `X-clients` / `X-controller` | оператор (по умолчанию) |
| Secret клиентской пары peers | `X-peers-client` | оператор создаёт, если не задан `peers.clientSecretName`; удалённый создаётся заново в течение минуты (новая пара ключей, событие `ClientKeyGenerated`) |
| Secret ключа сессий интерфейса | `X-controller-ui-session` | оператор создаёт, если не задан `ui.sessionSecretRef`; удалённый создаётся заново в течение минуты |
| ServiceAccount контроллера и его RoleBinding к роли контроллера | `egress-controller-X` | оператор создаёт один раз (и не меняет) |

Все они — в namespace объекта Egress, у всех `ownerReferences` на него:
удалили объект — Kubernetes убирает всё. Единственный след объекта на
уровне кластера — строка его контроллера в ClusterRoleBinding чтения нод
из чарта (субъект `<namespace>/egress-controller-X`); оператор добавляет её
вместе с объектом и убирает, когда объекта не стало. Объекты с одинаковым
именем в разных namespace не мешают друг другу. Имя объекта — не длиннее
40 символов (правило CRD).

## Быстрый старт

Нужны кластер Kubernetes ≥ 1.30 и VPN-сервер AmneziaWG с агентом bannin
(агент — в его репозитории: `bannin keygen`, `bannin serve`).

```sh
# 1. Оператор в своём namespace (CRD ставится тем же чартом); он следит
#    за объектами Egress во всех namespace
helm install watari oci://ghcr.io/ifzenelse-team/charts/watari --version <версия> -n watari-system --create-namespace
# или из исходников; там у чарта адрес образа — заглушка
# registry.example.com/watari, поэтому образ называют явно:
#   helm install watari charts/watari -n watari-system --create-namespace \
#     --set image.repository=ghcr.io/ifzenelse-team/watari --set image.tag=v<версия>

# 2. Объект — в том namespace, где должен жить выход (здесь watari):
#    examples/minimal.yaml — подставить адрес сервера, его открытый ключ
#    (`awg show <интерфейс> public-key`) и отпечаток агента (`bannin fingerprint`)
kubectl create namespace watari
kubectl -n watari apply -f examples/minimal.yaml

# 3. Отпечаток клиента контроллера (оператор создал пару сам) и кластер мест
#    (spec.peers.cluster; по умолчанию его составляет оператор) — оба агенту:
kubectl -n watari get egress watari -o jsonpath='{.status.peers.clientKeyFingerprint} {.status.peers.cluster}{"\n"}'
# sha256:…  watari-3fa9c1
#    (хвост, здесь 3fa9c1, обозначает ваш кластер Kubernetes: у вас он другой — берите значение из статуса)
#    на VPN-сервере (от root), с двумя только что напечатанными значениями:
#      bannin client add -name my-cluster -key sha256:… -cluster watari-3fa9c1
#    (или вручную в конфиге агента: clients: [{name: my-cluster, public_key_sha256: ["sha256:…"], clusters: [watari-3fa9c1]}])

# 4. Готово, когда вердикт ok:
kubectl get egress -A
# NAMESPACE   NAME     VERDICT   READY   VERSION   ROLLOUT   AGE
# watari      watari   ok        2/2     v1.7.0    done      2m

# 5. Пользоваться: из подов разрешённых namespace (spec.proxy.networkPolicy.from)
curl -x http://watari.watari.svc:8888 https://example.com/
curl --socks5-hostname watari.watari.svc:1080 https://example.com/
```

Полное состояние — у контроллера копий (`docs/reference.ru.md`, «Контракт
`GET /status`»): `kubectl -n watari port-forward svc/watari-controller 9090`,
затем `http://127.0.0.1:9090/` (таблица) или `/status` (JSON). Служебный
порт контроллера закрыт для всех, кроме его копий и подов оператора
(NetworkPolicy): смотреть через `port-forward`, не из пода.

**Шаг 3 по токену регистрации.** Вместо того чтобы нести отпечаток на
сервер, администратор сервера может выпустить одноразовый токен регистрации,
и кластер зарегистрируется сам (`bannin/README.ru.md`, «Регистрация кластера
по токену регистрации»):

```sh
# на VPN-сервере (от root): кластер из status.peers.cluster (шаг 3: у вас хвост другой)
# и адрес, с которого приходит кластер
bannin token create -cluster watari-3fa9c1 -source 198.51.100.7/32
# bnj_5d0c2a9e41b7f3a8.Qm9…          (показывается один раз)

# в кластере: токен в Secret и ссылка на него в объекте
kubectl -n watari create secret generic vpn-1-join --from-literal=token='bnj_5d0c2a9e41b7f3a8.Qm9…'
kubectl -n watari patch egress watari --type=json -p \
  '[{"op":"add","path":"/spec/servers/0/agent/joinTokenSecretRef","value":{"name":"vpn-1-join"}}]'

kubectl -n watari get events --field-selector reason=AgentJoined
# … Normal  AgentJoined  watari/watari  сервер vpn-1: агент bannin зарегистрировал этот кластер по токену регистрации
```

Ссылку можно держать в манифесте с самого начала, а Secret создать позже.
Использованный токен ничего не делает: Secret можно удалить (ссылку можно
оставить).

## Раскладка и режимы наблюдения

Оператор ставится один раз, в свой namespace (`watari-system` в примерах),
и ведёт объекты `Egress` в других namespace. Для каждого объекта всё
создаётся **в namespace самого объекта**: копии, контроллер копий, Service,
ConfigMap, Secret, PDB, NetworkPolicy, ServiceAccount и RoleBinding
контроллера. Объекты в разных namespace (и несколько в одном) независимы.
Так устроены CloudNativePG и большинство операторов: права оператора и его
обновление отделены от рабочих нагрузок, а объекты создают команды —
владельцы своих namespace.

Какие объекты видит оператор — значение чарта `watch.mode`:

| `watch.mode` | Объекты | Права оператора | Что нужно для установки |
|---|---|---|---|
| `all` (по умолчанию) | во всех namespace | ClusterRole + ClusterRoleBinding | cluster-admin (ClusterRole, CRD) |
| `own` | только в namespace релиза | Role в namespace релиза | права в этом namespace; с `controllerNodeAccess: false` и `crds.enabled: false` — ни одного объекта уровня кластера (тогда в кластере мест по умолчанию нет идентификатора кластера: [Кластер мест peers](#несколько-объектов)) |
| `list` | в `watch.namespaces` | Role + RoleBinding в каждом из них (их создаёт чарт; namespace должны существовать) | права в этих namespace (+ права на кластер для объектов чтения нод и CRD, если их не выключить) |

В режимах `own` и `list` роль контроллера — тоже Role в каждом наблюдаемом
namespace, к ней оператор и привязывает контроллеры; объекты вне
наблюдаемых namespace не трогаются (ни status, ни финализатора). Свой
namespace оператор узнаёт из пода (`POD_NAMESPACE`, Downward API): там его
Lease, и NetworkPolicy контроллера каждого объекта пускает поды оператора
из этого namespace (`namespaceSelector` по `kubernetes.io/metadata.name` и
`podSelector` `app.kubernetes.io/name: egress-operator`), где бы объект ни
был.

На каждый объект Egress — один оператор: два релиза с пересекающимися
наблюдаемыми namespace стали бы спорить за одни объекты. Несколько
релизов в режимах `own`/`list` с непересекающимися namespace — можно (у
всех, кроме одного, `crds.enabled: false`, имена релизов разные).

## Справочник Egress

Схема с описаниями: `kubectl explain egress.spec --recursive`. Полный
пример со всеми полями — `examples/full.yaml`. Значения по умолчанию
применяет API-сервер (схема CRD) и оператор — одинаково.

### spec

| Поле | По умолчанию | Что |
|---|---|---|
| `image.repository`, `tag`, `digest`, `pullPolicy` | образ оператора, `IfNotPresent` | образ копий; другая версия — выпуск (пробная копия, ворота). Контроллер копий всегда на образе оператора |
| `imagePullSecrets[]` | — | Secret для скачивания образа (копии и контроллер) |
| `logLevel` | `info` | `debug`, `info`, `warn`, `error` |
| `language` | язык оператора (чарт: `lang`) | `en` или `ru`: язык текстов копий и контроллера (`/status`, `/check`, веб-интерфейс, оповещения); переносится в `language` обеих конфигураций. Запрос может попросить другой язык (`?lang=`, `Accept-Language`) |
| `copies.mode` | `fixed` | `fixed` — `count` копий (StatefulSet); `daemonset` — копия на каждой подходящей ноде |
| `copies.count`, `min` | `3`, `1` | число копий (fixed); нижняя граница |
| `copies.manage` | `true` | `false` — сухой режим: контроллер только показывает план |
| `copies.respectCapacity` | `true` | fixed: не больше копий, чем нод может их принять (одна копия на ноду) |
| `copies.nodeSelector`, `tolerations`, `priorityClassName`, `podLabels`, `podAnnotations` | — | размещение и метаданные подов копий |
| `copies.resources` | 50m/64Mi, предел памяти 256Mi | ресурсы контейнера копии |
| `copies.podSecurityContext`, `securityContext` | строгие | не root (65534), seccomp RuntimeDefault, только чтение корня, без capabilities |
| `copies.terminationGracePeriodSeconds`, `minReadySeconds` | `35`, `60` | |
| `copies.changeInterval`, `switchGrace`, `startGrace`, `maintenanceGrace` | `2m`, `20m`, `3m`, `30m` | сроки плановых изменений (`docs/reference.ru.md`, «Управление копиями») |
| `servers[]` (обязательно, 1…16, ключ — `name`) | | серверы-выходы |
| `servers[].name` | | `[a-z0-9-]`, до 32 |
| `servers[].endpoint` | | `имя:порт`, `адрес:порт` или только имя |
| `servers[].keySource` | `managed` | `managed` — ключ рождается в копии, место заводит контроллер; `file` — файл `<копия>.<выход>.conf` из Secret `tunnels.keysSecretName` |
| `servers[].serverPublicKey` | | закреплённый открытый ключ сервера; обязателен для `managed` |
| `servers[].agent.url`, `serverName`, `pins[]` | | агент bannin: `https://хост:порт`; отпечатки его ключа (или `peers.caSecretRef`) |
| `servers[].agent.joinTokenSecretRef`: `name`, `key` | `key`: `token` | Secret с одноразовым токеном регистрации агента (`bannin token create` на сервере). Когда агент не знает ключ контроллера, контроллер один раз предъявляет токен, и агент сам регистрирует ключ. Результат: `status.servers[].agentJoin` (`joined` / `failed`, с `agentJoinMessage`), события `AgentJoined` (Normal) и `AgentJoinFailed` (Warning), проблема контроллера `agent_join_failed`. Токен, в котором отказано, не предъявляется снова, пока значение в Secret не изменится; про агент без токенов регистрации (старая версия или `tls.mode: ca`) говорится один раз. Secret монтирует в под контроллера kubelet (необязательный: может появиться позже и быть удалён после регистрации; новое значение доходит до пода примерно за минуту) — ни контроллер, ни оператор доступа к Secret не получают |
| `servers[].title`, `hosting`, `city`, `country` | | описание для людей; `country` — ожидаемая страна выхода |
| `tunnels.dns`, `mtu`, `endpointResolveInterval` | из параметров сервера, `0`, `5m` | |
| `tunnels.keysSecretName` | | Secret с файлами ключей; обязателен, если есть `keySource: file` |
| `peers.cluster` | `<имя>-<id>`, например `watari-3fa9c1` | кластер в имени места у агента (`[a-z0-9-]{1,40}`). Значение по умолчанию составляет оператор: имя объекта — `<namespace>-<имя>`, если namespace назван не так, как объект, — и идентификатор этого кластера Kubernetes из 6 знаков; с параметром оператора `clusterName` — `<clusterName>-<имя>`; объект, который уже держит прежнее значение по умолчанию, сохраняет его ([Кластер мест peers](#несколько-объектов), [Несколько кластеров Kubernetes на одном VPN-сервере](#несколько-кластеров-kubernetes-на-одном-vpn-сервере)). Действующее значение — `status.peers.cluster`. У Egress, работающих с одним агентом, — разное ([Несколько объектов](#несколько-объектов)). Сам `spec.peers` можно не писать: у всех полей есть значения по умолчанию |
| `peers.clientSecretName` | — | Secret `kubernetes.io/tls` с клиентской парой контроллера; пусто — оператор создаст самоподписанную (`X-peers-client`) |
| `peers.caSecretRef` | — | центр, которым проверяются агенты (вместо или вместе с `pins`) |
| `peers.interval`, `renewInterval`, `orphanAfter`, `activeHandshake`, `pendingGrace`, `requestTimeout`, `label` | `30s`, `1h`, `30m`, `3m`, `2m`, `15s`, — | `interval` — ещё и первый шаг отступа повторов после ошибки агента; для его предела (`retry_max` контроллера, 5 мин) поля здесь нет — см. [Повторы после сбоя агента](reference.ru.md#повторы-после-сбоя-агента) |
| `health.targets[]` | `https://www.cloudflare.com/cdn-cgi/trace`, `https://www.gstatic.com/generate_204` | проверка через каждый туннель; нейтральные публичные адреса двух независимых сетей |
| `health.expectStatus[]`, `interval`, `timeout`, `fall`, `rise` | любой, `15s`, `5s`, `2`, `2` | |
| `exitDetection.enabled`, `url`, `format`, `jsonFields`, `interval` | `true`, Cloudflare trace, `cloudflare-trace`, —, `5m` | фактический выход каждого туннеля |
| `proxy.httpPort`, `socks5Port` | `8888`, `1080` | `socks5Port: 0` — SOCKS5 выключен |
| `proxy.maxConnections`, `connectTimeout`, `idleTimeout` | `1024`, `5s`, `10m` | |
| `proxy.allowedClients[]` | частные сети RFC 1918 и `fc00::/7` | второй рубеж после NetworkPolicy |
| `proxy.connectPorts[]`, `allowedDestinations[]` | `[443, 563]`, — | |
| `proxy.selection` | `round_robin` | или `least_latency` |
| `proxy.service.type`, `annotations`, `labels` | `ClusterIP` | |
| `proxy.networkPolicy.enabled` | `true` | NetworkPolicy копий и контроллера (см. «Модель угроз») |
| `proxy.networkPolicy.from[]` | — (только свой namespace) | кто может ходить в прокси (NetworkPolicyPeer) |
| `rollout.promote` | `manual` | `manual`, `auto` или подтверждённая версия; аннотация `watari.ifzenelse.space/promote` важнее |
| `rollout.soak`, `pause`, `verifyTimeout`, `minAvailable`, `canary` | `2m`, `30s`, `10m`, `0`, — | `docs/reference.ru.md`, «Выпуск версии» |
| `notifications.telegram` | — | `tokenSecretRef`, `chatID`, `threadID`, `prefix`, `hold`, `minInterval`; `alert` (аварийное оповещение контроллера, `true`), `alertHold`, `alertRepeat` |
| `notifications.language` | `spec.language` | язык оповещений Telegram копий и аварийного оповещения контроллера; переносится в `notify.telegram.language` и `alert.language` |
| `notifications.queue.store`, `redis` | `memory` | `redis`: `addr` или `sentinelAddrs`+`masterName`, `username`, `passwordSecretRef`, `db`, `keyPrefix` |
| `ui.enabled`, `passwordSecretRef` | `false` | веб-интерфейс контроллера (только просмотр); пароль — открытый или хеш bcrypt |
| `ui.sessionSecretRef`, `title`, `sessionTTL`, `trustedProxies`, `service` | создаётся, имя объекта, `12h` | |
| `metrics.enabled` | `false` | `/metrics` для Prometheus у копий и контроллера на отдельном порту 9091 только для чтения (порт контейнера `metrics`); см. [Метрики](#метрики). Смена значения пересоздаёт поды (копии — выпуском версии) |
| `metrics.from[]` | — (все) | кто может читать порт метрик (NetworkPolicyPeer) |
| `metrics.podAnnotations` | `true` | добавить `prometheus.io/scrape`, `prometheus.io/port`, `prometheus.io/path` подам копий и контроллера |
| `controller.replicas` | `2` | копии контроллера (одна ведущая) |
| `controller.resources`, `nodeSelector`, `tolerations`, `priorityClassName` | 10m/32Mi, предел 128Mi | |
| `controller.pollInterval`, `degradeOn[]` | `5s`, — | |
| `deletion.releaseSlots`, `timeout` | `true`, `5m` | снять места у агентов перед удалением (финализатор) |

Правила CEL схемы (ошибка — сразу при `kubectl apply`): имя ≤ 40;
`managed` требует `serverPublicKey` и `agent`, а объект — `peers`; `file`
требует `tunnels.keysSecretName`; включённый интерфейс — `passwordSecretRef`;
`count ≥ min`; очередь `redis` — адрес. Сверх схемы оператор проверяет
отпечатки (`pins`) и то, что агент чем-то проверяется; построенные
конфигурации проходят те же разборы, что у копии и контроллера, — ошибка
видна в условии `Reconciled` (`InvalidSpec`), ничего не применяется.

### status

| Поле | Что |
|---|---|
| `observedGeneration` | generation, по которой построено состояние |
| `verdict`, `reason`, `message` | вердикт контроллера (`ok`, `degraded`, `critical`, `unknown`); причина — машинный код CamelCase (код проблемы контроллера: `NoHealthyTunnels`, `UpstreamDown`, `RolloutFailed`…), `message` — словами, на языке оператора |
| `changing` | идёт плановое изменение (выпуск, число копий, режим) |
| `copies.mode`, `desired`, `requested`, `total`, `ready`; `ready` (строка «2/3») | копии. `desired` — сколько контроллер держит сейчас, `requested` — сколько запрошено: `spec.copies.count` в режиме fixed, даже когда ноды принимают меньше (тогда `desired` меньше, а `CapacityLimited` — True); в режиме daemonset — то же, что `desired`. Строка `ready` — «готово/запрошено»: «3/4», пока готово меньше копий, чем запрошено |
| `version` | версия копий из шаблона |
| `rollout.phase`, `target`, `canary`, `updated`, `total`, `hint`, `message` | выпуск; `hint` — команда подтверждения |
| `servers[]`: `name`, `state`, `healthy`, `total`, `exitIP`, `exitCountry`, `agentReachable`, `agentJoin`, `agentJoinMessage` | выходы по всем копиям; `agentJoin` — что работающий контроллер видел по токену регистрации (`joined`, `failed`; пусто — не понадобился или ещё не предъявлен) |
| `peers.cluster`, `clientSecretName`, `clientKeyFingerprint`, `servers`, `serversReachable` | связь с агентами: кластер, выданный контроллеру (появляется после применения; не меняется, пока объект заблокирован), и отпечаток — оба прописать агенту |
| `controller.readyReplicas`, `statusURL`, `lastPollTime`, `pollError` | контроллер копий |
| `conditions[]` | `Reconciled` (объекты применены; `InvalidSpec`, `ApplyFailed`, `OwnedByOther`, `PeersClusterConflict`), `Ready` (вердикт ok), `Progressing` (`RolloutInProgress`, `RolloutWaitingPromotion`, `ChangeInProgress`, `Stable`), `Degraded`, `CapacityLimited` (`ScalingCapacity` — запрошено копий больше, чем помещается на нодах: выход работает меньшим числом; `CapacityFits`) |

`kubectl get egress` (`-A` — по всем namespace): VERDICT, READY, VERSION,
ROLLOUT, AGE; с `-o wide` — ещё MODE и REASON. READY — готовые копии из
запрошенного числа: при `spec.copies.count: 4` и трёх нодах, способных
принять копию, там `ok` и `3/4` (выход работает, одной копии негде встать;
причина — в условии `CapacityLimited`). События (`kubectl describe
egress`) — смена причины `Ready`/`Reconciled`/`CapacityLimited`, созданные Secret, принятые
объекты прежней установки, снятие мест при удалении; `reason` — тот же
машинный код. Готовые команды в `status.rollout.hint` и в событиях — с
namespace объекта (`kubectl -n <ns> …`).

### Несколько объектов

Объекты независимы (свои копии, контроллер, ServiceAccount, имена) — в
одном namespace или в разных; два объекта с одним именем в разных
namespace не мешают друг другу (на уровне кластера — только субъект
`<namespace>/egress-controller-<имя>` в привязке чтения нод). Ограничения:
имена производных объектов не должны совпадать с чужими (тогда
`OwnedByOther`, ничего не трогается); объект, принявший прежнюю установку
с широким селектором (`app.kubernetes.io/name: egress`), должен быть в
своём namespace один.

**Кластер мест peers.** Контроллер считает своими все места своего
кластера у агента: незнакомые удаляет (через `peers.orphanAfter`), а при
удалении объекта — все. Два объекта с одинаковым `peers.cluster` у общего
агента удаляли бы места друг друга; в режиме daemonset у них даже имена
мест совпадают (`<кластер>/<нода>`). Поэтому:

- `peers.cluster` по умолчанию оператор составляет так, чтобы он различался
  и у объектов одного кластера Kubernetes, и у разных кластеров Kubernetes —
  см. «Значение по умолчанию» ниже (единственные совпадения внутри одного
  кластера вроде `a-b`/`c` и `a`/`b-c` ловит проверка ниже);
- оператор сверяет каждый объект с управляемыми серверами с остальными
  видимыми объектами Egress: одинаковый кластер **и** общий агент (тот же
  адрес агента — хост и порт, без учёта регистра — или тот же закреплённый
  ключ сервера). Кластер остаётся за объектом, который его уже держит (его
  контроллеру он выдан: `status.peers.cluster`); если держат оба или никто —
  за более старым (время создания, затем namespace/имя). Второй получает
  `Reconciled=False` с причиной `PeersClusterConflict`, сообщение с именем
  другого объекта, кластером и агентом, событие — и **из него ничего не
  применяется**: ни клиентской пары, ни контроллера, ни мест; первый не
  страдает. Если у заблокированного объекта контроллер уже был (кластер
  поменяли на занятый), тот продолжает работать с прежним кластером.
  Исправить: другой `spec.peers.cluster` (и разрешить его агенту) или убрать
  общий сервер;
- удаление заблокированного объекта ничего не снимает (кластера у него не
  было); объект снимает места только кластера из своего
  `status.peers.cluster`.

Оператор видит только объекты своего кластера Kubernetes (и только
наблюдаемых namespace); о нескольких кластерах Kubernetes у одного агента —
следующий раздел.

**Значение по умолчанию** у объекта без `spec.peers.cluster` (явное значение
всегда берётся как есть):

| | Значение по умолчанию | Пример: объект `watari` в namespace `watari` / в `team-a` |
|---|---|---|
| без `clusterName` (как в чарте по умолчанию) | `<основа>-<id>` | `watari-3fa9c1` / `team-a-watari-3fa9c1` |
| параметр оператора `clusterName: east` | `<clusterName>-<основа>` | `east-watari` / `east-team-a-watari` |
| без `clusterName`, и читать идентификатор оператору нельзя | `<основа>` | `watari` / `team-a-watari` |

- `<основа>` — имя объекта, если его namespace назван так же (`watari` в
  `watari` даёт `watari`, а не `watari-watari`), иначе `<namespace>-<имя>`;
  строчные буквы, точки имени становятся дефисами;
- `<id>` — короткий идентификатор кластера Kubernetes: первые 6
  шестнадцатеричных знаков UID его namespace `kube-system`. Он не меняется,
  пока кластер жив, и у разных кластеров разный, поэтому две установки, в
  которых всё оставлено по умолчанию (объект `watari` в namespace `watari`),
  не попросят у одного VPN-сервера одно и то же значение. Оператор читает
  его один раз при запуске (неудачное чтение повторяется; пока идентификатор
  неизвестен, к объектам со значением по умолчанию ничего не применяется).
  Вычислять его не нужно: действующее значение — в `status.peers.cluster`,
  его и передают агенту;
- с `clusterName` идентификатора нет: кластер назвал администратор;
- `kube-system` оператор читает по праву уровня кластера на один этот
  объект ([Права](#права-и-модель-угроз)). В `watch.mode: own` и `list` с
  `controllerNodeAccess: false` чарт не создаёт объектов уровня кластера, и
  чтение запрещено: тогда значение по умолчанию — одна `<основа>`, оператор
  один раз пишет об этом в журнал («no cluster identifier»), а разделять
  кластеры Kubernetes остаётся через `clusterName` или `spec.peers.cluster`;
- значение длиннее 40 символов сокращается в части `<основа>`, в её конце
  появляется хэш; `clusterName` и `<id>` сохраняются всегда
  (`a-very-long-namespace-na-1b2c3d-3fa9c1`).

**Существующая установка сохраняет своё значение.** До 1.8.0 значением по
умолчанию было `<namespace>-<имя>` (`watari-watari`, `team-a-watari`).
Объект, у которого в `status.peers.cluster` уже стоит это значение,
сохраняет его после обновления и после каждого перезапуска оператора — у
агентов ничего не меняется, делать ничего не нужно. То же — со значением,
выданным без идентификатора, если право читать его появилось позже, и со
значением с идентификатором, если это право позже отняли. Новое
значение по умолчанию получают только объекты, которым кластер выдаётся
впервые. Значение меняется, когда вы об этом просите: через
`spec.peers.cluster` или через `clusterName` (тогда каждое значение по
умолчанию становится `<clusterName>-<основа>`, заодно уходит удвоенное имя:
`watari-watari` превращается в `east-watari`) — в обоих случаях по порядку
из «Задать `clusterName` на работающей установке» ниже. Чтобы перевести
объект с прежнего значения по умолчанию на новое, не называя кластер,
запишите новое значение в `spec.peers.cluster` по тому же порядку.

### Несколько кластеров Kubernetes на одном VPN-сервере

Два и более кластера Kubernetes, каждый со своим оператором, могут работать
с одним VPN-сервером (одним агентом bannin). В одном кластере Kubernetes
ничто не знает о другом, поэтому разделение настраивается руками, в трёх
местах.

**1. Разные кластеры мест.** Проверка `PeersClusterConflict` другой кластер
Kubernetes не видит, поэтому различаться должны сами значения:

- если ничего не задано, они уже различаются: значение по умолчанию
  заканчивается идентификатором кластера Kubernetes (`watari-3fa9c1` здесь,
  `watari-0b77e4` там; [Кластер мест peers](#несколько-объектов)). Не так в
  трёх случаях: объекты, сохранившие значение по умолчанию выпусков до 1.8.0
  (`watari-watari` и там, и там); оператор, которому нельзя читать
  идентификатор (`watch.mode: own` или `list` с `controllerNodeAccess:
  false`); явные `spec.peers.cluster`, выбранные одинаковыми;
- чтобы значения читались, дайте каждому оператору имя его кластера
  Kubernetes: значение чарта `clusterName` (флаг `-cluster-name`, переменная
  `EGRESS_CLUSTER_NAME`; `[a-z0-9-]{1,20}`, с другим значением оператор не
  запускается). Значение по умолчанию становится `<clusterName>-<имя>` —
  `east-watari` и `west-watari` (`<clusterName>-<namespace>-<имя>`, если
  namespace назван не так, как объект) — строчные буквы, точки в дефисы,
  значение длиннее 40 символов сокращается с хэшем, имя кластера сохраняется
  всегда. Следить, чтобы имена были разными, — вам;
- либо задайте `spec.peers.cluster` в каждом объекте. Явное значение берётся
  как есть: ни `clusterName`, ни идентификатор к нему не добавляются.

Действующее значение всегда видно в `status.peers.cluster`. В примерах ниже
задан `clusterName`: `east` и `west`.

**2. У агента — по клиенту на кластер.** У каждого контроллера свой
клиентский ключ (`status.peers.clientKeyFingerprint`); у агента каждому —
своя запись в `clients` со своими `clusters` — `bannin client add` пишет её
отдельным файлом, по файлу на кластер. Конфиг, где одно значение
кластера записано у двух клиентов, агент не принимает — два контроллера
одного кластера удаляли бы места друг друга, — поэтому совпадение имён,
пропущенное на шаге 1 (в том числе `east` + `eu-watari` против `east-eu` +
`watari`), проявится ошибкой конфига у агента, а не потерянными туннелями.

**3. Предел мест на клиента.** `peers.max_slots` агента (32) — один предел
на всех: без остального один кластер может занять все места, а другой
получит `slot_limit`. `clients[].max_slots` ограничивает каждого клиента
отдельно. Сколько мест нужно клиенту на одном сервере — по каждому объекту
Egress этого кластера Kubernetes, который работает с сервером:

| | мест |
|---|---|
| режим `fixed` | `copies.count` (выпуск версии пересоздаёт поды под теми же именами: место остаётся, в нём заменяется ключ — лишних мест нет) |
| режим `daemonset` | по одному на подходящую ноду; учтите ноды, которые можете добавить |
| смена режима | какое-то время существуют оба набора: `count` + ноды (`docs/reference.ru.md`, «Места на VPN-серверах») |

Итого надёжный предел — наибольшее число копий плюс второй набор при смене
режима; сумма пределов должна укладываться в `peers.max_slots` и в свободные
адреса подсети сервера (каждое место занимает один адрес, рядом с записями
людей). Отказ в месте ничего не прерывает: новая копия не становится
исправной, остальные работают, в `issues[]` — `account_error` с
`slot_limit`.

На общем VPN-сервере — по команде на кластер, со значениями из его статуса
(`bannin/README.ru.md`, «Регистрация кластера»); агент сначала проверяет
весь конфиг, а новый файл применяет сам в течение 10 с:

```sh
# в кластере east: kubectl -n watari get egress watari -o jsonpath='{.status.peers.clientKeyFingerprint} {.status.peers.cluster}'
bannin client add -name east -key sha256:… -cluster east-watari -max-slots 12
bannin client add -name west -key sha256:… -cluster west-watari -max-slots 12
bannin client list
```

Или по токенам регистрации — с кластеров на сервер ничего не переносится;
каждый кластер получает свой токен со своим кластером мест, пределом и
адресом и кладёт его в Secret из `servers[].agent.joinTokenSecretRef`:

```sh
bannin token create -name east -cluster east-watari -max-slots 12 -source 198.51.100.7/32
bannin token create -name west -cluster west-watari -max-slots 12 -source 203.0.113.9/32
bannin token list
```

Токен регистрирует ровно тот кластер, что в нём записан: контроллер с другим
кластером мест получит `forbidden_cluster`, а токен останется
неиспользованным.

То же в виде YAML — это команды и запишут в
`/etc/bannin/clients.d/east.yaml` и `west.yaml`; можно держать и в основном
конфиге:

```yaml
# конфиг агента на общем VPN-сервере (bannin/README.ru.md)
peers:
  max_slots: 32
clients:
  - name: east
    public_key_sha256: ["sha256:…"]      # status.peers.clientKeyFingerprint в кластере east
    clusters: [east-watari]       # status.peers.cluster в кластере east
    max_slots: 12
  - name: west
    public_key_sha256: ["sha256:…"]
    clusters: [west-watari]
    max_slots: 12
```

**Задать `clusterName` на работающей установке** — значит поменять желаемый
кластер мест каждого объекта без `spec.peers.cluster`, включая те, что
сохранили значение по умолчанию прежнего выпуска (`watari-watari` становится
`east-watari`, `watari-3fa9c1` — тоже `east-watari`): для оператора это то
же, что правка `spec.peers.cluster` каждого из них (та же проверка
конфликта, контроллер получает новый кластер в конфиге и перезапускается,
`status.peers.cluster` меняется следом; объект, удаляемый в это время,
по-прежнему снимает места того кластера, который держит). Объекты с явным
`spec.peers.cluster` не затрагиваются. Порядок:

1. у каждого агента добавьте новое значение рядом со старым в `clusters`
   того же клиента (`clusters: [watari-3fa9c1, east-watari]`, где первое —
   нынешний `status.peers.cluster`; для
   клиента, зарегистрированного командой: `bannin client add -update -name
   east -key sha256:… -cluster watari-3fa9c1 -cluster east-watari`) —
   до изменения, иначе контроллер получит `forbidden_cluster`;
2. задайте `clusterName` (`helm upgrade`); проверьте `status.peers.cluster`;
3. места заводятся заново под новыми именами, и сначала должны уйти старые:
   ключи у копий прежние, а ключ, который ещё лежит в другом месте, агент не
   принимает (`public_key_in_use` в `issues[]`). Старые места больше никто
   не продлевает, поэтому агент удалит их по окончании аренды (24 ч), и
   тогда контроллер зарегистрирует новые. Чтобы сделать это в выбранное
   время, на VPN-сервере: `bannin delete -cluster watari-3fa9c1 -yes` —
   контроллер зарегистрирует новые места при следующей попытке. В любом
   случае туннели к этому серверу пересоздаются: делайте по одному серверу;
4. уберите старое значение из `clusters`.

**Когда кластер Kubernetes исчезает.** Удаление объекта Egress снимает его
места (финализатор). После кластера, исчезнувшего без этого, места остаются
у агента до конца аренды (`peers.lease_ttl`, 24 ч) и всё это время
учитываются в пределах. Освободить их сразу, на VPN-сервере:
`bannin client remove <имя> -delete-slots -yes` — места кластеров клиента,
затем его файл. Для клиента, записанного в основном конфиге: уберите его из
`clients`, затем `bannin delete -cluster <значение> -yes`
(`bannin list -cluster <значение>` покажет, что там есть).

## Чарт

`charts/watari`. Ставит: CRD (шаблоном, см. ниже), Deployment оператора
(2 копии, мягкая anti-affinity, PDB, пробы, строгий securityContext),
ServiceAccount и права оператора и контроллеров копий, Service метрик;
по флагам — ServiceMonitor, NetworkPolicy оператора,
ValidatingAdmissionPolicy, объект Egress, Ingress/HTTPRoute интерфейса.
`values.schema.json` проверяет значения.

| Значение | По умолчанию | Что |
|---|---|---|
| `image.repository`, `tag`, `digest`, `pullPolicy` | `registry.example.com/watari`, appVersion | образ оператора (он же — контроллера и копий по умолчанию). Адрес реестра — единственное место, меняется при публикации |
| `imagePullSecrets` | `[]` | |
| `replicaCount` | `2` | |
| `crds.enabled`, `crds.keep` | `true`, `true` | ставить CRD чартом; не удалять при `helm uninstall` |
| `watch.mode` | `all` | `all` — объекты Egress во всех namespace; `own` — только namespace релиза; `list` — namespace из `watch.namespaces` ([Раскладка и режимы наблюдения](#раскладка-и-режимы-наблюдения)) |
| `watch.namespaces` | `[]` | для `list`: namespace (должны существовать; namespace релиза сам не добавляется) |
| `clusterWide` | — | убран в 1.7.0: если задан, установка падает с объяснением (`true` → `watch.mode: all`, он по умолчанию; `false` → `watch.mode: own`) |
| `controllerNodeAccess` | `true` | чтение нод контроллерами (daemonset и ёмкость): ClusterRole чтения нод и ClusterRoleBinding, список субъектов которого ведёт оператор |
| `clusterName` | `""` | имя этого кластера Kubernetes, `[a-z0-9-]{1,20}` (`EGRESS_CLUSTER_NAME`): кластер мест по умолчанию — `<clusterName>-<имя>` (`<clusterName>-<namespace>-<имя>`, если namespace назван не так, как объект) вместо `<имя>-<id>` с идентификатором, который оператор читает из кластера. Для нескольких кластеров Kubernetes на одном VPN-сервере не обязателен (идентификаторы и так разные), зато значения читаются; на работающей установке меняет кластер мест объектов без `spec.peers.cluster` ([Несколько кластеров Kubernetes на одном VPN-сервере](#несколько-кластеров-kubernetes-на-одном-vpn-сервере)) |
| `lang`, `logLevel` | `en`, `info` | язык оператора (условия, события, `status.message`) и `spec.language` по умолчанию для объектов, где он не задан |
| `resources`, `nodeSelector`, `tolerations`, `affinity`, `priorityClassName`, `podAnnotations`, `podLabels` | 10m/32Mi, предел 128Mi | |
| `metrics.serviceMonitor.enabled`, `interval`, `labels` | `false` | нужен CRD Prometheus Operator |
| `networkPolicy.enabled`, `metricsFrom` | `false` | NetworkPolicy подов оператора |
| `admissionPolicy.enabled` | `false` | ValidatingAdmissionPolicy для контроллеров копий и оператора ([Политики допуска](#политики-допуска-необязательно)) |
| `egress.create`, `name`, `namespace`, `annotations`, `spec` | `false` | создать Egress из значений (в `egress.namespace`, по умолчанию — namespace релиза) |
| `uiIngress.*`, `uiHTTPRoute.*` | выключены | доступ к интерфейсу снаружи (только через TLS), в `egress.namespace` |

**CRD — шаблоном, а не в `crds/`.** Каталог `crds/` Helm ставит только
при первой установке и никогда не обновляет — новая версия схемы не
доехала бы до кластера с `helm upgrade`. Шаблон обновляется вместе с
чартом; аннотация `helm.sh/resource-policy: keep` (`crds.keep`) не даёт
`helm uninstall` удалить CRD (с ним удалились бы все объекты Egress и,
каскадом, их копии). Кто ведёт CRD сам (GitOps, `kubectl apply -f
deploy/crd/egresses.yaml`) — `crds.enabled: false`.

**Публикация.** На теге `vX.Y.Z` конвейер выпуска упаковывает чарт
(версия и appVersion — из тега) и кладёт его OCI-артефактом в реестр
проекта: `oci://ghcr.io/ifzenelse-team/charts/watari:X.Y.Z`; образ —
`ghcr.io/ifzenelse-team/watari:vX.Y.Z`.

## Права и модель угроз

Цена раскладки по умолчанию — у оператора есть права во всех namespace. Они
сведены к тому, что он делает; всё, что RBAC сузить не может, перечислено
ниже вместе с тем, что добавляют необязательные политики допуска.

### Оператор

`watch.mode: all` — ClusterRole `<релиз>-operator`; `own`/`list` — Role
`<релиз>-operator` в каждом наблюдаемом namespace. Правила одни и те же:

| Ресурс | Глаголы | Зачем |
|---|---|---|
| `egresses` | get, list, watch, patch | объекты; финализатор (merge patch) |
| `egresses/status`, `egresses/finalizers` | update | status; финализатор (нужен для ownerReferences с blockOwnerDeletion) |
| `configmaps` | get, create, patch, update, delete | конфигурации копий и контроллера. delete — конфигурации прежней версии оператора, когда их не читает ни один под (только свои: проверяется владелец) |
| `services`, `networkpolicies` | get, create, patch, update, delete | delete — Service интерфейса и NetworkPolicy, когда их выключили (только свои: проверяется владелец) |
| `statefulsets`, `deployments`, `poddisruptionbudgets` | get, create, patch, update | копии, контроллер, PDB. `update` (PUT) — только при приёме объекта прежней установки (замена целиком); остальное — server-side apply (`patch`). Удалять не может: убирает сборщик мусора |
| `secrets` | **create** | только создать: клиентскую пару peers и ключ сессий интерфейса. Читать секреты оператор не может — отпечаток пары сообщает контроллер |
| `events` | create | события по объектам |
| `serviceaccounts` | get, create | ServiceAccount контроллера `egress-controller-<имя>` (владелец — Egress) |
| `rolebindings` | get, create | его RoleBinding к роли контроллера. Ни update, ни delete: существующая привязка не меняется |
| `clusterroles` (`all`) / `roles` (`own`, `list`) | **bind** по имени | привязывать можно только роль контроллера `<релиз>-operator-controller`: привязку к любой другой роли, прав которой у оператора нет, API-сервер отклонит (проверка повышения прав RBAC) |

Плюс одно чтение уровня кластера — для идентификатора кластера в кластере
мест по умолчанию ([Кластер мест peers](#несколько-объектов)). В режиме
`all` оно входит в ClusterRole; в режимах `own`/`list` — в маленькую
ClusterRole `<релиз>-operator-nodes-binding` ниже, поэтому с
`controllerNodeAccess: false` у оператора его нет, и он работает без
идентификатора:

| Ресурс | Глаголы | Зачем |
|---|---|---|
| `namespaces` | get **по имени** (`kube-system`) | UID этого одного объекта Namespace обозначает кластер Kubernetes. Ни list, ни других namespace, ничего внутри namespace |

Плюс при `controllerNodeAccess` (в режимах `own`/`list` — отдельной
маленькой ClusterRole `<релиз>-operator-nodes-binding`):

| Ресурс | Глаголы | Зачем |
|---|---|---|
| `clusterrolebindings` | get, update **по имени** (`<релиз>-operator-controller-nodes`) | держать субъекты привязки чтения нод равными контроллерам видимых объектов |
| `clusterroles` | **bind** по имени (`<релиз>-operator-controller-nodes`) | нужно, чтобы менять субъекты этой привязки; только роль чтения нод |

И в namespace релиза: `leases` — create; get, update по имени (выбор
ведущей копии).

Чего оператор **не может** (проверено `kubectl auth can-i
--as=system:serviceaccount:watari-system:watari-operator` в сквозном
прогоне, режим `all`): читать и перечислять Secret (`get`/`list secrets` —
нет); создавать поды и `pods/exec`; читать поды; удалять Deployment и
StatefulSet; создавать, менять и удалять Role и ClusterRole; менять и
удалять RoleBinding; создавать ClusterRoleBinding и менять какие-либо,
кроме своей привязки чтения нод; привязывать `admin`, `cluster-admin` и
любые роли, кроме двух названных; `escalate`; выпускать токены
ServiceAccount (`serviceaccounts/token`); impersonate; читать ноды;
создавать и удалять namespace.

Чего RBAC **не может** сузить: имена объектов задают пользователи (имена
Egress), поэтому `resourceNames` невозможен ни для чего, кроме Lease,
привязки чтения нод и привязываемых ролей (при `create` авторизация имени
даже не знает); RBAC не смотрит на метки, владельцев и содержимое объектов.
Права на CRD оператору не нужны — CRD ставит чарт.

### Контроллер копий (ServiceAccount `egress-controller-<имя>`, по одному на Egress)

Его создаёт оператор в namespace объекта вместе с RoleBinding к роли
контроллера `<релиз>-operator-controller` (ClusterRole в режиме `all`,
иначе Role в каждом namespace), поэтому контроллер действует только в
своём namespace, даже когда роль — ClusterRole: `statefulsets`
list/watch, `statefulsets/scale` get/update, `daemonsets`
list/watch/create/update/delete, `pods` list/watch, `pods/eviction` create
— те же права, что в файловой установке (`docs/reference.ru.md`, «Права
контроллера»), без `resourceNames` (имена зависят от имени Egress). При
`controllerNodeAccess` — `nodes` list/watch через привязку чтения нод.
Токен регистрации (`agent.joinTokenSecretRef`) — файл, смонтированный
kubelet, как и остальные секреты контроллера.
Секреты, ConfigMap, exec, создание подов — нет (проверено `kubectl auth
can-i` в сквозном прогоне: `update daemonsets` в чужом namespace — нет).

### Модель угроз: что может тот, кто украл токен

- **Токен оператора, `watch.mode: all`.** Менять объекты Egress в любом
  namespace и создавать StatefulSet/Deployment с произвольным шаблоном пода
  **в любом namespace** (включая `kube-system`) — то есть запустить свой под
  с любым ServiceAccount того namespace и смонтировать любой его Secret,
  а значит косвенно читать секреты и действовать от имени любого
  ServiceAccount кластера. Ещё: создавать Secret (в том числе типа
  `kubernetes.io/service-account-token`, который под может смонтировать),
  Service, ConfigMap, NetworkPolicy где угодно; удалять Service, ConfigMap
  и NetworkPolicy где угодно (отказ в обслуживании; переписать ConfigMap он
  мог и раньше); создавать RoleBinding,
  привязывающие любой ServiceAccount к роли контроллера (DaemonSet, scale,
  выселение в том namespace). Это неустранимая цена оператора, который
  создаёт нагрузки в чужих namespace (у CloudNativePG и других — то же);
  меры — ниже.
- **Токен оператора, `own`/`list`.** То же, но только в наблюдаемых
  namespace: поэтому `own` с отдельным namespace — выбор с наименьшими
  правами, когда хватает одного namespace.
- **Токен контроллера копий.** Создать DaemonSet с произвольным шаблоном в
  своём namespace (под на каждой ноде), выселять поды, менять там число
  копий; читать список нод.
- **Служебные порты без аутентификации.** Порт 9090 копии (`/status`,
  `/metrics`, `PUT /v1/tunnels/{выход}`) и контроллера (`/status`,
  `/v1/replica`) закрыты NetworkPolicy, которую оператор создаёт по
  умолчанию: в копии — только контроллер своего Egress; в контроллер — его
  копии и поды оператора из namespace оператора. Подмена параметров туннеля
  не уводит трафик (копия сверяет ключ сервера с закреплённым) — остаётся
  отказ в обслуживании. CNI без NetworkPolicy — `proxy.networkPolicy.enabled:
  false`, порты тогда открыты всем подам кластера: это осознанный риск.
- **Порт метрик.** Служебный порт Prometheus не открывают: при
  `metrics.enabled` копии и контроллер отдают `GET /metrics` (и больше
  ничего, только чтение) на порту 9091, и NetworkPolicy открывают только
  этот порт тем, кто указан в `metrics.from` (пусто — всем, кто дошёл до
  подов). Читающий узнаёт имена копий и выходов, их исправность, счётчики
  трафика и соединений; секретов там нет, менять нечего. По умолчанию
  выключено: порт 9091 никто не слушает.
- **Прокси без аутентификации.** Кто дошёл до 8888/1080, тот пользуется
  выходом. По умолчанию — только поды namespace этого Egress; остальных
  перечисляют в `proxy.networkPolicy.from`. `allowedClients` — второй рубеж
  по адресам.
- **Интерфейс** слушает HTTP — снаружи только через Ingress/Gateway с TLS
  (`SECURITY.md`).

### Политики допуска (необязательно)

`admissionPolicy.enabled: true` (Kubernetes ≥ 1.30) ставит две
ValidatingAdmissionPolicy с привязками в режиме `Deny`; они закрывают
большую часть того, что не может RBAC:

- **Оператор** (только запросы ServiceAccount оператора). Ничего в
  `admissionPolicy.deniedNamespaces` (`kube-system`, `kube-public`,
  `kube-node-lease`); при `admissionPolicy.namespaceLabel: ключ=значение` —
  только в namespace с этой меткой (пометьте namespace с объектами Egress —
  тогда украденный токен не дотянется ни до какого другого). Всё, что он
  создаёт, меняет или удаляет, должно нести `app.kubernetes.io/managed-by:
  egress-operator` и управляющего владельца Egress (объект с
  несуществующим владельцем к тому же за секунды удалит сборщик мусора). Шаблоны
  подов: без `hostNetwork`/`hostPID`/`hostIPC`, без томов `hostPath`, без
  привилегированных и init-контейнеров; Deployment контроллера — только под
  своим ServiceAccount `egress-controller-<имя>`; StatefulSet копий — без
  токена ServiceAccount. Secret — только `kubernetes.io/tls` и `Opaque` (не
  токены ServiceAccount). RoleBinding — только `egress-controller-<x>`,
  привязывающий ServiceAccount с тем же именем из того же namespace к роли
  контроллера.
- **Контроллер копий** (ServiceAccount с именем `egress-controller-*` и
  `egress-controller` файловой установки): только DaemonSet копий
  (аннотация владельца, метка набора, имя `*-node`).

Параметров у политик нет намеренно: Kubernetes разрешает параметры
привязки раньше её `matchConditions`, и привязка «в namespace должен быть
Egress» (`parameterNotFoundAction: Deny`) отклоняла бы запросы всех
пользователей во всех остальных namespace — это нашлось и убрано в ходе
сквозного прогона. Что остаётся при включённых политиках: в разрешённом
namespace (без `namespaceLabel` — в любом, кроме запрещённых) украденный
токен оператора всё ещё может запустить непривилегированный под (ненадолго,
пока его не уберёт сборщик мусора, если у него нет настоящего владельца
Egress) под ServiceAccount с именем `egress-controller-…`, с любым образом и
любым Secret этого namespace, а также менять и удалять объекты egress там.
Проверено в сквозном прогоне (server-side dry run от имени оператора:
Deployment в `kube-system`, Deployment в namespace без метки, Deployment
без метки оператора, Secret `service-account-token`, Secret без метки,
RoleBinding для `default`, RoleBinding к `admin`, удаление `kube-dns`,
удаление чужого Service в namespace с Egress, привилегированный Deployment
с `hostNetwork` и правильным владельцем, Deployment под чужим
ServiceAccount — всё отклонено; и все остальные шаги прогона работают при
включённых политиках). По умолчанию политики
выключены: тогда чарт не меняет в кластере ничего, кроме своих объектов;
хорошее дополнение — Pod Security Admission (`restricted`) на namespace с
Egress.

Остальные меры: NetworkPolicy оператора (`networkPolicy.enabled`);
`watch.mode: own` или `list`, когда вести объекты по всему кластеру не нужно.

## Эксплуатация

**Выпуск версии копий.** Поменять образ (`spec.image.tag`) или любую
настройку шаблона подов → контроллер пересоздаёт пробную копию, проверяет
её `rollout.soak` и ждёт подтверждения (`status.rollout.phase:
waiting_promotion`, условие `Progressing` с причиной
`RolloutWaitingPromotion`, в `status.rollout.hint` — готовая команда):

```sh
kubectl -n watari annotate egress watari watari.ifzenelse.space/promote=v1.6.0 --overwrite
# или в git (GitOps): spec.rollout.promote: v1.6.0
kubectl -n watari get egress watari -w        # ROLLOUT: promoting → done
```

Аннотация важнее `spec.rollout.promote` (удобно, когда spec ведёт GitOps).
`promote: auto` — без ворот. `status.rollout.message`, веб-интерфейс и
`/status` контроллера говорят то же словами, в терминах объекта: «…ждёт
подтверждения: поставьте объекту Egress аннотацию
watari.ifzenelse.space/promote=v1.6.0 (или задайте spec.rollout.promote:
"v1.6.0")»; пока аннотация стоит с другим значением, названа только она —
она перекрывает поле. После подтверждения история выпусков говорит, чем
подтверждено: «подтверждено в объекте Egress: аннотация
watari.ifzenelse.space/promote=v1.6.0» (или «… spec.rollout.promote:
v1.6.0»). Откат — вернуть прежний тег (копии вернутся
тем же порядком, без ворот). Обновление самого оператора (`helm upgrade`)
обновляет контроллеры копий и копии (тоже выпуском с воротами): см.
[Обновления и расхождение версий](#обновления-и-расхождение-версий).

**Число копий и режим.** `spec.copies.count` и `spec.copies.mode` —
правкой объекта; переключение fixed ↔ daemonset — без перерыва (сначала
поднимаются новые копии). Число копий StatefulSet ведёт контроллер
(`scale`): оператор поле `spec.replicas` не применяет (при создании отдаёт
его отдельному менеджеру полей). PDB копий — `minAvailable` = копий − 1
(пересчитывается по состоянию контроллера; пока контроллер недоступен или
только что запущен, остаётся последнее названное им число).

**Обслуживание нод** — как в `docs/reference.ru.md` («Плановые операции»):
cordon/drain не делают вердикт degraded в пределах сроков.

**Удаление.** `kubectl delete egress X`: финализатор
`watari.ifzenelse.space/release-slots` включает у контроллера `accounts.decommission`
(снять все места своего кластера у агентов — кластера из
`status.peers.cluster`), ждёт `accounts.decommissioned` (до
`deletion.timeout`, 5 мин), затем снимается; объекты (вместе с
ServiceAccount и RoleBinding контроллера) убирает сборщик мусора
Kubernetes, строку в привязке чтения нод — оператор. Пропустить снятие мест —
`spec.deletion.releaseSlots: false`. Если Deployment контроллера уже удалён
или удаляется — удаляется весь namespace или `--cascade=foreground`, —
контроллер ничего снять не сможет, и оператор ждёт только 30 с, затем
снимает финализатор с событием `SlotsReleaseAbandoned`; остальное снимет
аренда агента. Поэтому удаление namespace с Egress внутри не висит на
финализаторе дольше этого (в сквозном прогоне namespace ушёл за 82 с; места
у агента остались до истечения его аренды — чтобы снять их, удаляйте сначала
Egress, потом namespace) (пока оператор работает; без оператора
финализатор остаётся, пока тот не вернётся или его не снимут руками).
Объект, которому кластер так и не выдали (заблокирован конфликтом с самого
начала), удаляется сразу (`SlotsReleaseSkipped`).

**Перезапуск контроллера не дёргает объект.** Пока контроллер не сообщает
состояние — он недоступен (его Deployment обновляется или перезапускается)
либо только что запущен и отвечает `unknown` с `no_poll_yet` /
`no_answer_yet` (см. «Запуск контроллера» в
[reference.ru.md](reference.ru.md)) — объект до минуты хранит последнее
известное состояние: `status.verdict`, `reason`, `message`, READY и условия
`Ready` и `Degraded` остаются прежними, события не пишутся. Что происходит,
видно в условии `Progressing` (`Unknown`, причина `ControllerUnreachable` или
`ControllerStarting`, с текстом контроллера) и в
`status.controller.pollError`. Настоящий отказ не скрывается: когда
контроллер говорит `critical` (контроллер, которому копии не отвечают,
делает это через `poll.stale_after`, 15 с, после запуска), это показывается
сразу, с событием Warning, а контроллер, молчащий дольше минуты, показывается
как раньше — `Ready` `Unknown` с причиной `ControllerUnreachable` (или с
причиной самого контроллера). Объект, у которого известного состояния ещё
нет (первая установка), с самого начала показывает `unknown`.

**Что смотреть:** `kubectl get egress`, `kubectl describe egress X`
(условия и события), `status.controller.pollError`; журнал оператора
(JSON); метрики оператора `egress_operator_reconciles_total{result}`,
`egress_operator_egresses`, `egress_operator_leader` и всё, что отдают
контроллер и копии (ниже).

### Метрики

Копии и контроллер отдают `/metrics` на служебном порту (9090), а его
NetworkPolicy держат закрытым: там же `PUT /v1/tunnels/{выход}` и `/status`.
Чтобы собирать метрики, включают отдельный порт только для чтения:

```yaml
spec:
  metrics:
    enabled: true
    from:                         # пусто — все, кто дошёл до подов
      - namespaceSelector:
          matchLabels: {kubernetes.io/metadata.name: monitoring}
        podSelector:
          matchLabels: {app.kubernetes.io/name: prometheus}
```

Оператор записывает адрес метрик в обе конфигурации (`listen.metrics` у
копий, `metrics_listen` у контроллера), добавляет подам копий и контроллера
порт контейнера `metrics` (9091), а обеим NetworkPolicy (`X-clients`,
`X-controller`) — правило для этого порта. Порт отвечает только на
`GET /metrics`; служебный порт закрыт, как и раньше. Шаблон пода меняется,
поэтому Deployment контроллера выкатывается заново, а копии проходят обычный
выпуск версии (пробная копия, ворота).

Как Prometheus находит поды:

- аннотации (`metrics.podAnnotations`, по умолчанию включено):
  `prometheus.io/scrape: "true"`, `prometheus.io/port: "9091"`,
  `prometheus.io/path: /metrics` на подах копий и контроллера — для
  Prometheus, который ищет поды по аннотациям. Ключ, заданный и в
  `copies.podAnnotations`, берёт значение оттуда: старую
  `prometheus.io/port: "9090"` оттуда нужно убрать;
- Prometheus Operator: `podAnnotations: false` и свой PodMonitor, который
  выбирает поды по `app.kubernetes.io/instance: X`, с
  `podMetricsEndpoints: [{port: metrics}]`.

Имена метрик — `docs/reference.ru.md` («Служебный порт», «Прочее»).
Метрики самого оператора — другая ручка, её настраивает чарт
(`metrics.serviceMonitor`, `networkPolicy.metricsFrom`).

## Обновления и расхождение версий

В одном образе три программы: оператор, контроллер (`watari controller`) и
копия. `helm upgrade` заменяет оператор сразу, контроллер каждого Egress — за
минуту (выкатка Deployment), а копии — только так быстро, как позволяет
выпуск версии: при `rollout.promote: manual` (по умолчанию) пробная копия
ждёт человека, и часами или днями три программы работают на **разных
версиях**. Это поддерживается, двумя правилами.

**1. Под читает конфигурацию, написанную для него.** Оператор пишет
конфигурации копий и контроллера в формате своей версии, а в имени их
ConfigMap стоит его *поколение конфигурации*: `X-config-<пок>`,
`X-controller-config-<пок>`, где `<пок>` — 10 шестнадцатеричных знаков хеша
образа и версии сборки оператора. ConfigMap назван в шаблоне пода, поэтому:

- поды, запущенные по прежнему шаблону (прежняя версия оператора),
  по-прежнему монтируют ConfigMap *своего* поколения, и его больше никто не
  пишет: новый оператор не кладёт ни ключа, ни значения в файл, который
  читает старая программа. Старый контейнер, перезапущенный на месте (OOM,
  проба liveness, перезагрузка ноды), стартует с файла своей версии;
- поды текущего шаблона монтируют текущий ConfigMap, который оператор держит
  в соответствии со `spec`: в пределах одной версии оператора изменение
  `spec` работающие поды перечитывают без перезапуска, как и раньше;
- имена меняются только вместе с оператором, а это меняет шаблоны подов,
  так что новая конфигурация всегда приходит вместе с обычным выпуском с
  воротами — в том числе когда `spec.image` закрепляет за копиями другой
  образ (тогда образ, который не может прочитать новую конфигурацию,
  обнаруживается на пробной копии, и выпуск на ней останавливается).

ConfigMap прежних поколений перечислены в аннотации
`watari.ifzenelse.space/previous-configs` у StatefulSet и Deployment и
удаляются, когда их не может читать ни один под: для контроллера — когда
Deployment сообщает, что все копии контроллера на текущем шаблоне; для копий
— когда то же сообщает StatefulSet, а контроллер, опрошенный в той же
сверке, сообщает, что все копии (поды и StatefulSet, и DaemonSet) на текущем
шаблоне пода и нет ни выпуска, ни планового изменения. Без этих
подтверждений они остаются. С ConfigMap `X-config` и `X-controller-config`,
которые писали операторы до 1.8.0, поступают так же; ConfigMap, не
принадлежащий объекту Egress, не удаляется никогда.

**2. Программа не падает от ключа, которого не знает.** С 1.8.0 работающие
копия и контроллер пропускают ключи конфигурации, которых их версия не
знает, и применяют остальное — с предупреждением в журнале и в `/status`
(замечание `config_unknown_keys`; `docs/reference.ru.md`, «Конфигурация»).
`-check`, `-check-config` и `controller -check` остаются строгими. Это
закрывает то, что не закрывает правило 1: тег образа, переставленный на
другую сборку; копии, закреплённые на образе старше оператора; файловую
установку, обновляемую руками.

**Поддерживаемые сочетания**

| Сочетание | Как долго | Примечания |
|---|---|---|
| оператор N, контроллер N−1 | выкатка Deployment | старые копии контроллера читают конфигурацию своего поколения |
| оператор N и контроллер N, копии N−1 | весь выпуск версии, включая ожидание подтверждения | старые копии читают конфигурацию своего поколения; в контракт контроллера с копиями (`/status`, `PUT /v1/tunnels/…`) поля только добавляются |
| оператор N, копии закреплены через `spec.image` на N−1 ≥ 1.8.0 | неограниченно | копии пропускают незнакомые ключи (`config_unknown_keys` их называет); то, что эти ключи включают, на таких копиях не работает |
| оператор N, копии закреплены через `spec.image` на версии до 1.8.0 | не поддерживается | эти программы отвергают файл с неизвестным ключом: пробная копия не запускается, выпуск на ней останавливается; остальные копии работают на прежней конфигурации |
| оператор N−1 (`helm rollback`), поды N | пока не закончится выпуск обратно | те же правила зеркально, см. ниже |

**Что делает обновление, по шагам**

1. Новый под оператора берёт Lease и сверяет каждый Egress.
2. Он пишет два ConfigMap своего поколения рядом с существующими, затем
   применяет StatefulSet и Deployment: их шаблоны теперь монтируют новые
   ConfigMap и (если `spec.image` не говорит иного) называют новый образ.
   Прежние ConfigMap записаны в `previous-configs` и оставлены как есть.
3. Kubernetes выкатывает Deployment контроллера: около минуты старые и новые
   копии контроллера работают рядом, каждая со своей конфигурацией.
4. Контроллер начинает выпуск версии копий: пробная копия пересоздаётся по
   новому шаблону (новый образ, новый ConfigMap), проверяется и — при
   `promote: manual` — ждёт. Все остальные копии работают на старом образе
   со старым ConfigMap.
5. После подтверждения остальные заменяются по одной.
6. Когда контроллер сообщает, что выпуск закончен, оператор удаляет прежние
   ConfigMap и убирает аннотацию.

**Изменение `spec`, пока работают старые поды.** Изменение применяется к
объектам и к текущим ConfigMap сразу: пробная копия и все уже заменённые
копии его перечитывают. Копии, которые ещё на прежней версии, его **не
получают**: их конфигурация заморожена. Они получат его, когда выпуск их
заменит, — после подтверждения. Объект говорит об этом, пока это так:
условие `Reconciled` остаётся `True` с сообщением «объекты созданы и
приведены к spec (generation N); копии, которые ещё не на целевой версии,
работают с конфигурацией, написанной для их версии: изменения spec дойдут до
них, когда выпуск версии их заменит (см. status.rollout)» (и то же про копии
контроллера, пока выкатывается Deployment). До 1.8.0 такое изменение
писалось в один общий ConfigMap; старые копии отвергали перечитывание, если
в нём появлялся незнакомый им ключ, и падали в цикле, если их контейнер
перезапускался. То, что не входит в файл конфигурации копий, не
замораживается: контроллер заменяется за минуту, так что `spec.rollout`,
`spec.copies`, `spec.controller`, агенты серверов, а также Service, PDB и
NetworkPolicy следуют за `spec` сразу. Если изменение должно дойти до всех
копий сейчас (заменён сервер, умер адрес пробы) — подтвердите выпуск или
на время задайте `spec.rollout.promote: auto`.

**Откат.** `helm rollback` запускает прежний оператор. Он пишет конфигурации
*своего* поколения (под прежними именами; если они были удалены — заново) и
применяет свои шаблоны; поды более новой версии держат ConfigMap более
нового поколения, пока контроллер не вернёт их назад (копии возвращаются тем
же порядком, без ворот), после чего этот ConfigMap удаляется. Откат на
оператор старше 1.8.0 для подов проходит так же — он пишет `X-config` и
`X-controller-config` и направляет на них шаблоны, — но про ConfigMap
поколений нового оператора он не знает и оставляет их; они малы,
принадлежат объекту Egress (удалятся вместе с ним) и будут подхвачены
следующим обновлением. Вернуть только копии (прежний `spec.image.tag` при
том же операторе) — обычный выпуск в пределах одного поколения.

**Что не защищено.** Операторы до 1.8.0-rc.7 включительно пишут один общий
ConfigMap, а программы до 1.8.0-rc.7 включительно строгие, поэтому всё, что
происходит *под таким оператором*, осталось как было: обновление 1.7.x → один
из кандидатов 1.8.0 переписывает конфигурацию работающих подов 1.7.x ключами
`scaling.setting_names` и `rollout.promote_source` (старый контроллер
отвергает перечитывание и падает в цикле, если перезапустится раньше, чем
выкатится его Deployment), а если включить `spec.metrics.enabled`, пока
копии 1.7.x ждут подтверждения, — ещё и `listen.metrics`. Обновление с любой
из этих версий до 1.8.0 защищено: обновление проводит уже новый оператор, а
он не трогает ConfigMap, которые читают старые поды (для версий с прежней
группой API — после переезда, описанного в разделе
[Смена группы API и имени проекта](#смена-группы-api-и-имени-проекта):
перепривязанные ConfigMap и есть «прежние»). Ещё два случая держатся только
на правиле 2 и потому требуют программ ≥ 1.8.0: тег образа, который
перезаписали и скачали под тем же именем с той же версией сборки
(пользуйтесь неизменяемыми тегами или дайджестами), и копии, закреплённые
на более старом образе.

## Переезд оператора в свой namespace

До 1.7.0 по умолчанию оператор стоял в одном namespace со своим объектом
Egress (`clusterWide: false`). Перевод такой установки на раскладку по
умолчанию не пересоздаёт копии и места и не прерывает выход: копии и
контроллер от оператора не зависят (контроллер сам держит свои места у
агентов; оператор лишь применяет объекты и пишет status). Проверено
сквозным прогоном (`hack/e2e/layout.sh`: оператор 1.7.0-rc.1 рядом со своим
объектом переезжает в `egress-system` и обратно; непрерывные запросы через
прокси — без отказов; тот же StatefulSet и те же поды копий; те же места).

Порядок — для двух версий с одной группой API. Установке версии с другой
группой (1.7.0-rc.1 — из таких) нужна ещё и миграция группы ([Смена группы
API и имени проекта](#смена-группы-api-и-имени-проекта)): её объекты новый
оператор не читает. Шаг сквозного прогона для такой пары версий
пропускается.

Обозначения: релиз `R` в namespace `N`, объект Egress `X` в `N`.

0. **Закрепить образ копий**, если `spec.image` пуст, а новый чарт — более
   новой версии: иначе копии следуют за образом оператора, и установка
   нового оператора запустит обычный выпуск (пробная копия, затем ожидание
   подтверждения) — это обновление версии, а не часть переезда. `kubectl -n N
   patch egress X --type merge -p '{"spec":{"image":{"tag":"<текущий
   тег>"}}}'` (текущий тег — `status.version`; прежний оператор построит тот
   же шаблон, ничего не перезапустится). После переезда снять закрепление,
   когда захотите обновить копии.
1. **Проверить, что останется.** `helm uninstall` убирает только объекты
   самого чарта: Deployment оператора, его ServiceAccount, Role и привязки,
   ServiceAccount контроллера `R…-controller` из чарта и объекты чтения нод.
   CRD остаётся (`crds.keep: true`, аннотация `helm.sh/resource-policy:
   keep` на нём), объекты Egress остаются (если не созданы чартом через
   `egress.create` — тогда сначала вывести их из релиза), остаётся и всё, что
   создал оператор (их владелец — Egress, а не релиз). Проверка:
   `kubectl get crd egresses.<группа> -o jsonpath='{.metadata.annotations}'`
   (есть `"helm.sh/resource-policy":"keep"`),
   `helm -n N get manifest R | grep -c 'kind: Egress$'` (0).
2. **Удалить старый релиз:** `helm -n N uninstall R`. Проверка: `kubectl -n
   N get egress X` (на месте, вердикт тот же), `kubectl -n N get sts,deploy`
   (копии и контроллер работают). С этого момента до шага 4 объект никто не
   сверяет: контроллер работает, но теряет права в Kubernetes (ServiceAccount
   чарта удалён) — число копий и выпуски ждут; сам выход не страдает.
3. **Передать CRD новому релизу.** Helm не ставит объект с аннотациями
   чужого релиза:
   `kubectl annotate crd egresses.<группа> meta.helm.sh/release-name=R2
   meta.helm.sh/release-namespace=watari-system --overwrite` (R2 — имя
   нового релиза, например `watari`; можно оставить `R`).
4. **Поставить оператор в свой namespace:** `helm install R2 … -n
   watari-system --create-namespace` с прежними значениями, кроме убранного
   `clusterWide`; Secret для загрузки образа оператора (`imagePullSecrets`)
   должен быть в `watari-system`. Проверка в течение минуты: `kubectl -n N
   get egress X` — `Reconciled=True`, вердикт ok; `status.controller.pollError`
   пуст (оператор достаёт до контроллера через обновлённую NetworkPolicy);
   `kubectl -n N get deploy X-controller -o
   jsonpath='{.spec.template.spec.serviceAccountName}'` — `egress-controller-X`
   (контроллер один раз перезапускается, по одному поду); uid StatefulSet и
   поды копий те же, выпуска нет (`status.rollout.phase` остаётся `done`);
   места у агентов те же; `kubectl get
   clusterrolebinding R2-…-controller-nodes` содержит `N/egress-controller-X`.
5. **Откат** (в любой момент): `helm -n watari-system uninstall R2`, вернуть
   аннотации CRD (`meta.helm.sh/release-namespace=N`, прежнее имя релиза),
   `helm install R` прежней версии в `N` с прежними значениями. Прежний
   оператор забирает объект обратно (контроллер возвращается на
   ServiceAccount чарта); ServiceAccount и RoleBinding `egress-controller-X`
   остаются без дела до удаления объекта. Проверено тем же шагом прогона.

## Миграция с файловой установки

Файловая установка (StatefulSet копий, ConfigMap, Deployment контроллера с
конфигурацией из файла, Service, PDB) переводится на оператор **без
пересоздания** StatefulSet, DaemonSet и мест на VPN-серверах: оператор
принимает объекты с теми же именами («усыновляет»), сохраняя неизменяемые
селекторы, а смену шаблона подов проводит обычным выпуском (пробная копия,
ворота). Проверено сквозным прогоном (`hack/e2e/migrate.sh`): непрерывные
запросы через прокси во время миграции — без отказов.

Соответствие для `Egress` с именем `X` = имени StatefulSet копий (обычно
`egress`): StatefulSet `X`, DaemonSet `X-node`, Deployment `X-controller`,
Service `X`, `X-headless`, `X-controller`, `X-controller-headless`,
`X-controller-ui`, PDB `X` и `X-controller`, NetworkPolicy `X-clients`.
ConfigMap **не** принимаются: оператор пишет свои (`X-config-<пок>`,
`X-controller-config-<пок>`,
[Обновления и расхождение версий](#обновления-и-расхождение-версий)) и
направляет на них шаблоны подов, так что поды прежней установки читают свои
файлы, пока выпуск их не заменит. Прежние ConfigMap остаются нетронутыми;
удалите их руками после шага 5.

1. **Объекты прежней установки больше не применяет никто другой.** Если их
   применяет GitOps — сначала запретить удаление (Flux: аннотация
   `kustomize.toolkit.fluxcd.io/prune: disabled` на объектах или
   приостановить Kustomization), затем убрать их из репозитория. Иначе
   GitOps будет возвращать свои значения поверх оператора.
2. **Оператор:** `helm install` в свой namespace (`watari-system`, следит
   за всеми namespace) или `watch.mode: own` в namespace установки. Имена
   объектов чарта (`<релиз>-operator…`) с прежними не совпадают.
3. **Объект Egress** с тем же смыслом, что прежние ConfigMap: серверы,
   режим и число копий, `peers.cluster` — прежний `accounts.cluster`,
   `peers.clientSecretName` — прежний Secret клиентской пары (тот же
   отпечаток у агентов), `rollout.promote: manual`. Проверка до применения:
   `kubectl apply --dry-run=server`.
4. **Применить.** Оператор принимает каждый объект без владельца (событие
   `AdoptedObject`): заменяет его целиком желаемым (PUT с `resourceVersion`)
   со сброшенным учётом владения полями — иначе поля прежнего менеджера,
   которых оператор не задаёт (лишние тома шаблона, `minAvailable` рядом с
   `maxUnavailable` у PDB), остались бы навсегда. Сохраняются неизменяемое и
   чужое: селекторы, `spec.replicas` StatefulSet, адреса Service. Дальше —
   обычный server-side apply. Контроллер копий перезапускается с новой
   конфигурацией (Deployment, по одному поду). Шаблон подов копий изменился
   → выпуск: одна пробная копия пересоздаётся, остальные работают.
   Проверка: `status.rollout.phase: waiting_promotion`, вердикт `ok`, uid
   StatefulSet и DaemonSet прежние, мест у агентов столько же.
5. **Подтвердить** (`kubectl annotate … promote=<текущий тег>`) — остальные
   копии по одной. Проверка: `ROLLOUT done`, `VERDICT ok`, у объектов —
   `ownerReferences` на Egress.

**Откат** до шага 5: удалить финализатор и объект с `--cascade=orphan`
(`kubectl patch egress X --type merge -p '{"metadata":{"finalizers":null}}'`,
`kubectl delete egress X --cascade=orphan`) — объекты остаются, снова
применить прежние манифесты (вернётся прежний шаблон — контроллер вернёт
пробную копию). После шага 5 — так же, шаблон вернётся прежним выпуском.

## Проектные решения

**Один тип `Egress`.** VPN-серверы описываются внутри объекта, а не
отдельным `EgressServer`: сервер нужен вместе с закреплённым ключом,
агентом и кластером мест, которые принадлежат конкретной установке;
переиспользование одного описания несколькими Egress — редкость, а второй
тип принёс бы ссылки между объектами, порядок удаления, лишние права и
наблюдение. Добавить его можно позже (`v1alpha2`) без поломки `v1alpha1`.

**CRD генерируется из типов Go** (`api/v1alpha1`, `hack/gen`, `go
generate ./...`): схема, описания (из комментариев полей — `kubectl
explain`), значения по умолчанию, пределы, правила CEL. controller-gen не
взят: ему нужны типы `k8s.io/apimachinery` (их пришлось бы тянуть в
бинарник); свой генератор — ~350 строк, тест сверяет, что CRD в
репозитории не устарел.

**Контроллер копий — отдельный Deployment на каждый объект**, а не
горутины внутри оператора: весь проверенный код (число копий, выпуск,
места у агентов, интерфейс, согласованность двух копий) работает без
изменений; объекты изолированы; секреты (клиентская пара peers, токен
бота, пароль интерфейса) монтируются в поды контроллера — оператору не
нужно право читать Secret.

**Свой клиент API, а не client-go/controller-runtime.** Замер (linux/amd64,
`-s -w`): минимальная программа на controller-runtime v0.22 (менеджер,
выбор ведущей, один контроллер) — **43 МБ и 583 сторонних пакета**; весь
egress без оператора — **31 МБ и 169**; с оператором — +~1 МБ. Своего
кода: клиент ~400 строк, выбор ведущей ~200, оператор ~1500. Оператору
нужно немного: server-side apply, merge patch, создание, list+watch одного
типа, Lease — без кешей и информеров (объектов единицы). Цена — нет
готовых очередей и кешей; при росте сложности (вебхуки конверсии, сотни
объектов) стоит перейти на controller-runtime.

**Выбор ведущей.** Оператор — Lease (`coordination.k8s.io`), как принято
(срок 15 с, продление 10 с, отдаёт аренду при остановке). Контроллер копий
сохраняет прежний выбор (наименьший адрес среди отвечающих копий): его
аварийное оповещение и связь с агентами должны работать, когда API
Kubernetes недоступен, а все действия ведущей идемпотентны или защищены
`resourceVersion`.

**Server-side apply с `force`**: оператор владеет полями, которые задаёт, и
так же «усыновляет» объекты прежней установки; `spec.replicas` StatefulSet
не применяет (иначе сбрасывал бы число копий, которое ведёт контроллер).

**NetworkPolicy по умолчанию включена**: служебные порты копий и
контроллера без аутентификации, и вся модель защиты ручки параметров копии
опирается на ограничение сети. Выключается для CNI без NetworkPolicy. По той
же причине у метрик свой порт (`metrics.enabled`): сборщика пускают на порт,
который можно только читать, а не на служебный.

## Языки

Два языка: английский (по умолчанию) и русский. Машинные значения не
переводятся никогда: вердикты, коды `kind`, `blocked_by`, состояния, фазы,
причины условий и событий Kubernetes (CamelCase), имена полей JSON, метрик и
меток, ключей конфигурации и флагов. Журнал (`msg` — стабильная английская
строка, подробности — в полях) и описания метрик — только на английском.

**Где задаётся язык.**

| Где | Настройка | По умолчанию |
|---|---|---|
| объект `Egress` | `spec.language` | язык оператора (чарт: `lang`) |
| оповещения объекта | `spec.notifications.language` | `spec.language` |
| оператор (условия, события, `status.message`) | чарт: `lang` → `EGRESS_LANG` | `en` |
| конфигурация копии | `language`; `notify.telegram.language` | `en`; язык копии |
| конфигурация контроллера | `language`; `alert.language` | `en`; язык контроллера |

Оператор переносит `spec.language` в обе конфигурации (копий и
контроллера), а `spec.notifications.language` — в `notify.telegram.language`
копий и `alert.language` контроллера.

**Порядок выбора.** Службы (копия `egress`, `watari controller`, `egress
operator`): флаг `-lang` → переменная `EGRESS_LANG` → `language` в
конфигурации → `en`; локаль службы не учитывают. Разовые команды (`-check`,
`-check-config`, `controller -check`, `keygen`, `fingerprint`,
`ui-password`, `-notify-test`, справка): флаг → переменная → конфигурация
(если команда её читает) → локаль (`LC_ALL`, `LC_MESSAGES`, `LANG`) → `en`.
HTTP (`/status`, `/check`, веб-интерфейс, `/v1/*`): параметр `?lang=en|ru` →
заголовок `Accept-Language` → язык сервера; в ответе — `Content-Language` и
`Vary: Accept-Language`. Веб-интерфейс: переключатель языка в шапке
запоминается в cookie `egress_lang`; без него — `Accept-Language`, затем
язык сервера; страница входа — по тому же правилу.

**Тексты между процессами.** Копия передаёт тексты контроллеру (`/status`),
ведущая копия контроллера — ведомой (`/v1/replica`); получатель показывает
их дальше. Рядом с таким полем `X` идут `X_code` (ключ каталога) и
`X_params` (параметры) — только добавление к контракту; получатель
собирает текст заново на своём языке. Без кода (старая версия) или с
незнакомым кодом текст показывается как пришёл. Ошибки агентов bannin:
знакомый `code` — наш текст из каталога, незнакомый — `message` агента.

**Устройство.** Пакет `internal/i18n`. Текст для людей — ключ (через точку,
строчными: `rollout.waiting_promotion`) и именованные параметры:
`i18n.M("ключ", "имя", значение, …)`, ошибки — `i18n.Errorf` / `i18n.Wrap`;
текст получается на границе, где известен язык (`.In(lang)`,
`i18n.Text(lang, err)`); `err.Error()` — на английском. Каталоги разбиты по
областям: `internal/i18n/messages_<область>_en.go` и
`messages_<область>_ru.go`; в шаблонах — `{имя}`, формы слова —
`{n:instance|instances}` и `{n:копия|копии|копий}`. Причина в условиях и
событиях Kubernetes — по-прежнему код CamelCase, текст — из каталога.

Тесты: `TestCatalogComplete` — каждый ключ есть во всех языках, с теми же
параметрами; `TestKeysUsed` — ключи из кода есть в каталоге, в каталоге нет
неиспользуемых, ключи — строковые литералы (или объявлены директивой
`// i18n:keys`); `TestNoCyrillicOutsideCatalog` — кириллица только в русском
каталоге и файлах `*.ru.*`. Описания полей CRD —
комментарии в `api/v1alpha1` на английском (`go generate ./...`).

## Смена группы API и имени проекта

Группа API — константа `internal/apigroup.Group`
(`watari.ifzenelse.space`); от неё — CRD, метки и аннотации
(`<группа>/egress`, `/copies`, `/owner`, `/promote`, финализатор), шаблоны
чарта (`_apigroup.tpl` генерируется). Сменить: правка константы, `go
generate ./...`, `examples/` (строка `apiVersion`) и эталоны чарта
(`UPDATE=1 hack/chart-test.sh`). **До первой установки** — больше ничего.

**После** — миграция, автоматической нет: оператор читает объекты только
своей группы. Это касается установок предварительных версий до 1.8.0-rc.4
включительно: у них была другая группа. С чем такой переезд имеет дело:

- Объекты Egress старой группы для нового CRD не существуют: каждый объект
  создаётся заново в новой группе с тем же именем, namespace и spec.
  `spec.peers.cluster` задайте явно — прежним значением
  `status.peers.cluster`: у нового объекта status пуст, без этого он получит
  нынешнее значение по умолчанию, а с другим кластером — другие места.
  Аннотация `<группа>/promote` переезжает на новый ключ.
- Всё, что создал старый оператор, принадлежит старому объекту
  (`ownerReferences` с его UID). Новый оператор такие объекты не трогает
  (причина `OwnedByOther`), а сборщик мусора Kubernetes удалит их, как
  только исчезнет старый объект. Поэтому **до** удаления старого объекта
  `ownerReferences` всего, чем он владеет (StatefulSet, Deployment
  контроллера, ConfigMap, Service, PDB, NetworkPolicy, ServiceAccount и
  RoleBinding контроллера, Secret, созданные оператором), переводятся на
  новый объект (`apiVersion` и `uid`).
- Финализатор старого объекта освобождает места у агентов. Действует он
  только руками старого оператора: сначала остановите старый оператор (и
  поставьте старому объекту `deletion.releaseSlots: false`), затем снимите
  финализатор вручную и удалите объект.
- Селектор DaemonSet копий содержит `<группа>/copies` и неизменяем, а свой
  DaemonSet контроллер узнаёт по аннотации `<группа>/owner`: DaemonSet
  старой группы перенести нельзя. До переезда переведите объект в режим
  `fixed` старым оператором, после — обратно в `daemonset` (оба
  переключения выход не прерывают).
- В шаблоне пода копий — метка `<группа>/egress` и anti-affinity по
  `<группа>/copies`: шаблон нового оператора отличается, поэтому переезд
  заканчивается обычным выпуском (пробная копия, затем подтверждение).
- Пока существуют оба CRD, `kubectl get egress` неоднозначен (тот же kind,
  множественное число и короткие имена): пишите `egresses.<группа>`.

Порядок: старый оператор остановлен → новый CRD и оператор → новые объекты
→ `ownerReferences` переведены → `Reconciled=True`, тот же UID StatefulSet,
те же места → старые объекты (финализатор снят) и старый CRD удалены. Копии
и контроллер всё это время работают: от оператора они не зависят. Порядок
выведен из кода и целиком не прогонялся: сначала пройдите его на тестовой
установке.

Путь модуля Go — `github.com/ifZenElse-team/watari` (адрес репозитория).
Сменить его — это `go.mod`, импорты (`gofmt -r` или `sed`) и команды
сборки, задающие версию (`-ldflags -X <модуль>/internal/app.Version=…` для
`watari` в `deploy/Dockerfile`, `-X
<модуль>/bannin/internal/version.Version=…` для агента). Клиент агента (`bannin/client`) — часть того же модуля: частный
модуль и токен для сборки не нужны.

## Сквозной прогон (k3d)

`hack/e2e-k3d.sh` — на чистом кластере k3d без внешних сервисов (кроме
интернета для проб; k3s исполняет NetworkPolicy): собирает образ,
`helm install` в `egress-system` (следит за всеми namespace, политики
допуска включены), поднимает VPN-сервер (контейнер
`amneziavpn/amneziawg-go` в сети кластера, NAT) с настоящим агентом bannin
внутри (режим pinned), создаёт объекты Egress в других namespace и
проверяет:

| Шаг | Что доказано |
|---|---|
| `managed` | Egress в `e2e-a`: оператор создал объекты там; кластер мест по умолчанию — `e2e-a-e2e-<id>` с первыми 6 знаками UID `kube-system`; контроллер зарегистрировал места у агента; копии подняли туннели по ключам, рождённым в них; вердикт ok; HTTP CONNECT и SOCKS5 через Service прокси; NetworkPolicy контроллера пускает оператора из `egress-system` (status доходит) и больше никого (под `egress-system` без метки оператора и клиентский под — отказ) |
| `multi` | второй Egress с тем же именем в `e2e-b` (режим daemonset) и второй в `e2e-a`: все работают одновременно, `kubectl get egress -A`, ServiceAccount и RoleBinding на объект, в привязке чтения нод — все контроллеры |
| `rollout` | смена `spec.image.tag`: обновлена ровно одна (пробная) копия, `waiting_promotion`, в подсказке `-n e2e-a`; аннотация promote — остальные |
| `daemonset` | fixed → daemonset: DaemonSet с владельцем Egress, копия на каждой ноде, StatefulSet 0; два объекта в режиме daemonset одновременно сохраняют свои места (`<кластер>/<нода>`, кластеры разные); обратно fixed |
| `conflict` | Egress в `e2e-c` с кластером мест `e2e-a/e2e` у того же агента (и агент даже разрешает его клиенту этот кластер): `PeersClusterConflict`, из него ничего не создано, первый сохраняет места и вердикт; с другим кластером работает; его удаление снимает только его места |
| `security` | `kubectl auth can-i` оператора и контроллера (таблица в [Правах](#права-и-модель-угроз); из namespace оператору можно только get `kube-system`); отказы политик допуска |
| `delete` | удаление объекта: его места сняты (0), чужие на месте, все его объекты (с ServiceAccount и RoleBinding) убраны, его строка в привязке чтения нод убрана |
| `nsdelete` | удаление namespace с работающим Egress внутри: namespace уходит (финализатор ждёт только 30 с, `SlotsReleaseAbandoned`), строка в привязке чтения нод убрана; места у агента остаются до истечения его аренды |
| `migrate` | файловая установка (daemonset, контроллер по ConfigMap) в `e2e-legacy` принята оператором из `egress-system` без пересоздания StatefulSet/DaemonSet и мест; запросы через прокси во время миграции — без отказов |
| `modes` | после удаления релиза на все namespace (CRD остаётся): `watch.mode: own` и `watch.mode: list` — объект в наблюдаемом namespace работает, вне — не тронут; права следуют режиму (`auth can-i`); идентификатор кластера в кластере мест по умолчанию есть и там (`controllerNodeAccess` включён в обоих) |
| `layout` | оператор прежней версии (1.7.0-rc.1) рядом со своим объектом (образ копий закреплён, шаг 0) переезжает в `egress-system` и обратно ([Переезд оператора в свой namespace](#переезд-оператора-в-свой-namespace)): тот же StatefulSet и поды копий, те же места, непрерывные запросы без отказов, в том числе 60 с без оператора вовсе. **Пропускается** с объяснением, когда у `E2E_OLD_REF` другая группа API, чем у дерева (у 1.7.0-rc.1 по умолчанию — другая): объекты чужой группы оператор не читает, принимать ему нечего; чтобы шаг выполнился, задайте `E2E_OLD_REF` с нынешней группой |

Нужны docker, k3d, kubectl, helm, git (и go — если не задан готовый
бинарник агента `E2E_BANNIN_BIN`). Переменные — в начале скрипта;
`E2E_STEPS` выбирает шаги. В проверки
каждого изменения прогон не входит (нужны `/dev/net/tun` и NET_ADMIN для
контейнера AmneziaWG, и он долгий): его запускают вручную,
`.github/workflows/e2e.yml`.

## Ограничения

- `v1alpha1`: поля могут меняться до `v1beta1` (с переходом без потери данных).
- Во время выпуска версии изменение `spec`, попадающее в файл конфигурации
  копий, не доходит до ещё не заменённых копий (их конфигурация заморожена,
  см. [Обновления и расхождение версий](#обновления-и-расхождение-версий));
  это касается выпусков после обновления оператора, а не смены `spec.image`
  или шаблона подов при том же операторе.
- Дрейф созданных объектов (правка руками) исправляется при следующей
  сверке (раз в 15 с), не мгновенно: оператор наблюдает только объекты Egress.
- Состояние для `status` берётся у контроллера копий по HTTP: сеть между
  namespace оператора и namespace объекта должна это позволять
  (NetworkPolicy контроллера, которую создаёт оператор, пускает поды
  оператора; дополнительная запрещающая политика namespace — тоже должна).
- Идентификатор кластера в кластере мест по умолчанию — 6 шестнадцатеричных
  знаков (24 бита) случайного UID: достаточно, чтобы различать установки
  одного VPN-сервера, но это не гарантия уникальности — если у двух
  кластеров Kubernetes он когда-нибудь совпадёт, агент не примет второго
  клиента (одно значение кластера — один клиент), а решит дело `clusterName`
  или `spec.peers.cluster`. Читается один раз за запуск оператора.
- Проверка конфликта кластера мест видит только объекты Egress своего
  кластера Kubernetes в наблюдаемых namespace (между кластерами Kubernetes их
  разделяет агент: одно значение кластера — один клиент, см.
  [Несколько кластеров Kubernetes на одном VPN-сервере](#несколько-кластеров-kubernetes-на-одном-vpn-сервере));
  занятие кластера хранится в
  памяти, пока не записан `status.peers.cluster` (смена ведущей копии
  ровно между этими моментами, в пределах секунды, могла бы пропустить
  второй объект).
