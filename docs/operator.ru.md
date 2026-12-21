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
[Справочник Egress](#справочник-egress) · [Веб-интерфейс](#веб-интерфейс) · [Чарт](#чарт)
([Подписи и зеркала](#проверка-подписей-установка-без-доступа-в-интернет) · [Обновление](#обновление) ·
[Удаление](#удаление) · [GitOps](#gitops)) ·
[Права и модель угроз](#права-и-модель-угроз) · [Эксплуатация](#эксплуатация) ·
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
  (server-side apply, менеджер полей `watari-operator`), пишет `status`,
  снимает места при удалении. Секретов не читает. Живёт в своём namespace
  (по умолчанию `watari-system`) и ведёт объекты Egress в любых namespace,
  как CloudNativePG: всё нужное объекту создаётся рядом с ним
  ([Раскладка и режимы наблюдения](#раскладка-и-режимы-наблюдения)).
- **Контроллер копий** — тот же код, что в файловой установке (`watari
  controller`, `docs/reference.ru.md`): опрос копий, число копий и режим
  fixed/daemonset, выпуск версии с пробной копией и воротами, управляемые
  подключения у агентов bannin, вердикт, `/status`, `/check`, веб-интерфейс.
  Его конфигурацию оператор пишет в ConfigMap, контроллер применяет
  изменение за секунды (он следит за этим ConfigMap через API; см. «Как
  быстро применяется изменение объекта» в [Эксплуатации](#эксплуатация)). По объекту — свой контроллер (свои поды): объекты независимы,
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
| ServiceAccount контроллера и его RoleBinding к роли контроллера | `X-controller` | оператор создаёт один раз (и не меняет) |

Все они — в namespace объекта Egress, у всех `ownerReferences` на него:
удалили объект — Kubernetes убирает всё. Единственный след объекта на
уровне кластера — строка его контроллера в ClusterRoleBinding чтения нод
из чарта (субъект `<namespace>/X-controller`); оператор добавляет её
вместе с объектом (когда этот ServiceAccount создан и принадлежит объекту:
чужой чтения нод не получает) и убирает, когда объекта не стало. Объекты с одинаковым
именем в разных namespace не мешают друг другу. Имя объекта — не длиннее
40 символов и метка DNS-1035: строчные латинские буквы, цифры и `-`,
начинается с буквы, кончается буквой или цифрой (`exit-1`, но не `exit.1`
и не `1exit`): из него составляются имена его Service и экземпляров
(правила CRD).

## Быстрый старт

Тот же путь, что в [README.ru.md](../README.ru.md#быстрый-старт), с
подробностями.

Что предполагается:

- **Kubernetes ≥ 1.30.** Копии используют хук `preStop` `sleep` (включён по
  умолчанию с 1.30), а политики допуска —
  `ValidatingAdmissionPolicy` `v1`. Helm ≥ 3.8 (реестры OCI).
- **CNI, который исполняет NetworkPolicy.** Оператор создаёт политики в
  любом случае; с CNI, который их не исполняет, прокси и служебные порты
  открыты всем подам кластера.
- **Ноды для копий.** Копии встают по одной на ноду (обязательная
  anti-affinity) и только на ноды без taint `NoSchedule`, поэтому кластер
  вмещает столько копий, сколько в нём таких нод: в кластере из одной ноды
  при `spec.copies.count: 2` в READY не хватает одной копии, с
  предупреждением о ёмкости. Ноды control plane исключаются только своим
  taint: там, где его нет (серверы k3s и k3d, kind или minikube из одной
  ноды), они считаются обычными нодами. `examples/minimal.ru.yaml` просит
  одну копию.
- **Сеть.** Ноды достают адрес VPN-сервера по UDP; поды контроллера копий
  достают агента по TCP (`agent.url`, HTTPS); поды оператора достают поды
  контроллеров во всех наблюдаемых namespace по TCP 9090 (состояние).
- **VPN-сервер**, на котором приложение AmneziaVPN развернуло AmneziaWG, с
  установленным агентом bannin
  ([bannin/README.ru.md](../bannin/README.ru.md#быстрый-старт-закреплённые-ключи-без-центра):
  `install.sh`, `bannin keygen`, конфигурация, `systemctl enable --now bannin`;
  агент запускается без клиентов, кластер регистрируется на шаге 4).
  Агент живёт в этом же репозитории (`bannin/`) и выпускается вместе с
  оператором.

```sh
# 1. На VPN-сервере после быстрого старта агента (шаги 1–6, клиентов ещё нет):
#    `bannin egress` печатает элемент сервера для spec.servers (адрес сервера
#    AmneziaWG хост:порт, его открытый ключ, адрес и отпечаток агента).

# 2. Оператор в своём namespace (CRD ставится тем же чартом); он следит
#    за объектами Egress во всех namespace
helm install watari oci://ghcr.io/ifzenelse-team/charts/watari --version <версия> -n watari-system --create-namespace
# или из исходников; там у чарта адрес образа — заглушка
# registry.example.com/watari, поэтому образ называют явно:
#   helm install watari charts/watari -n watari-system --create-namespace \
#     --set image.repository=ghcr.io/ifzenelse-team/watari --set image.tag=v<версия>

# 3. Объект — в том namespace, где должен жить выход (здесь watari):
#    заголовок, за ним строки `bannin egress` (examples/minimal.ru.yaml — тот же
#    объект с комментариями)
kubectl create namespace watari
cat > egress.yaml <<'EOF'
apiVersion: watari.ifzenelse.space/v1alpha1
kind: Egress
metadata:
  name: watari
  namespace: watari
spec:
  language: ru
  copies:
    count: 1
  servers:
EOF
ssh root@vpn1.example.com bannin egress >> egress.yaml   # или: cat >> egress.yaml, вставить строки, Ctrl-D
kubectl -n watari apply -f egress.yaml

# 4. Регистрация кластера у агента: в статусе готовая команда с отпечатком клиента
#    контроллера (оператор создал пару сам) и кластером мест (spec.peers.cluster; по
#    умолчанию его составляет оператор)
#    (`egress` — короткое имя, для чтения годится; команды, которые меняют или удаляют,
#    пишут полное egresses.watari.ifzenelse.space, см. «Эксплуатация»)
kubectl -n watari get egress watari -o jsonpath='{.status.peers.registerCommand}{"\n"}'
# bannin client add -name watari-watari-3fa9c1 -key sha256:… -cluster watari-watari-3fa9c1 -max-slots 4 -source <address>
#    (хвост, здесь 3fa9c1, обозначает ваш кластер Kubernetes: у вас он другой)
#    выполнить на VPN-сервере (от root), заменив <address> адресом, с которого приходит
#    кластер (контроллер узнать его не может), например:
#      bannin client add -name watari-watari-3fa9c1 -key sha256:… -cluster watari-watari-3fa9c1 -max-slots 4 -source 198.51.100.7/32
#    до этого объект говорит AwaitingRegistration (Ready False, не Degraded, событие Normal)
#    с этой командой; `bannin rejected` на сервере покажет отклонённый адрес

# 5. Готово, когда вердикт ok (обычно заметно меньше минуты после шага 4: к
#    отказывающему агенту контроллер обращается каждые 10 с, копия получает место
#    через несколько секунд):
kubectl get egress -A
# NAMESPACE   NAME     VERDICT   READY   VERSION   ROLLOUT   REASON       AGE
# watari      watari   ok        1/1     v1.8.0    done      AllHealthy   2m

# 6. Пользоваться: из пода того же namespace (другие namespace — spec.proxy.networkPolicy.from)
#    (повторы: при некоторых CNI, в том числе k3s/k3d с kube-router, соединения нового
#    пода в первые секунды получают отказ или теряются, пока контроллер NetworkPolicy
#    не узнал адрес пода)
kubectl -n watari run curl --rm -it --restart=Never --image=curlimages/curl -- \
  curl -sS --connect-timeout 3 --retry 5 --retry-delay 1 --retry-all-errors -x http://watari:8888 https://www.cloudflare.com/cdn-cgi/trace
# из своего пода:
#   curl -x http://watari.watari.svc:8888 https://example.com/
#   curl --socks5-hostname watari.watari.svc:1080 https://example.com/

# 7. После любого обновления чарта копии ждут подтверждения (Эксплуатация, «Выпуск версии копий»):
kubectl -n watari annotate egresses.watari.ifzenelse.space watari watari.ifzenelse.space/promote=v<новая версия> --overwrite
```

Полное состояние — у контроллера копий (`docs/reference.ru.md`, «Контракт
`GET /status`»): `kubectl -n watari port-forward svc/watari-controller 9090`,
затем `http://127.0.0.1:9090/` (таблица) или `/status` (JSON). Служебный
порт контроллера закрыт для всех, кроме его копий и подов оператора
(NetworkPolicy): смотреть через `port-forward`, не из пода.

**Шаг 4 по токену регистрации.** Вместо того чтобы нести отпечаток на
сервер, администратор сервера может выпустить одноразовый токен регистрации,
и кластер зарегистрируется сам (`bannin/README.ru.md`, «Регистрация кластера
по токену регистрации»):

```sh
# на VPN-сервере (от root): кластер из status.peers.cluster (шаг 4: у вас хвост другой)
# и адрес, с которого приходит кластер
bannin token create -cluster watari-watari-3fa9c1 -max-slots 4 -source 198.51.100.7/32
# bnj_5d0c2a9e41b7f3a8.Qm9…          (показывается один раз)

# в кластере: токен в Secret и ссылка на него в объекте
kubectl -n watari create secret generic vpn-1-join --from-literal=token='bnj_5d0c2a9e41b7f3a8.Qm9…'
kubectl -n watari patch egresses.watari.ifzenelse.space watari --type=json -p \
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
| `own` | только в namespace релиза | Role в namespace релиза | права в этом namespace; с `controllerNodeAccess: false`, `crds.enabled: false` и `admissionPolicy.enabled: false` — ни одного объекта уровня кластера (тогда в кластере мест по умолчанию нет идентификатора кластера: [Кластер мест peers](#несколько-объектов)) |
| `list` | в `watch.namespaces` | Role + RoleBinding в каждом из них (их создаёт чарт; namespace должны существовать) | права в этих namespace (+ права на кластер для объектов чтения нод и CRD, если их не выключить) |

В режимах `own` и `list` роль контроллера — тоже Role в каждом наблюдаемом
namespace, к ней оператор и привязывает контроллеры; объекты вне
наблюдаемых namespace не трогаются (ни status, ни финализатора). Свой
namespace оператор узнаёт из пода (`POD_NAMESPACE`, Downward API): там его
Lease, и NetworkPolicy контроллера каждого объекта пускает поды оператора
из этого namespace (`namespaceSelector` по `kubernetes.io/metadata.name` и
`podSelector` `app.kubernetes.io/name: watari-operator`), где бы объект ни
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
| `copies.podSecurityContext`, `securityContext` | строгие | не root (65534), seccomp RuntimeDefault, только чтение корня, без capabilities. Значение заменяет умолчание целиком. Оператор не применяет объект (условие `Reconciled`, причина `InvalidSpec`, событие Warning), если в этих контекстах есть `privileged: true`, `allowPrivilegeEscalation: true`, что-либо в `capabilities.add`, `procMount` не `Default`, профиль seccomp или AppArmor `Unconfined` (и аннотация `container.apparmor.security.beta.kubernetes.io/*: unconfined` в `copies.podAnnotations`) или `windowsOptions.hostProcess: true` — пока администратор кластера не задал значение чарта `allowUnsafeSecurityContext: true` ([Кто может создавать и менять объекты Egress](#кто-может-создавать-и-менять-объекты-egress)) |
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
| `tunnels.dns` | `1.1.1.1`, `1.0.0.1` | серверы DNS на той стороне туннелей. Пусто при управляемых серверах — встроенная пара; она записывается в конфигурацию копий, чтобы DNS никогда не брался из параметров, приходящих на служебный порт без аутентификации. Пусто при одних файлах ключей — строка `DNS` файла ключа |
| `tunnels.dnsFromServer` | `false` | `true` при пустом `tunnels.dns`: управляемые туннели берут серверы DNS, которые сообщает агент bannin (его `server.dns`). Только при действующей NetworkPolicy объекта: тот, кто дошёл до служебного порта копий, сможет подменить DNS ([модель угроз](#модель-угроз-что-может-тот-кто-украл-токен)) |
| `tunnels.mtu`, `endpointResolveInterval` | `0` (из параметров сервера или 1280), `5m` | |
| `tunnels.keysSecretName` | | Secret с файлами ключей; обязателен, если есть `keySource: file` |
| `peers.cluster` | `<namespace>-<имя>-<id>`, например `watari-watari-3fa9c1` | кластер в имени места у агента (`[a-z0-9-]{1,40}`). Значение по умолчанию составляет оператор: `<namespace>-<имя>` объекта и идентификатор этого кластера Kubernetes из 6 знаков; с параметром оператора `clusterName` — `<clusterName>-<namespace>-<имя>`; значение по умолчанию длиннее 40 символов не сокращается: объект не применяется (`InvalidSpec`), пока не задан `spec.peers.cluster`; работающий объект сохраняет значение, которое держит, когда меняется право читать идентификатор ([Кластер мест peers](#несколько-объектов), [Несколько кластеров Kubernetes на одном VPN-сервере](#несколько-кластеров-kubernetes-на-одном-vpn-сервере)). Действующее значение — `status.peers.cluster`. У Egress, работающих с одним агентом, — разное ([Несколько объектов](#несколько-объектов)). Сам `spec.peers` можно не писать: у всех полей есть значения по умолчанию |
| `peers.clientSecretName` | — | Secret `kubernetes.io/tls` с клиентской парой контроллера; пусто — оператор создаст самоподписанную (`X-peers-client`) |
| `peers.caSecretRef` | — | центр, которым проверяются агенты (вместо или вместе с `pins`) |
| `peers.interval`, `renewInterval`, `orphanAfter`, `activeHandshake`, `pendingGrace`, `requestTimeout`, `label` | `30s`, `1h`, `30m`, `3m`, `2m`, `15s`, — | `interval` — ещё и первый шаг отступа повторов после ошибки агента; для его предела (`retry_max` контроллера, 1 мин) поля здесь нет — см. [Повторы после сбоя агента](reference.ru.md#повторы-после-сбоя-агента) |
| `health.targets[]` | `https://www.cloudflare.com/cdn-cgi/trace`, `https://www.gstatic.com/generate_204` | проверка через каждый туннель; нейтральные публичные адреса двух независимых сетей |
| `health.expectStatus[]`, `interval`, `timeout`, `fall`, `rise` | любой, `15s`, `5s`, `2`, `2` | |
| `exitDetection.enabled`, `url`, `format`, `jsonFields`, `interval` | `true`, Cloudflare trace, `cloudflare-trace`, —, `5m` | фактический выход каждого туннеля |
| `proxy.httpPort`, `socks5Port` | `8888`, `1080` | `socks5Port: 0` — SOCKS5 выключен |
| `proxy.maxConnections`, `connectTimeout`, `idleTimeout` | `1024`, `5s`, `10m` | `idleTimeout` — туннельное соединение без данных и keep-alive соединение прокси между запросами |
| `proxy.maxConnectionsPerClient` | без предела | по желанию: одновременные соединения с одного адреса клиента на копию (IPv6 — /64); сверх него HTTP 503 / отказ SOCKS5, `result="client_limit"` в `watari_proxy_connections_total`. Рекомендуется около половины `maxConnections` (`512` при значении по умолчанию), чтобы один клиент не занял всю копию. Не задавайте, если клиенты приходят с одного адреса: Service NodePort/LoadBalancer, скрывающий адрес клиента, или один под-клиент, которому по делу нужна большая часть соединений |
| `proxy.responseHeaderTimeout` | без предела | по желанию: простой HTTP-запрос (не CONNECT) ждёт заголовков ответа назначения столько, затем 504. Запрос к API LLM без потоковой передачи может ждать заголовков минуты, поэтому задавайте значение больше самого долгого такого запроса (например, `10m`) или `60s`, если таких запросов нет |
| `proxy.allowedClients[]` | частные сети RFC 1918 и `fc00::/7` | второй рубеж после NetworkPolicy. Значение по умолчанию покрывает сети подов, лежащие в RFC 1918: k3s (`10.42.0.0/16`), kubeadm с Flannel или Calico (`10.244.0.0/16`, `192.168.0.0/16`), Cilium (`10.0.0.0/8`), AKS и большинство управляемых кластеров. **Кластер, поды которого живут в общем адресном пространстве `100.64.0.0/10`** (EKS с custom networking, некоторые установки GKE) или в другом диапазоне вне этих, **должен добавить его**, иначе его поды получат отказ (403): см. [Клиенты вне сетей по умолчанию](#клиенты-вне-сетей-по-умолчанию). Список заменяет значение по умолчанию целиком |
| `proxy.connectPorts[]`, `allowedDestinations[]` | `[443, 563]`, — | |
| `proxy.selection` | `round_robin` | или `least_latency` |
| `proxy.service.type`, `annotations`, `labels` | `ClusterIP` | |
| `proxy.networkPolicy.enabled` | `true` | NetworkPolicy копий и контроллера (см. «Модель угроз») |
| `proxy.networkPolicy.from[]` | — | кто может ходить в прокси кроме своего namespace объекта (NetworkPolicyPeer); добавляются к своему namespace, а не заменяют его |
| `proxy.networkPolicy.allowSameNamespace` | `true` | поды своего namespace объекта могут ходить в прокси; `false` — только перечисленные в `from` |
| `rollout.promote` | `manual` | `manual`, `auto` или подтверждённая версия; аннотация `watari.ifzenelse.space/promote` важнее |
| `rollout.soak`, `pause`, `verifyTimeout`, `minAvailable`, `canary` | `2m`, `30s`, `10m`, `0`, — | `docs/reference.ru.md`, «Выпуск версии» |
| `notifications.telegram` | — | `tokenSecretRef`, `chatID`, `threadID`, `prefix`, `hold`, `minInterval`; `alert` (аварийное оповещение контроллера, `true`), `alertHold`, `alertRepeat` |
| `notifications.language` | `spec.language` | язык оповещений Telegram копий и аварийного оповещения контроллера; переносится в `notify.telegram.language` и `alert.language` |
| `notifications.queue.store`, `redis` | `memory` | `redis`: `addr` или `sentinelAddrs`+`masterName`, `username`, `passwordSecretRef`, `db`, `keyPrefix`; `tls` — TLS к Redis и Sentinel (блок есть — значит включён): `caSecretRef` (PEM с CA; пусто — системные корни), `serverName`, `insecureSkipVerify` (`false`). Без `tls` пароль и тексты оповещений идут по сети кластера открыто |
| `ui.enabled`, `passwordSecretRef` | `false` | веб-интерфейс контроллера (только просмотр); пароль — открытый или хеш bcrypt. Пошагово — [Веб-интерфейс](#веб-интерфейс) |
| `ui.sessionSecretRef`, `title`, `sessionTTL`, `service` | создаётся, имя объекта, `12h` | |
| `ui.trustedProxies` | — | адреса или сети подов Ingress/Gateway, чьим `X-Forwarded-For`/`-Proto`/`-Host` верить. **Задавайте всегда, когда интерфейс опубликован через Ingress или Gateway, завершающий TLS** (значения чарта `uiIngress`, `uiHTTPRoute`): без этого у cookie сессии нет атрибута `Secure`, а предел попыток входа считает всех клиентов одним адресом прокси (четыре неверных пароля закрывают вход всем). При первом таком входе контроллер пишет в лог предупреждение с адресом прокси |
| `ui.secureCookies` | `auto` | `Secure` у cookie интерфейса: `auto` — когда запрос пришёл по HTTPS по словам доверенного прокси; `always` — всегда (шлюз, адреса которого заранее неизвестны; вход по простому `http://localhost`, как при `kubectl port-forward`, тогда работает в Chrome и Firefox, но не в Safari); `never` |
| `metrics.enabled` | `false` | `/metrics` для Prometheus у копий и контроллера на отдельном порту 9091 только для чтения (порт контейнера `metrics`); см. [Метрики](#метрики). Смена значения пересоздаёт поды (копии — выпуском версии) |
| `metrics.from[]` | — (все) | кто может читать порт метрик (NetworkPolicyPeer) |
| `metrics.podAnnotations` | `true` | добавить `prometheus.io/scrape`, `prometheus.io/port`, `prometheus.io/path` подам копий и контроллера |
| `controller.replicas` | `2` | копии контроллера (одна ведущая) |
| `controller.resources`, `nodeSelector`, `tolerations`, `priorityClassName` | 10m/32Mi, предел 128Mi | |
| `controller.pollInterval`, `degradeOn[]` | `5s`, — | |
| `deletion.releaseSlots`, `timeout` | `true`, `5m` | снять места у агентов перед удалением (финализатор), а также у агента сервера, убранного из `servers` (отсчёт — от того, как его убрали; [Эксплуатация](#эксплуатация), «Как убрать сервер») |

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
| `copies.pending`: `from`, `to`, `blockedBy`, `notBefore`, `message` | изменение числа копий, которое принято, но ждёт: шаг (`to`; уменьшение идёт по одной копии), код причины от контроллера (`interval`, `converging`, `rollout`, `not_ready`, `verdict`, `config_wait`, `dry_run`… — `docs/reference.ru.md`, `plan.blocked_by`), самое раннее время, если оно известно заранее, и словами: «число копий 2 → 3: ждёт, не раньше 14:02:10 UTC — между изменениями не меньше 2 мин (spec.copies.changeInterval)». Нет поля — ничего не ждёт. При вердикте `ok` его называет и `message`; `Progressing` — True с причиной `ScalingPostponed` (кроме `dry_run`: при `spec.copies.manage: false` ждать нечего) |
| `version` | версия, на которой работают копии (метка их шаблона пода: тег образа или начало дайджеста; `VERSION` в `kubectl get egress`). Во время выпуска остаётся прежней, пока не заработает копия новой версии (у пробной копии есть под), затем — новая: меняется один раз за выпуск и не возвращается, в том числе пока контроллеры заменяются или перезапускаются (с 1.10.0, #92; раньше это была версия шаблона: новая с момента его записи). Выпускаемая версия — `rollout.target` |
| `rollout.phase`, `target`, `canary`, `updated`, `total`, `hint`, `message` | выпуск; `hint` — команда подтверждения. Пока только что запущенный контроллер (его заменяет, например, обновление оператора) не прочитал StatefulSet, остаётся последняя известная фаза; у объекта без неё — `unknown`, но не `off` («выпуск не ведётся»). `pending` (с 1.10.0, в том числе от самого оператора): оператор записал новый шаблон подов экземпляров, а контроллер ещё сообщает прежнюю цель в покое (`idle`/`done`) — или не сообщает выпуск вовсе, потому что его заменяет то же обновление (недоступен, только что запущен, фаза ещё неизвестна): тогда сохраняемая фаза — `pending`, а не `done`, если шаблон не тот, на котором контроллер был в покое в последний раз (оператор сравнивает хеш шаблона из последнего отчёта; только что ставшая ведущей реплика оператора сравнивает версию с сохранённой `target`), — или контроллер приводит набор к новому шаблону (тогда `pending` говорит он сам, обычно около секунды); `target` — новая версия с момента записи шаблона, пока контроллер не сообщит `canary` или другую фазу выпуска. Поэтому обновление оператора или смена `spec.image` показывает `done` (прежняя цель) → `pending` (новая цель, хотя бы одно обновление статуса, около 5 с) → `canary`. С 1.10.0 фаза одной цели движется только вперёд — `pending`, `canary`, затем `verify`, `waiting_promotion` и `promoting`, — а `pending` показывается не меньше 3 с до более поздней фазы той же цели: отчёт о более ранней фазе (реплика оператора или контроллер, отставшие от других; только что запущенный контроллер, который ещё не прочитал список подов и не знает, сколько обновлено, — до этого он говорит `unknown`) оставляет уже показанные фазу, счётчики и `version`, а не даёт `canary` → `pending` → `canary` или `idle` со всеми обновлёнными посреди выпуска |
| `servers[]`: `name`, `state`, `healthy`, `total`, `exitIP`, `exitCountry`, `agentReachable`, `agentJoin`, `agentJoinMessage`, `introducing`, `abnormalRatio`, `slowRatio`, `slotsExpireAt` | выходы по всем копиям; `slotsExpireAt` (с 1.9.0) — задано только пока агент недоступен или не пускает контроллер (обратный отсчёт; в обычной работе пусто — текущая аренда в `/status` контроллера, `upstreams[].agent.lease_expires_at`): когда истекут места этого кластера там, если до него не достучаться (аренда тем временем не продлевается; меньше чем за четверть срока или 6 ч причина `Ready` — `AgentUnreachable` с событием Warning); `abnormalRatio` / `slowRatio` — доля соединений через сервер за последний час, оборвавшихся после установления / получивших первый байт позже 8 с, в целых процентах (`"2%"`), только при не менее чем 50 соединениях за час и контроллере 1.9.0 (подробности и как читать — `docs/reference.ru.md`, «Статистика соединений по серверам»; целые проценты не дают переписывать объект на каждом опросе); `agentJoin` — что работающий контроллер видел по токену регистрации (`joined`, `failed`; пусто — не понадобился или ещё не предъявлен); `introducing` — сервер, добавленный в работающий объект и ещё не побывавший здоровым на всех копиях: его неполадки пока не считаются (вердикт остаётся `ok`, `Progressing` `ChangeInProgress`), хотя его `state` — `down`, пока не станет здоров его первый туннель, обычно одну-две минуты (`docs/reference.ru.md`, `upstreams[].introducing`: что вердикт всё же учитывает), одно событие Normal `ServerAdded`, когда он появляется, и одно `ServerIntroduced`, когда он здоров везде |
| `peers.cluster`, `clientSecretName`, `clientKeyFingerprint`, `servers`, `serversReachable` | связь с агентами: кластер, выданный контроллеру (появляется после применения; не меняется, пока объект заблокирован), и отпечаток — оба прописать агенту |
| `peers.clientIdentityKind`, `peers.clientIdentity` | как агенты должны узнавать кластер; решает сертификат контроллера: `key` (по `clientKeyFingerprint`: самоподписанный сертификат — пара, которую создаёт оператор, или закреплённая пара в `spec.peers.clientSecretName`) или `uri` / `cn` (по `clientIdentity`, URI SAN или Common Name сертификата, выпущенного центром: он переживает перевыпуск, отпечаток — нет). У контроллера старше 1.9.0 пусто |
| `peers.registerCommand` | готовая команда, которая регистрирует кластер у агента bannin, — на VPN-сервере от root: `bannin client add -name <кластер> -key <отпечаток> -cluster <кластер> -max-slots <n> -source <address>` (с сертификатом от центра — `-uri <URI SAN>` или `-cn <CN>` вместо `-key`, как говорит `clientIdentityKind`; агент доверяет этому центру). `-max-slots` — предел мест, который предлагает этот объект (`max(2 × count, count + подходящие ноды)`, не меньше 4, с округлением вверх до кратного 4, не больше 250; пока объект живёт, только растёт; «Предел, который предлагает статус» в [Несколько кластеров Kubernetes на одном VPN-сервере](#несколько-кластеров-kubernetes-на-одном-vpn-сервере)). `<address>` в этом поле так и остаётся заглушкой: замените его адресом, с которого подключается кластер (контроллер не может его знать: это внешний адрес нод или их NAT, каким его видит сервер; `bannin rejected` на сервере покажет адреса, которые его агент только что отклонил; с 1.9.0 — и ключи (или CN и URI SAN сертификатов), которые он отклонил с допущенного адреса, с командой для каждого: кластер ещё не зарегистрирован или объект удалён и создан заново — его новый ключ регистрируется этой командой с `-update`). Команды `bannin client add -update …` в отказах (`peers.refused[]`) и предупреждениях о пределах (`peers.limitWarnings[]`) вместо неё несут настоящие имя клиента, его кластеры и адреса, как их сообщает агент (агент старше 1.8.0-rc.17 их не сообщает — тогда и там `<address>`). Остаётся, и когда все агенты принимают кластер: это и команда для сервера, добавленного позже. Нужна ли она сейчас, говорят `peers.unregistered` и причина `Ready`; `status.message` называет команду, только пока какой-то сервер отказывает |
| `peers.unregistered` | серверы, чей агент отвечает, но пока не пускает кластер (ключ там не зарегистрирован или адрес не допущен): на них выполнить `registerCommand`. Пусто — регистрировать нечего |
| `peers.refused[]` | серверы, чей агент пускает кластер, но отказывает в местах некоторым копиям, по записи на сервер и причину: `server`, `reason` (как причина `Ready`: `AgentSlotLimit`, `AgentServerFull`, `AgentClusterNotAllowed`, `AgentReadOnly`, `AgentAddressExhausted`, `AgentKeyInUse`, `AgentRequestInvalid`, `AgentServerError`, `AgentBusy`, `AgentRefused`), `code` (код ошибки агента), `instances`, `message` (что не так и команда для сервера, например `bannin client add -update … -max-slots 8`). Пусто — ни один агент не отказывает |
| `peers.limitWarnings[]` | до того, как в предел упрутся: серверы, где предел мест клиента этого кластера ниже `-max-slots` из `registerCommand` (`reason` `AgentSlotLimitLow`) или запас под пределом агента для всех клиентов слишком мал (`AgentServerSlotsLow`): `server`, `reason`, `message` (числа и команда с `-update` или ключ конфига; одно событие Warning, когда появляется). Ни в чём ещё не отказано. Пусто — пределов хватает |
| `peers.slotsHeldAt` | серверы, у агента которых контроллер сообщал о местах этого кластера; хранится, пока живёт объект: при удалении неотвечающего агента ждут, только если он здесь есть; убранный сервер остаётся здесь, пока контроллер не сообщит, что его места сняты |
| `peers.leaving[]`: `server`, `agentURL`, `serverName`, `pins`, `since` | серверы, убранные из `spec.servers`, чьи места этого кластера контроллер снимает у их агента: адрес агента, имя в его сертификате и отпечатки его ключа (открытые значения, не секрет; агента проверяет и `spec.peers.caSecretRef`, если задан), которых в spec больше нет, и когда сервер убрали. Хранится, пока контроллер не сообщит о снятии или пока не пройдёт `deletion.timeout` от `since`; нет поля — ни один сервер не убирается ([Эксплуатация](#эксплуатация), «Как убрать сервер») |
| `firstReadyTime` | когда объект впервые был готов (вердикт ok); пусто — ещё ни разу. До этого запуск объекта своих событий не пишет (ниже) |
| (объект, созданный заново) | объект, удалённый и созданный заново с тем же именем, показывает только то, что говорит его собственный контроллер (с 1.9.0): контроллер прежнего объекта, ещё несколько секунд завершающийся за тем же Service, узнаётся по UID объекта, который он сообщает (`controller.object_uid`), и его ответ не берётся — объект показывает состояние контроллера, который ещё не ответил (`ControllerStarting`), но никогда не вердикт и не ключ прежнего объекта; поды экземпляров прежнего объекта новый контроллер тоже не опрашивает. Контроллер старше 1.9.0 UID не сообщает, и его ответ берётся как есть |
| `controller.readyReplicas`, `statusURL`, `lastPollTime`, `pollError` | контроллер копий |
| `conditions[]` | `Reconciled` (объекты применены; `InvalidSpec`, `ApplyFailed`, `OwnedByOther`, `WaitingForPrevious`, `PeersClusterConflict`), `Ready` (вердикт ok; пока кластер не зарегистрирован у агента — мест у него там ещё не было, — `AwaitingRegistration` с командой в сообщении: Ready False, Degraded False, вердикт unknown, пока нет здоровых туннелей, событие Normal; агент, который перестал пускать кластер, у которого там уже были места, говорит почему — `NotRegisteredAtAgent`, `AgentSourceNotAdmitted` — или `AgentUnreachable`, с командой в сообщении, вместо `NoHealthyTunnels`; агент, который пускает кластер, но отказывает в месте, даёт причину — `AgentSlotLimit`, `AgentServerFull`, `AgentClusterNotAllowed`, `AgentReadOnly` и другие из `peers.refused` — и тогда, когда остальные копии работают; на миг между запуском контроллера и его первым обращением к агенту — `AgentNotAskedYet` при Ready Unknown; от момента, когда агент впустил кластер, — или от запуска — до первого исправного туннеля, не больше 3 мин, `TunnelsStarting`: Ready False, Degraded False, событие Normal, без тревоги; он покрывает и остальной первый запуск в те же 3 мин — экземпляров нового объекта ещё нет, потом часть поднялась, а другие ещё не появились, не отвечают, не готовы или ждут места, — пока вердикт ни разу не был ok), `Progressing` (`RolloutInProgress`, `RolloutWaitingPromotion`, `ChangeInProgress`, `ScalingPostponed`, `Stable`), `Degraded`, `CapacityLimited` (`ScalingCapacity` — запрошено копий больше, чем помещается на нодах: выход работает меньшим числом; `CapacityFits`) |

`kubectl get egress` (`-A` — по всем namespace): VERDICT, READY, VERSION,
ROLLOUT, REASON (причина условия `Ready`: `AllHealthy`,
`AwaitingRegistration`, …), AGE; с `-o wide` — ещё MODE. READY — готовые копии из
запрошенного числа: при `spec.copies.count: 4` и трёх нодах, способных
принять копию, там `ok` и `3/4` (выход работает, одной копии негде встать;
причина — в условии `CapacityLimited`). События (`kubectl describe
egress`) — смена причины `Ready`/`Reconciled`/`CapacityLimited`, созданные Secret,
снятие мест при удалении, `ScalingPostponed` (Normal, одно на каждое
изменение числа копий, которое ждёт: что, почему, до какого времени). Запуск нового объекта — не новость: пока объект
ни разу не был готов (`firstReadyTime`), причина `Ready` поднимающегося
объекта — `ControllerUnreachable` / `ControllerStarting` (Service
контроллера создан только что, контроллер только запустился),
`NoAnswerYet`, `AgentNotAskedYet`, `NoHealthyTunnels` и подобные, пока
поднимаются копии и их туннели (в том числе сразу после регистрации у
агента), — пишет событие, только если держится 3 минуты. Поэтому первая
установка показывает состояние регистрации (`AwaitingRegistration`,
событие Normal, или `AgentUnreachable`), а затем `AllHealthy`; статус
и условия по-прежнему говорят о каждом шаге; `reason` — тот же
машинный код. Готовые команды в `status.rollout.hint` и в событиях — с
namespace объекта (`kubectl -n <ns> …`).

Причины событий, которые пишет оператор (`kubectl get events --field-selector
reason=<причина>`):

| Причина | Тип | Когда |
|---|---|---|
| `Reconciled` | Normal | объекты снова применены после отказа или сбоя (смена причины `Reconciled`) |
| `InvalidSpec` | Warning | объект не применён: неверная или небезопасная spec (поле названо) |
| `ApplyFailed` | Warning | объект не удалось применить (API отказал) |
| `OwnedByOther` | Warning | объект с таким именем принадлежит чему-то другому |
| `WaitingForPrevious` | Normal | (с 1.9.0) объект с таким именем ещё принадлежит удалённому прежнему Egress с тем же именем (удалён и сразу применён снова); оператор ждёт, пока Kubernetes его уберёт, и создаёт свой. Через 2 мин — `OwnedByOther` (Warning) |
| `PeersClusterConflict` | Warning | другой Egress этого кластера использует тот же `peers.cluster` |
| `SecretCreated` | Normal | оператор создал Secret (ключ сессий веб-интерфейса) |
| `ClientKeyGenerated` | Normal | оператор создал клиентскую пару ключей peers (новый объект или Secret удалён) |
| `ControllerUnreachable`, `ControllerStarting` | Warning | причина `Ready`, пока контроллер не отвечает или только запустился (для нового объекта придерживается, см. выше) |
| `AllHealthy` | Normal | вердикт снова ok |
| `VerdictDegraded` | Warning | вердикт не ok, а вид проблемы контроллер не назвал |
| любой вид проблемы контроллера в CamelCase (`NoHealthyTunnels`, `UpstreamDown`, `NotRegisteredAtAgent`, `AgentSlotLimit`, …) | Warning | причина `Ready`, когда вердикт не ok ([docs/reference.ru.md](reference.ru.md), «Вердикт») |
| `AwaitingRegistration` | Normal | кластер ждёт регистрации у агента; в сообщении — команда |
| `TunnelsStarting` | Normal | агент впустил кластер (или объект только что создан), туннели поднимаются — и сами экземпляры, один за другим, пока все не будут готовы; у ни разу не готового объекта придерживается, как другие причины запуска |
| `ScalingCapacity` | Warning | запрошено больше копий, чем могут принять ноды (`CapacityLimited` True) |
| `CapacityFits` | Normal | копии снова помещаются на ноды |
| `ScalingPostponed` | Normal | изменение числа копий ждёт (что, почему, до какого времени) |
| `AgentJoined` | Normal | агент зарегистрировал этот кластер по токену регистрации |
| `AgentJoinFailed` | Warning | агент отказал в токене регистрации |
| `ServerAdded` | Normal | сервер, добавленный в работающий объект, вводится |
| `ServerIntroduced` | Normal | этот сервер здоров на всех копиях |
| `AgentSlotLimitLow`, `AgentServerSlotsLow` | Warning | лимит мест у агента ниже, чем может понадобиться объекту (`status.peers.limitWarnings`) |
| `SlotsReleasing` | Normal | удаление: контроллер снимает места у агентов; сервер, убранный из `servers` (назван): контроллер снимает места у его агента |
| `SlotsReleased` | Normal | удаление: места сняты; убранный сервер (назван): его места сняты или этому контроллеру снимать там нечего (сообщение говорит, что из двух) |
| `SlotsReleaseSkipped` | Normal | удаление: места не снимаются (`deletion.releaseSlots: false`, нет управляемых подключений или кластер peers ни разу не применялся); убранный сервер (назван): его места не снимаются (`deletion.releaseSlots: false`, с командой, которая их снимает, или кластер peers ни разу не применялся) |
| `SlotsReleaseTimeout` | Warning | удаление: места не сняты за `deletion.timeout`; объект всё равно удаляется, остальное снимет аренда у агента. Убранный сервер (назван): о снятии не сообщили за `deletion.timeout` от того, как его убрали (агент не отвечает или контроллер старше 1.9.0); в сообщении команда, которая снимает оставшееся |
| `SlotsReleaseAbandoned` | Warning | удаление: Deployment контроллера тоже удаляется (удаление namespace, foreground), поэтому снятия ждали недолго; объект всё равно удаляется, остальное снимет аренда у агента |

Причины `Progressing` (`RolloutInProgress`, `RolloutWaitingPromotion`,
`ChangeInProgress`, `Stable`) есть только в условии, событий не пишут.

### Клиенты вне сетей по умолчанию

По умолчанию `spec.proxy.allowedClients` — сети RFC 1918 и `fc00::/7`.
Поды в общем адресном пространстве `100.64.0.0/10` (EKS с custom
networking, некоторые установки GKE) получают отказ 403, пока диапазон не
добавлен. Список заменяет значение по умолчанию целиком, поэтому повторите
сети, которые остаются:

```yaml
spec:
  proxy:
    allowedClients: [10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10, fc00::/7]
```

`100.64.0.0/10` нет в значении по умолчанию намеренно: это и диапазон NAT
операторов связи и Tailscale, а значение по умолчанию у существующего
объекта не должно расширяться при обновлении. Лучше уже: достаточно сети
подов кластера (`kubectl get nodes -o jsonpath='{.items[*].spec.podCIDR}'`
или настройки CNI).

### Несколько точек выхода

Один оператор ведёт сколько угодно объектов `Egress` — в одном namespace или
в разных (в пределах своего [режима наблюдения](#раскладка-и-режимы-наблюдения)).
Каждый объект — отдельная точка выхода и получает рядом с собой:

| | У объекта `nl` в namespace `egress` |
|---|---|
| копии (StatefulSet или DaemonSet), их PDB, NetworkPolicy | `nl`, `nl-node`, `nl-clients` |
| Service прокси | `nl`: `http://nl.egress.svc:8888` (HTTP CONNECT), `socks5://nl.egress.svc:1080` |
| контроллер (Deployment, Service, ServiceAccount, RoleBinding) | `nl-controller` |
| ключ клиента для агентов bannin | Secret `nl-peers-client`, `status.peers.clientKeyFingerprint` |
| кластер мест (имена мест у агентов) | `egress-nl-<id>`, `status.peers.cluster` |
| веб-интерфейс (при `spec.ui.enabled`) | Service `nl-controller-ui` |

Общего у объектов нет ничего, кроме оператора: сбой, выпуск версии или
смена числа копий одного выхода другой не задевает. Приложение выбирает
выход адресом прокси. Два выхода в namespace `egress`, каждый через свой
VPN-сервер (`bannin egress` на каждом сервере печатает его элемент
`spec.servers`):

```sh
kubectl create namespace egress
for x in nl de; do
  printf 'apiVersion: watari.ifzenelse.space/v1alpha1\nkind: Egress\nmetadata:\n  name: %s\n  namespace: egress\nspec:\n  servers:\n' "$x" > "$x.yaml"
  ssh "root@vpn-$x.example.com" bannin egress >> "$x.yaml"
done
kubectl -n egress apply -f nl.yaml -f de.yaml
```

**Регистрация — у каждого объекта своя.** У каждого объекта свой ключ
клиента и свой кластер мест, поэтому каждый регистрируется у каждого своего
агента своей командой — `status.peers.registerCommand` этого объекта (или
своим токеном регистрации в `servers[].agent.joinTokenSecretRef`):

```sh
kubectl -n egress get egress nl -o jsonpath='{.status.peers.registerCommand}{"\n"}'   # на vpn-nl, от root
kubectl -n egress get egress de -o jsonpath='{.status.peers.registerCommand}{"\n"}'   # на vpn-de, от root
```

Несколько объектов могут работать с одним VPN-сервером (оба указывают его в
`spec.servers`, например вторым сервером на случай отказа): каждый — свой
клиент этого агента и занимает там свои места, по числу своих копий
(`clients[].max_slots` ограничивает каждого клиента отдельно,
`peers.max_slots` — всех вместе; таблица мест — в [Несколько кластеров
Kubernetes на одном VPN-сервере](#несколько-кластеров-kubernetes-на-одном-vpn-сервере)).
Кластеры мест по умолчанию (`egress-nl-3fa9c1`, `egress-de-3fa9c1`)
различаются сами. Общего кластера мест на одном агенте у двух объектов быть
не может — каждый контроллер удалял бы места другого, — поэтому более новый
из двух таких объектов оператор не применяет (`Reconciled=False`, причина
`PeersClusterConflict`, см. [Несколько объектов](#несколько-объектов)).

**Как их видеть.** `kubectl get egress -A` показывает все выходы с
вердиктами. Поды одного объекта (копии и контроллер):
`kubectl -n egress get pods -l app.kubernetes.io/instance=nl`; только его
копии — добавьте `app.kubernetes.io/name=watari`; поды всех объектов —
`kubectl get pods -A -l app.kubernetes.io/part-of=watari`. Уведомления
называют объект (`notifications.telegram.prefix` по умолчанию — имя
объекта).

**Клиенты в других namespace.** NetworkPolicy каждого объекта пускает поды
namespace самого объекта; другие namespace перечислите в
`spec.proxy.networkPolicy.from` каждого объекта, который должен их
обслуживать.

**Веб-интерфейс нескольких объектов снаружи.** Значения чарта `uiIngress` и
`uiHTTPRoute` публикуют веб-интерфейс одного объекта каждое (`egressName`,
`egressNamespace`), а второй релиз чарта поставил бы второй оператор. Для
остальных объектов создайте Ingress (или HTTPRoute) руками, по одному на
объект, на его Service `<объект>-controller-ui`, порт `ui`:

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: de-controller-ui
  namespace: egress
spec:
  tls: [{secretName: de-ui-tls, hosts: [de.watari.example.com]}]
  rules:
    - host: de.watari.example.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend: {service: {name: de-controller-ui, port: {name: ui}}}
```

Правила те же, что для `uiIngress`: TLS на Ingress, а в этом объекте —
`spec.ui.trustedProxies` (или `spec.ui.secureCookies: always`)
([Веб-интерфейс](#веб-интерфейс)).

### Несколько объектов

Объекты независимы (свои копии, контроллер, ServiceAccount, имена) — в
одном namespace или в разных; два объекта с одним именем в разных
namespace не мешают друг другу (на уровне кластера — только субъект
`<namespace>/<имя>-controller` в привязке чтения нод). Ограничения:
имена производных объектов не должны совпадать с чужими или ничьими,
например с объектами файловой установки (тогда `OwnedByOther`, ничего не
трогается). Объект, удалённый и сразу применённый снова, — не совпадение:
производные объекты удалённого (их владелец — Egress с тем же именем и
другим UID, или они сами удаляются) оставляются сборщику мусора, и оператор
спокойно ждёт их ухода (`WaitingForPrevious`, событие Normal; `OwnedByOther`,
если через 2 мин они ещё на месте) — для всех видов объектов, которые он
создаёт и может читать. Исключение — порождаемые Secret (пара ключей
клиента, ключ сессий интерфейса): оператор может только создавать Secret, но
не читать их, поэтому не может узнать, чей существующий. Если объект нашёл
другой производный объект удалённого и сам этот Secret не создавал, оператор
считает Secret тоже прежним и так же ждёт его ухода, затем создаёт новый
(новый ключ); иначе (объект прежней версии оператора, перезапуск оператора)
пользуется существующим Secret, как прежде.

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
| без `clusterName` (как в чарте по умолчанию) | `<основа>-<id>` | `watari-watari-3fa9c1` / `team-a-watari-3fa9c1` |
| параметр оператора `clusterName: east` | `<clusterName>-<основа>` | `east-watari-watari` / `east-team-a-watari` |
| без `clusterName`, и читать идентификатор оператору нельзя | `<основа>` | `watari-watari` / `team-a-watari` |

- `<основа>` — всегда `<namespace>-<имя>` (и когда namespace назван так же,
  как объект: `watari` в `watari` даёт `watari-watari`), так что по значению
  видно, чьё это место;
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
- агент допускает не больше 40 символов. Более длинное значение по
  умолчанию не сокращается (обрезанное имя могло бы совпасть с чужим и уже
  не говорило бы, чьё оно): объект не применяется, `Reconciled=False` с
  причиной `InvalidSpec` и сообщением, которое называет значение и просит
  задать `spec.peers.cluster`. С идентификатором на `<namespace>` и `<имя>`
  вместе остаётся 32 символа (`team-payments-prod` + `egress-europe`
  помещаются); с `clusterName` — 39 минус его длина.

**Работающий объект сохраняет своё значение.** `status.peers.cluster` —
это память: получив кластер, объект сохраняет его, пока его не пересоздадут,
что бы ни давало значение по умолчанию сейчас — появилось или отнято право
читать идентификатор, позже задан `clusterName`, обновление оператора с
другой формой значения по умолчанию. Кластер, сменившийся
под работающим контроллером, оставил бы его места у агентов под старым
именем, не получил бы новых под новым (клиент у агента зарегистрирован на
старое) и при удалении снял бы только новое имя. Значение меняется только
по вашей просьбе — через `spec.peers.cluster`, по порядку из «Перевести
работающий объект на другой кластер» ниже. Если затем убрать
`spec.peers.cluster`, остаётся выданное им значение.

### Клиентский сертификат от центра

Рекомендуемая схема для боевой установки ([справочник](reference.ru.md#рекомендуемая-схема)):
контроллер предъявляет короткоживущий клиентский сертификат от вашего центра
(перевыпускается ежедневно, например cert-manager или Vault), агент
проверяет его центром (`tls.mode: ca`) и оставляет свой самоподписанный ключ,
который объект закрепляет отпечатком. Сторона агента по шагам: README
bannin, «Быстрый старт: клиентский сертификат от центра» (`bannin/README.ru.md`).

1. Клиентский сертификат — в Secret `kubernetes.io/tls` в пространстве имён
   объекта, с URI SAN (или только CN) и `clientAuth`; например, с
   cert-manager и выпускающим `bannin-client-ca`, сертификат центра которого —
   `client-ca.crt` агентов:
   ```yaml
   apiVersion: cert-manager.io/v1
   kind: Certificate
   metadata: {name: watari-peers-client, namespace: watari}
   spec:
     secretName: watari-peers-client
     duration: 24h
     renewBefore: 8h
     privateKey: {algorithm: ECDSA, size: 256, rotationPolicy: Always}
     usages: [client auth, digital signature]
     uris: ["spiffe://example.com/watari/east"]
     issuerRef: {name: bannin-client-ca, kind: ClusterIssuer}
   ```
2. Объект называет этот Secret вместо того, чтобы оператор создал пару, и
   закрепляет каждого агента отпечатком, который выводит `bannin egress`
   (`agent.pins`: сертификат агента самоподписанный, поэтому
   `peers.caSecretRef` не нужен):
   ```yaml
   spec:
     peers:
       clientSecretName: watari-peers-client
     servers:
       - name: vpn1
         endpoint: "vpn1.example.com:33355"
         serverPublicKey: "…"
         agent:
           url: "https://vpn1.example.com:7443"
           pins: ["sha256:…"]                  # из bannin egress на этом сервере
   ```
3. Зарегистрируйте кластер на каждом агенте по удостоверению сертификата, а не
   по его ключу: `status.peers.registerCommand` содержит `-uri` (или `-cn`),
   когда сертификат контроллера выпущен центром. На VPN-сервере от root, с
   адресом из `bannin rejected`:
   ```sh
   bannin client add -name watari-watari-3fa9c1 -uri spiffe://example.com/watari/east -cluster watari-watari-3fa9c1 -max-slots 4 -source 198.51.100.7/32
   ```
   Контроллер сам подхватывает каждый перевыпущенный сертификат; агенты
   принимают новый ключ без новой регистрации. Регистрация с `-key`
   перестала бы работать при следующем перевыпуске.

### Несколько кластеров Kubernetes на одном VPN-сервере

Два и более кластера Kubernetes, каждый со своим оператором, могут работать
с одним VPN-сервером (одним агентом bannin). В одном кластере Kubernetes
ничто не знает о другом, поэтому разделение настраивается руками, в трёх
местах.

**1. Разные кластеры мест.** Проверка `PeersClusterConflict` другой кластер
Kubernetes не видит, поэтому различаться должны сами значения:

- если ничего не задано, они уже различаются: значение по умолчанию
  заканчивается идентификатором кластера Kubernetes (`watari-watari-3fa9c1` здесь,
  `watari-watari-0b77e4` там; [Кластер мест peers](#несколько-объектов)). Не так в
  двух случаях: оператор, которому нельзя читать
  идентификатор (`watch.mode: own` или `list` с `controllerNodeAccess:
  false`); явные `spec.peers.cluster`, выбранные одинаковыми;
- чтобы значения читались, дайте каждому оператору имя его кластера
  Kubernetes: значение чарта `clusterName` (флаг `-cluster-name`, переменная
  `WATARI_CLUSTER_NAME`; `[a-z0-9-]{1,20}`, с другим значением оператор не
  запускается). Значение по умолчанию становится
  `<clusterName>-<namespace>-<имя>` — `east-watari-watari` и
  `west-watari-watari` для объекта `watari` в namespace `watari`; значение
  длиннее 40 символов не сокращается (объект просит `spec.peers.cluster`, см.
  выше). Следить, чтобы имена были разными, — вам;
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
пропущенное на шаге 1 (в том числе `east` + `eu-a`/`b` против `east-eu` +
`a`/`b`: оба `east-eu-a-b`), проявится ошибкой конфига у агента, а не
потерянными туннелями.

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

**Предел, который предлагает статус** (`-max-slots` в
`status.peers.registerCommand`, `accounts.register_slots` контроллера),
рассчитан на то, чтобы зарегистрировать его один раз, а не поднимать при
каждом наращивании; он нужен, чтобы один кластер не занял общий сервер
целиком. При `n` копиях (`copies.count` в режиме fixed, подходящие ноды в
режиме daemonset):

- `max(2 × n, n + подходящие ноды)`, когда контроллер читает ноды, и
  `2 × n`, когда нет: запас на удвоение числа копий и на смену режима
  (какое-то время существуют оба набора); выкатке лишнее место не нужно;
- не меньше 4, с округлением вверх до кратного 4 (появление ноды не меняет
  команду каждый раз), не больше 250 (столько принимает агент);
- пока объект живёт, он только растёт (`status.peers.registerCommand` —
  память между перезапусками контроллера): ушедшие ноды или временное
  уменьшение его не опускают; опускает только сильно уменьшенный spec
  (новое значение — четверть старого или меньше).

`count: 1` даёт 4, `count: 2` при пяти подходящих нодах — 8, `count: 5`
при тридцати нодах — 36. Он считается на объект; несколько объектов одного
кластера Kubernetes на одном сервере — несколько клиентов, у каждого свой
предел.

**Когда поднимать.** Контроллер читает у агента предел клиента и его
занятость (`GET /v1/peers`, `limits`; агент 1.8.0-rc.17 или новее). Когда
предложение больше зарегистрированного предела, объект говорит об этом до
того, как в него упрутся, — `status.peers.limitWarnings`
(`AgentSlotLimitLow`), одно событие Warning, заметка в `issues[]`
контроллера и веб-интерфейс: «предел мест клиента этого кластера у агента
bannin — 4, занято 3, а этому выходу может понадобиться до 8 …
`bannin client add -update … -max-slots 8`». Выполните эту команду на
сервере (`-update` заменяет файл клиента; команда повторяет его имя,
кластеры и адреса, как их сообщает агент). Если в предел всё же упёрлись,
агент отказывает в месте, и объект говорит `AgentSlotLimit` с той же
командой (`status.peers.refused`); больше ничего не прерывается: новая
копия не получает туннель к этому серверу, остальные работают.

**На клиента и на весь агент.** `clients[].max_slots` (предел выше)
ограничивает одного клиента; `peers.max_slots` (по умолчанию 32, не больше
250) — всех клиентов агента вместе, и проверяется тоже. Сумма пределов
клиентов должна укладываться в `peers.max_slots` и в свободные адреса
подсети сервера (каждое место занимает один адрес, рядом с записями
людей). Когда запас под `peers.max_slots` меньше, чем этому выходу ещё
может понадобиться, объект тоже предупреждает (`AgentServerSlotsLow`:
поднимите `peers.max_slots` в `/etc/bannin/config.yaml`,
`systemctl reload bannin`); когда в него упёрлись — `AgentServerFull`.

На общем VPN-сервере — по команде на кластер, со значениями из его статуса
(`bannin/README.ru.md`, «Регистрация кластера»); агент сначала проверяет
весь конфиг, а команда сообщает работающему агенту, и тот применяет новый
файл сразу (после правки руками — сам в течение секунды):

```sh
# в кластере east: kubectl -n watari get egress watari -o jsonpath='{.status.peers.clientKeyFingerprint} {.status.peers.cluster}'
bannin client add -name east -key sha256:… -cluster east-watari-watari -max-slots 12
bannin client add -name west -key sha256:… -cluster west-watari-watari -max-slots 12
bannin client list
```

Или по токенам регистрации — с кластеров на сервер ничего не переносится;
каждый кластер получает свой токен со своим кластером мест, пределом и
адресом и кладёт его в Secret из `servers[].agent.joinTokenSecretRef`:

```sh
bannin token create -name east -cluster east-watari-watari -max-slots 12 -source 198.51.100.7/32
bannin token create -name west -cluster west-watari-watari -max-slots 12 -source 203.0.113.9/32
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
    clusters: [east-watari-watari]       # status.peers.cluster в кластере east
    max_slots: 12
  - name: west
    public_key_sha256: ["sha256:…"]
    clusters: [west-watari-watari]
    max_slots: 12
```

**Задать `clusterName` на работающей установке** — значит дать именованную
форму только новым объектам: работающий объект сохраняет кластер из своего
`status.peers.cluster` (см. «Работающий объект сохраняет своё значение»).

**Перевести работающий объект на другой кластер** (`watari-watari-3fa9c1` →
`east-watari-watari`) — это правка его `spec.peers.cluster`: выполняется
проверка конфликта, контроллер получает новый кластер в конфиге и
перезапускается, `status.peers.cluster` меняется следом; объект, удаляемый
в это время, по-прежнему снимает места того кластера, который держит.
Порядок:

1. у каждого агента добавьте новое значение рядом со старым в `clusters`
   того же клиента (`clusters: [watari-watari-3fa9c1, east-watari-watari]`, где первое —
   нынешний `status.peers.cluster`; для
   клиента, зарегистрированного командой: `bannin client add -update -name
   east -key sha256:… -cluster watari-watari-3fa9c1 -cluster east-watari-watari`) —
   до изменения, иначе контроллер получит `forbidden_cluster`;
2. задайте `spec.peers.cluster: east-watari-watari`; проверьте `status.peers.cluster`;
3. места заводятся заново под новыми именами, и сначала должны уйти старые:
   ключи у копий прежние, а ключ, который ещё лежит в другом месте, агент не
   принимает (`public_key_in_use` в `issues[]`). Старые места больше никто
   не продлевает, поэтому агент удалит их по окончании аренды (24 ч), и
   тогда контроллер зарегистрирует новые. Чтобы сделать это в выбранное
   время, на VPN-сервере: `bannin delete -cluster watari-watari-3fa9c1 -yes` —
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

### Веб-интерфейс

Контроллер может показывать страницу только для чтения: вердикт, копии,
туннели, выпуск версии, плановые изменения и действующую конфигурацию без
секретов, с живым обновлением. Она ничего не меняет (действия — только
вход и выход). По умолчанию выключена; четыре шага для объекта `watari` в
namespace `watari` из быстрого старта:

1. **Secret с паролем.** Пароль один, без имён пользователей. Либо сам
   пароль (не короче 12 символов):

   ```sh
   kubectl -n watari create secret generic watari-ui --from-literal=password='длинная парольная фраза'
   ```

   либо, лучше, его хеш bcrypt — тогда в Secret пароля нет.
   `watari controller ui-password` спрашивает пароль дважды без эха и
   печатает хеш; запустите его в работающем поде контроллера (в образе
   оператора команда есть) или из образа:

   ```sh
   kubectl -n watari exec -it deploy/watari-controller -- /watari controller ui-password
   # или: docker run --rm -it ghcr.io/ifzenelse-team/watari:v<версия> controller ui-password
   kubectl -n watari create secret generic watari-ui --from-literal=password='<напечатанный хеш $2a$…>'
   ```

   Одинарные кавычки не дают оболочке тронуть `$` в хеше. Контроллер берёт
   первую строку значения: перевод строки в конце (Secret, сделанный
   `--from-file` из файла с ним) не мешает. Если первая строка — хеш
   bcrypt, это хеш, иначе — пароль.

2. **Включить** в объекте:

   ```yaml
   spec:
     ui:
       enabled: true
       passwordSecretRef: {name: watari-ui, key: password}
   ```

   Оператор добавляет подам контроллера порт интерфейса (8080), создаёт
   Service `watari-controller-ui` (`<имя>-controller-ui`, порт 8080) и
   Secret `watari-controller-ui-session` с ключом подписи сессий (если
   `ui.sessionSecretRef` не называет ваш) и открывает порт в NetworkPolicy
   контроллера. Новый пароль в Secret доходит до подов примерно за минуту
   (kubelet обновляет смонтированный файл) и завершает все сессии.

3. **Открыть**:

   ```sh
   kubectl -n watari port-forward svc/watari-controller-ui 8080
   ```

   и перейти на <http://localhost:8080>. По простому HTTP на localhost
   `ui.secureCookies: auto` по умолчанию работает в любом браузере.

4. **За Ingress или Gateway** (значения чарта `uiIngress`, `uiHTTPRoute`;
   сам интерфейс говорит только по HTTP, поэтому выставляйте его только с
   TLS): задайте в `ui.trustedProxies` адреса или сети подов
   Ingress-контроллера или Gateway. Тогда интерфейс доверяет их
   `X-Forwarded-For`/`-Proto`/`-Host`: cookie сессии получает `Secure`
   (запрос был по HTTPS), а предел попыток входа считает каждого клиента по
   его адресу, а не всех — одним адресом прокси (четыре неверных пароля
   заперли бы всех). Где адреса прокси заранее неизвестны,
   `ui.secureCookies: always` ставит `Secure` в любом случае (вход по
   простому `http://localhost` тогда не работает в Safari).

**Две копии.** Контроллер работает двумя копиями за одним Service, и
запрос может попасть на любую. Сессия — подписанная cookie, которую
принимают обе, поэтому вход действует на обеих; в шапке видно, какая копия
ответила и ведущая ли она (ведомая показывает то, что знает только
ведущая, — недавние плановые изменения, тревогу — от ведущей). **Выход** —
кнопкой в шапке: он завершает сессию в браузере и на обеих копиях; cookie,
скопированную до этого, копия, недоступная в тот момент, примет до
`ui.sessionTTL` (по умолчанию 12 ч), поэтому при подозрении на кражу
смените пароль или удалите Secret сессий (оператор создаст новый ключ, и
все сессии закончатся).

`ui.title` (по умолчанию имя объекта), `ui.sessionTTL` и `ui.service` (тип,
метки, аннотации) — в таблице [spec](#spec); полное описание — пределы
входа, cookie, заголовки, языки — в
[reference.ru.md](reference.ru.md#веб-интерфейс).

## Чарт

`charts/watari`, публикуется как `oci://ghcr.io/ifzenelse-team/charts/watari`
(своя страница, на английском: [charts/watari/README.md](../charts/watari/README.md)).
Ставит: CRD (шаблоном, см. ниже), Deployment оператора (2 копии, мягкая
anti-affinity, PDB, пробы, строгий securityContext), ServiceAccount и права
оператора и контроллеров копий, агрегированные роли для объектов `Egress`,
Service метрик; по флагам — ServiceMonitor, PodMonitor и PrometheusRule,
NetworkPolicy оператора, ValidatingAdmissionPolicy, Ingress/HTTPRoute
веб-интерфейса одного объекта. Объекты `Egress` чарт **не** создаёт.
`values.schema.json` проверяет значения: опечатка в ключе — ошибка.

| Значение | По умолчанию | Что |
|---|---|---|
| `global.imageRegistry` | `""` | адрес реестра, который заменяет реестр в `image.repository` (`registry.example.com/watari` → `<imageRegistry>/watari`); важнее реестра, записанного в `image.repository`. Для родительского чарта или зеркала |
| `global.imagePullSecrets` | `[]` | ставятся перед `imagePullSecrets`, повторы убираются; элементы — `{name: …}` или имена |
| `image.repository`, `tag`, `digest`, `pullPolicy` | образ выпуска, appVersion | образ оператора (он же — контроллера и копий по умолчанию). В исходниках адрес — заглушка `registry.example.com/watari`; конвейер выпуска записывает в опубликованный чарт образ выпуска, так что у опубликованного чарта значение по умолчанию — `ghcr.io/ifzenelse-team/watari`. При установке из исходников образ называют явно (`--set image.repository=…`) |
| `imagePullSecrets` | `[]` | секреты для образа подов оператора (поды объекта берут `spec.imagePullSecrets`) |
| `nameOverride`, `fullnameOverride` | `""` | основа имён объектов: по умолчанию имя релиза, если в нём есть `watari`, иначе `<релиз>-watari`; объекты называются `<основа>-operator…`. `nameOverride` заменяет слово `watari` в этом правиле, `fullnameOverride` — основу целиком |
| `commonLabels` | `{}` | метки на всех объектах чарта (не в селекторах подов) |
| `replicaCount` | `2` | |
| `crds.enabled`, `crds.keep` | `true`, `true` | ставить CRD чартом; не удалять при `helm uninstall` |
| `watch.mode` | `all` | `all` — объекты Egress во всех namespace; `own` — только namespace релиза; `list` — namespace из `watch.namespaces` ([Раскладка и режимы наблюдения](#раскладка-и-режимы-наблюдения)) |
| `watch.namespaces` | `[]` | для `list`: namespace (должны существовать; namespace релиза сам не добавляется). В остальных режимах не действует: об этом предупреждает текст после установки |
| `serviceAccount.create`, `name`, `annotations` | `true`, `<основа>-operator` | `create: false` — взять существующий `serviceAccount.name` (тогда он обязателен); роли чарт привязывает к нему в любом случае |
| `rbac.aggregate` | `true` | ClusterRole `<основа>-egress-edit` и `<основа>-egress-view`, ставятся вместе с CRD ([Кто может создавать и менять объекты Egress](#кто-может-создавать-и-менять-объекты-egress)) |
| `controllerNodeAccess` | `true` | чтение нод контроллерами (daemonset и ёмкость): ClusterRole чтения нод и ClusterRoleBinding, список субъектов которого ведёт оператор |
| `allowUnsafeSecurityContext` | `false` | `true` (`WATARI_ALLOW_UNSAFE_SECURITY_CONTEXT`): Egress, у которого `spec.copies.securityContext` / `podSecurityContext` просит `privileged`, добавленные capabilities и подобное, применяется как написан, а не отклоняется; право писать Egress тогда — доступ уровня ноды ([Кто может создавать и менять объекты Egress](#кто-может-создавать-и-менять-объекты-egress)) |
| `clusterName` | `""` | имя этого кластера Kubernetes, `[a-z0-9-]{1,20}` (`WATARI_CLUSTER_NAME`): кластер мест по умолчанию — `<clusterName>-<namespace>-<имя>` вместо `<namespace>-<имя>-<id>` с идентификатором, который оператор читает из кластера. Для нескольких кластеров Kubernetes на одном VPN-сервере не обязателен (идентификаторы и так разные), зато значения читаются; на работающей установке действует только на новые объекты, работающий объект сохраняет свой `status.peers.cluster` ([Несколько кластеров Kubernetes на одном VPN-сервере](#несколько-кластеров-kubernetes-на-одном-vpn-сервере)) |
| `lang`, `logLevel` | `en`, `info` | язык оператора (условия, события, `status.message`) и `spec.language` по умолчанию для объектов, где он не задан |
| `extraArgs`, `extraEnv` | `[]` | дополнительные флаги `watari operator` (например `-resync=30s`) и переменные окружения его контейнера |
| `resources` | 10m/32Mi, предел 128Mi | `requests` и `limits` с `cpu`, `memory`, `ephemeral-storage` |
| `nodeSelector`, `tolerations`, `affinity`, `topologySpreadConstraints`, `priorityClassName` | мягкая anti-affinity по нодам | размещение подов оператора |
| `podAnnotations`, `podLabels`, `terminationGracePeriodSeconds`, `strategy` | `{}`, `{}`, `10`, `{}` | |
| `podSecurityContext`, `securityContext` | не root, 65534, seccomp `RuntimeDefault`; без повышения привилегий, корень только для чтения, без capabilities | ключ со значением `null` убирается: в OpenShift, где ограниченный SCC сам назначает пользователя, — `--set podSecurityContext.runAsUser=null,podSecurityContext.runAsGroup=null` |
| `pdb.enabled` | `true` | PodDisruptionBudget оператора (`maxUnavailable: 1`) |
| `service.annotations` | `{}` | Service метрик |
| `metrics.serviceMonitor.enabled`, `namespace`, `interval`, `scrapeTimeout`, `labels`, `relabelings`, `metricRelabelings` | `false`, namespace релиза, `30s` | метрики оператора; нужны CRD Prometheus Operator ([Метрики](#метрики)) |
| `metrics.podMonitor.*` (те же ключи) | `false` | один PodMonitor для контроллеров и копий объектов с `spec.metrics.enabled` |
| `metrics.prometheusRule.enabled`, `namespace`, `labels`, `disabled`, `runbookURL`, `for.*`, `severity.*`, `thresholds.*` | `false` | правила оповещений ([Правила оповещений](#правила-оповещений)) |
| `metrics.grafanaDashboard.enabled`, `namespace`, `label`, `labelValue`, `labels`, `annotations` | `false`, namespace релиза, `grafana_dashboard`, `"1"` | дашборд Grafana в ConfigMap для sidecar дашбордов Grafana ([Метрики](#метрики)) |
| `networkPolicy.enabled`, `metricsFrom` | `true`, `[]` | NetworkPolicy подов оператора: только входящие на служебный порт 9090 (метрики, пробы), от `metricsFrom` (пусто — от всех); исходящие не ограничены ([NetworkPolicy оператора](#networkpolicy-оператора)) |
| `admissionPolicy.enabled`, `validationActions`, `deniedNamespaces`, `namespaceLabel` | `true`, `[Warn, Audit]`, `kube-system`/`kube-public`/`kube-node-lease`, `""` | ValidatingAdmissionPolicy для контроллеров копий и оператора; `validationActions: [Deny]` включает запрет ([Политики допуска](#политики-допуска)) |
| `uiIngress.enabled`, `egressName`, `egressNamespace`, `host`, `tls`, `className`, `annotations` | выключен | Ingress веб-интерфейса одного объекта, создаётся рядом с ним. `egressName`, `egressNamespace`, `host` и `tls` обязательны: интерфейс слушает обычный HTTP, и Ingress без TLS чарт не отдаёт. Другие объекты — Ingress руками на каждый ([Несколько точек выхода](#несколько-точек-выхода)) |
| `uiHTTPRoute.enabled`, `egressName`, `egressNamespace`, `parentRefs`, `hostnames` | выключен | то же через Gateway API; `egressName`, `egressNamespace` и `parentRefs` обязательны (TLS — у слушателя Gateway) |

**CRD — шаблоном, а не в `crds/`.** Каталог `crds/` Helm ставит только
при первой установке и никогда не обновляет — новая версия схемы не
доехала бы до кластера с `helm upgrade`. Шаблон обновляется вместе с
чартом; аннотация `helm.sh/resource-policy: keep` (`crds.keep`) не даёт
`helm uninstall` удалить CRD (с ним удалились бы все объекты Egress и,
каскадом, их копии). Кто ведёт CRD сам (GitOps, `kubectl apply -f
deploy/crd/egresses.yaml`) — `crds.enabled: false`.

**Чарт не создаёт объекты Egress.** CRD — шаблон того же релиза, поэтому
Helm проверял бы такой объект раньше, чем появится CRD (первая установка
падала бы с `no matches for kind "Egress"`), а `helm uninstall` удалял бы
объект вместе с оператором, который уже не смог бы освободить его места.
Применяйте объект отдельно: `kubectl apply` или единица GitOps, зависящая от
релиза ([GitOps](#gitops)).

**Публикация.** На теге `vX.Y.Z` конвейер выпуска упаковывает чарт
(версия и appVersion — из тега, образ по умолчанию и сведения для Artifact
Hub переписаны на образ выпуска), проверяет получившийся архив (lint,
рендер, образ по умолчанию) и кладёт его OCI-артефактом в реестр проекта:
`oci://ghcr.io/ifzenelse-team/charts/watari:X.Y.Z`; образ —
`ghcr.io/ifzenelse-team/watari:vX.Y.Z`. Оба подписаны.

### Имена и несколько релизов

Объекты в namespace названы по релизу (`<основа>-operator`,
`<основа>-operator-lease`), и объекты уровня кластера тоже: ClusterRole
`<основа>-operator`, `<основа>-operator-controller`,
`<основа>-operator-controller-nodes`, `<основа>-egress-edit`,
`<основа>-egress-view` и политики допуска. Двум релизам с одним именем в
разных namespace понадобились бы одни и те же объекты уровня кластера. Helm
вторую установку не пустит (`invalid ownership metadata …
meta.helm.sh/release-namespace`); средство GitOps, которое рендерит чарт
само, этого не проверяет, и релизы затирали бы друг друга. Дайте второму
релизу другое имя или `fullnameOverride`.

Namespace в эти имена не входит, и для существующих релизов так и
останется: RoleBinding каждого контроллера копий ссылается на роль
контроллера по имени (`roleRef` изменить нельзя, а оператор может такие
привязки только создавать), а ClusterRoleBinding чтения нод хранит
субъектов, которых ведёт оператор. Переименование при обновлении лишило бы
прав все работающие контроллеры. По той же причине не меняйте
`nameOverride`, `fullnameOverride` и имя релиза у установки, в которой есть
объекты.

### Проверка подписей, установка без доступа в интернет

Чарт и образ подписаны cosign (без ключа) конвейером выпуска тега; у образа
есть ещё SBOM и свидетельство о происхождении сборки.

```sh
identity=https://github.com/ifZenElse-team/watari/.github/workflows/release.yml@refs/tags/v<версия>
issuer=https://token.actions.githubusercontent.com
cosign verify ghcr.io/ifzenelse-team/charts/watari:<версия> \
  --certificate-identity "$identity" --certificate-oidc-issuer "$issuer"
cosign verify ghcr.io/ifzenelse-team/watari:v<версия> \
  --certificate-identity "$identity" --certificate-oidc-issuer "$issuer"
```

Каждая команда печатает дайджест, который проверила. Чтобы поставить ровно
проверенное, закрепите оба:

```sh
helm install watari oci://ghcr.io/ifzenelse-team/charts/watari@sha256:<дайджест чарта> \
  -n watari-system --create-namespace --set image.digest=sha256:<дайджест образа>
```

С `image.digest` оператор, контроллеры копий и (если `spec.image` не говорит
иного) копии скачиваются по этому дайджесту. Тег в такой ссылке — только
имя: оператор пишет его в шаблоны подов контроллеров и копий как версию своей
сборки (`…:v1.9.3@sha256:<дайджест>`), с каким бы тегом он ни был запущен
(с 1.9.3). При GitOps новый дайджест может попасть в релиз на несколько
секунд раньше нового чарта (и его тега); одна и та же сборка, запущенная
сначала под прежним тегом, а затем под своим, выдаёт одинаковые шаблоны и
конфигурацию, так что контроллеры и копии выкатываются один раз.

Для кластера без доступа к ghcr.io скопируйте оба артефакта в свой реестр и
укажите чарту на копию:

```sh
crane copy ghcr.io/ifzenelse-team/watari:v<версия> registry.example.com/mirror/watari:v<версия>
helm pull oci://ghcr.io/ifzenelse-team/charts/watari --version <версия>
helm push watari-<версия>.tgz oci://registry.example.com/mirror/charts

helm install watari oci://registry.example.com/mirror/charts/watari --version <версия> \
  -n watari-system --create-namespace \
  --set image.repository=registry.example.com/mirror/watari \
  --set 'imagePullSecrets[0].name=registry-credentials'
```

`crane copy` копирует обе архитектуры и сохраняет дайджест. Секрет образа из
чарта — для подов оператора; поды объекта живут в его namespace и берут свой
из `spec.imagePullSecrets`.

### Обновление

```sh
helm upgrade watari oci://ghcr.io/ifzenelse-team/charts/watari --version <новая версия> -n watari-system \
  --reset-then-reuse-values
```

**Переход с установки с другой группой API (прежние версии).** На месте
ничего не обновляется: оператор этой версии не видит объектов другой группы
API, поэтому `helm upgrade` старого релиза — не путь. Поставьте новую
версию **рядом** со старой: своё имя релиза и свой namespace оператора
(объекты уровня кластера названы по релизу, а группы API разные, так что
CRD и объекты не пересекаются). Создайте объекты `Egress` заново — в других
namespace или под другими именами, чем старые, иначе производные объекты
получат те же имена, — и зарегистрируйте их у агентов (новые ключи
клиентов, новые кластеры мест). Переключите приложения на новые адреса
прокси (`http://<объект>.<namespace>.svc:8888`) и только потом удалите
старые объекты — пока старый оператор ещё работает, чтобы их места были
сняты, — и старый релиз.

**Какие значения.** Передайте свои значения снова (`-f values.yaml`, как
это делает GitOps) или пусть Helm возьмёт значения выпуска с
`--reset-then-reuse-values` (Helm ≥ 3.14): значения по умолчанию нового
чарта плюс то, что вы задали раньше. Не пользуйтесь `--reuse-values`: тогда
Helm отрисовывает новый чарт со значениями по умолчанию чарта, которым
выпуск ставили, так что значения, добавленного в новом чарте, нет, а
изменённое значение по умолчанию остаётся прежним. Сохранённое значение,
которого новый чарт не знает, роняет обновление (`values.schema.json`).
Изменённое значение по умолчанию действует при обновлении: с 1.9.0 политики
допуска (`Warn`, `Audit`) и NetworkPolicy оператора включены по умолчанию,
так что выпуск, поставленный с прежними значениями по умолчанию, их
получит; чтобы оставить их выключенными, задайте
`admissionPolicy.enabled=false` и `networkPolicy.enabled=false`.

Что происходит, по порядку:

1. **CRD** обновляется вместе с чартом. С `crds.enabled: false` примените
   `deploy/crd/egresses.yaml` новой версии *до* обновления: схема должна
   быть не старше оператора.
2. Поды **оператора** заменяются по одному (смена ведущей копии), и новый
   оператор обновляет **контроллер копий** каждого объекта. Пока контроллер
   перезапускается, объект до минуты хранит последнее известное состояние
   ([Эксплуатация](#эксплуатация)). Трафик прокси не идёт ни через
   оператора, ни через контроллер и не прерывается.
3. **Копии** объектов, где `spec.image` не задан, получают новую версию
   выпуском: одна пробная копия заменяется и проверяется, после чего выпуск
   **ждёт подтверждения** (`status.rollout.phase: waiting_promotion`), пока
   его не дадут:

   ```sh
   kubectl get egress -A                                   # какие объекты ждут
   kubectl -n <ns> annotate egresses.watari.ifzenelse.space <имя> watari.ifzenelse.space/promote=v<новая версия> --overwrite
   ```

   Готовая команда — в `status.rollout.hint`. С `spec.rollout.promote: auto`
   в объекте ожидания нет; версия, записанная там, подтверждает ровно её. До
   подтверждения одна копия работает на новой версии, остальные на прежней,
   и это поддерживаемое состояние.

Какие версии оператора, контроллера, копий и агента работают вместе и
какую конфигурацию каждый из них читает в это время — в разделе
[Обновления и расхождение версий](#обновления-и-расхождение-версий).

**Откат.** `helm rollback watari -n watari-system` возвращает оператора и
его образ, копии откатываются так же (выпуском, при возврате к прежней
версии — без ворот). CRD как шаблон тоже возвращается к прежней схеме: поле,
которое знает только новая схема, пропадёт из объекта при следующей его
записи, поэтому перестаньте пользоваться такими полями до отката. С
`crds.enabled: false` CRD ваш и не трогается.

**Другое имя релиза или другой namespace.** Helm ставит объект, только если
на нём нет аннотаций владения другого релиза, а на сохранённом CRD они есть.
Перед `helm install` под новым именем или в другой namespace передайте CRD:

```sh
kubectl annotate crd egresses.watari.ifzenelse.space --overwrite \
  meta.helm.sh/release-name=<новый релиз> meta.helm.sh/release-namespace=<новый namespace>
```

Затем удалите старый релиз (`helm uninstall` оставляет CRD, объекты Egress
и всё, что оператор для них создал: их владелец — объект) и поставьте новый
с теми же значениями. Новое имя релиза переименовывает роли уровня кластера
([Имена и несколько релизов](#имена-и-несколько-релизов)): контроллеры
существующих объектов останутся без прав, пока роль со старым именем не
появится снова, поэтому при наличии объектов сохраняйте имя (или задайте
`fullnameOverride` со старой основой).

### Удаление

Порядок важен: оператор должен работать, пока удаляются объекты, потому что
удаление объекта освобождает его места на VPN-серверах.

```sh
# 1. объекты; дождаться, пока исчезнут
kubectl delete egresses.watari.ifzenelse.space --all -A --wait
# 2. оператор
helm uninstall watari -n watari-system
# 3. по желанию: CRD (его хранит helm.sh/resource-policy: keep, пока crds.keep включён)
kubectl delete crd egresses.watari.ifzenelse.space
kubectl delete namespace watari-system
```

Шаг 1 ограничен по времени. Для каждого объекта финализатор
`watari.ifzenelse.space/release-slots` ждёт, пока контроллер копий освободит
места, — не дольше `spec.deletion.timeout` (по умолчанию 5 минут); если
контроллера уже нет (удаляется его namespace) — не дольше 30 секунд. После
этого объект удаляется в любом случае, с событием Warning, а оставшееся у
агента истечёт вместе с арендой (24 часа). Снятие мест не зависит от
правильности объекта: у отклонённого оператором объекта (`InvalidSpec`,
чужой RoleBinding) места при удалении тоже снимаются.

Ждут только тех агентов, у которых есть что снять. Каждого агента
спрашивают сразу, как начинается удаление; с ним покончено, когда

- он отвечает, и места кластера у него сняты (или их не было);
- он отказывает ключу контроллера (`NotRegisteredAtAgent`): этот ключ там
  не клиент, значит, ничего там не держит — и снять ничего не смог бы;
- он не отвечает или не допускает адрес контроллера
  (`AgentSourceNotAdmitted`), а мест кластера там не было ни разу: о них
  не знает ни контроллер, ни `status.peers.slotsHeldAt` (серверы, где
  контроллер сообщал о местах; список хранится, пока жив объект).

Поэтому объект, который так и не зарегистрировали у его агентов, удаляется
за секунды. Агента, который не отвечает, но у которого места кластера были,
ждут до тайм-аута; тогда событие `SlotsReleaseTimeout` называет серверы и
команду, которая снимает оставшееся, — на каждом из них от root:
`runuser -u bannin -- bannin delete -cluster <status.peers.cluster> -yes`.

Если что-то зависло:

- **Освобождать места не нужно** (VPN-сервера уже нет, или вы уберёте их
  сами): задайте `spec.deletion.releaseSlots: false` и удалите объект — он
  уйдёт сразу.

  ```sh
  kubectl -n <ns> patch egresses.watari.ifzenelse.space <имя> --type merge -p '{"spec":{"deletion":{"releaseSlots":false}}}'
  ```

- **Оператор не работает** (его удалили первым), и объект остаётся в
  `Terminating`: снять финализатор некому. Либо поставьте оператора снова и
  дайте ему закончить, либо снимите финализатор вручную:

  ```sh
  kubectl -n <ns> patch egresses.watari.ifzenelse.space <имя> --type merge -p '{"metadata":{"finalizers":null}}'
  ```

  То же, если зависает `kubectl delete crd`: он ждёт объекты, а они —
  финализатор.
- **Места, оставшиеся на VPN-сервере** после любого из этих обходов,
  учитываются в пределах агента, пока не истечёт аренда. Освободить их
  сразу, на сервере от root: `bannin client remove <имя> -delete-slots -yes`
  (места кластеров клиента, затем его регистрация) или для одного кластера
  `runuser -u bannin -- bannin delete -cluster <значение> -yes`
  (`bannin list -cluster <значение>` покажет, что там есть; значение — то,
  что было в `status.peers.cluster`).

Один `helm uninstall`, когда объекты остались, убирает оператора и роли
контроллеров копий: копии продолжают проксировать, но их никто не приводит
к `spec`, а контроллеры теряют права в Kubernetes. Повторная установка
чарта под тем же именем подхватывает объекты снова.

### GitOps

Держите две единицы: оператор (этот чарт) и объекты `Egress`, причём вторая
зависит от первой — объектам нужен CRD, а при удалении — работающий
оператор. CRD — шаблон чарта, отдельная единица для него не нужна.

**Flux.** HelmRelease чарта в одной Kustomization, объекты — в другой,
зависящей от первой:

```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: OCIRepository
metadata: {name: watari, namespace: watari-system}
spec:
  interval: 1h
  url: oci://ghcr.io/ifzenelse-team/charts/watari
  ref: {tag: <версия>}                    # точная версия, см. ниже
  layerSelector:                          # чарт Helm: отдать HelmRelease архив чарта как есть
    mediaType: application/vnd.cncf.helm.chart.content.v1.tar+gzip
    operation: copy
  verify:                                 # по желанию: подпись cosign чарта
    provider: cosign
    matchOIDCIdentity:
      - issuer: ^https://token\.actions\.githubusercontent\.com$
        subject: ^https://github\.com/ifZenElse-team/watari/\.github/workflows/release\.yml@refs/tags/v.+$
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: watari, namespace: watari-system}
spec:
  interval: 1h
  chartRef: {kind: OCIRepository, name: watari}
  values:
    image:
      digest: sha256:<дайджест образа>    # после ручной cosign verify образа (Проверка подписей)
---
# в репозитории кластера: две Kustomization
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: watari-operator, namespace: flux-system}
spec:
  interval: 1h
  path: ./watari/operator                 # namespace, OCIRepository и HelmRelease выше
  prune: true
  wait: true                              # готова, только когда готов HelmRelease
  sourceRef: {kind: GitRepository, name: cluster}
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: watari-objects, namespace: flux-system}
spec:
  dependsOn: [{name: watari-operator}]
  interval: 1h
  path: ./watari/objects                  # объекты Egress и их Secret
  prune: true                             # убрали объект из git — он удаляется и освобождает места
  sourceRef: {kind: GitRepository, name: cluster}
```

- **Точная версия** в `ref.tag`, а не диапазон вроде `semver: "1.8.x"`:
  каждый новый чарт запускает выпуск версии в каждом выходе (и ждёт
  подтверждения), поэтому обновление — изменение, которое делают
  намеренно: правкой тега в git.
- **`layerSelector`** нужен для чарта Helm в OCI-репозитории: выбор по
  умолчанию ищет слой артефакта Flux и распаковывает его, а HelmRelease
  нужен архив чарта (`.tgz`) как есть.
- **`verify` проверяет только чарт.** Образ Flux не проверяет: проверьте
  его `cosign verify` руками ([Проверка подписей, установка без доступа в
  интернет](#проверка-подписей-установка-без-доступа-в-интернет)) и
  закрепите проверенный дайджест в `image.digest`; тег и дайджест меняйте
  вместе.
- `clusterName` здесь нет: он не обязателен (кластеры мест по умолчанию и
  так различаются между кластерами Kubernetes); задавайте его, только чтобы
  значения читались на VPN-сервере, общем для нескольких кластеров
  Kubernetes ([Несколько кластеров Kubernetes на одном
  VPN-сервере](#несколько-кластеров-kubernetes-на-одном-vpn-сервере)).

Чтобы убрать установку, сначала удалите `watari-objects` и дождитесь, пока
объекты исчезнут, затем `watari-operator`.

**Argo CD.** Два Application (или один «app of apps» с волнами
синхронизации): чарт и объекты с `SkipDryRunOnMissingResource=true`, чтобы
первая синхронизация не падала, пока CRD ещё нет. Замечания:

- Argo CD рендерит чарт через `helm template` и применяет результат; логику
  удаления Helm он не выполняет. Не полагайтесь там на `crds.keep`:
  каскадное удаление Application удалит CRD, а с ним все объекты Egress.
  Сначала удаляйте Application объектов, затем Application чарта; либо
  ведите CRD отдельным Application (`crds.enabled: false`) с выключенным
  удалением лишнего.
- Встроенной проверки здоровья для типа `Egress` у Argo CD нет: объект
  «Healthy» сразу после применения, так что волна синхронизации вердикта
  не ждёт.
- Два Application этого чарта с одним именем релиза столкнутся в именах
  уровня кластера ([Имена и несколько релизов](#имена-и-несколько-релизов)).

**Поля, которые принадлежат контроллерам, а не git.** Чарт и оператор не
включают их в то, что применяют, поэтому правильное трёхстороннее сравнение
или сравнение на стороне сервера дрейфа не покажет; если средство всё же
его показывает или заменяет объекты вместо правки — велите ему не смотреть:

- `subjects` у ClusterRoleBinding `<основа>-operator-controller-nodes`:
  оператор держит список равным контроллерам объектов. Чарт отдаёт привязку
  без этого поля.
- `spec.replicas` у StatefulSet копий `<имя>`: его меняет контроллер копий.
  StatefulSet создаёт оператор, в git его нет; это важно, только если вы
  выгружаете в git объекты, созданные оператором, — чего делать не стоит.

```yaml
# Argo CD Application
spec:
  ignoreDifferences:
    - group: rbac.authorization.k8s.io
      kind: ClusterRoleBinding
      name: watari-operator-controller-nodes
      jsonPointers: [/subjects]
    - group: apps
      kind: StatefulSet
      jsonPointers: [/spec/replicas]
  syncPolicy:
    syncOptions: [RespectIgnoreDifferences=true]
---
# Flux HelmRelease, когда включено обнаружение дрейфа
spec:
  driftDetection:
    mode: enabled
    ignore:
      - paths: [/subjects]
        target: {kind: ClusterRoleBinding, name: watari-operator-controller-nodes}
```

**Подтверждение выпуска при GitOps.** После обновления чарта копии ждут
подтверждения ([Обновление](#обновление)). Выберите для объекта один способ
и держитесь его, потому что аннотация перекрывает поле:

- *в git*: `spec.rollout.promote: v1.8.1` в манифесте — подтверждение
  становится проверенным коммитом; `spec.rollout.promote: auto` там, где
  ворота не нужны (тестовый кластер);
- *вручную*: аннотация `watari.ifzenelse.space/promote=v1.8.1` через
  `kubectl annotate`. Средства GitOps не убирают аннотацию, которую не
  ставили, так что она остаётся и продолжает перекрывать
  `spec.rollout.promote`: следующей версии нужно новое значение, либо
  снимите её: `kubectl -n <ns> annotate egresses.watari.ifzenelse.space <имя>
  watari.ifzenelse.space/promote-`.

Аннотация остаётся на объекте и после выкатки (её никто не снимает, Flux
тоже: в git её нет, а поля, которыми он не управляет, Flux не удаляет).
Это безвредно: она подтверждает только ту версию, которую называет, так
что следующая версия снова ждёт у ворот, пока аннотация не назовёт её, —
или пока ворота не пройдены в git. Чтобы подтверждение было в git, внесите
аннотацию (или `spec.rollout.promote`) в манифест тем же коммитом, что и
новую версию (`spec.image.tag` или версию чарта для объекта без
`spec.image`); пробная копия всё равно проверяется, прежде чем пойдут
остальные. Если средство уберёт аннотацию посреди выкатки, выкатка
остановится у ворот (`waiting_promotion`): копии, уже перешедшие на новую
версию, остаются на ней, ничего не откатывается, а снова поставленная
аннотация (или поле) продолжает выкатку.

## Права и модель угроз

Цена раскладки по умолчанию — у оператора есть права во всех namespace. Они
сведены к тому, что он делает; всё, что RBAC сузить не может, перечислено
ниже вместе с тем, что добавляют политики допуска.

### Оператор

`watch.mode: all` — ClusterRole `<релиз>-operator`; `own`/`list` — Role
`<релиз>-operator` в каждом наблюдаемом namespace. Правила одни и те же:

| Ресурс | Глаголы | Зачем |
|---|---|---|
| `egresses` | get, list, watch, patch | объекты; финализатор (merge patch) |
| `egresses/status`, `egresses/finalizers` | update | status; финализатор (нужен для ownerReferences с blockOwnerDeletion) |
| `configmaps` | get, create, patch, delete | конфигурации копий и контроллера. delete — конфигурации прежней версии оператора, когда их не читает ни один под (только свои: проверяется владелец) |
| `services`, `networkpolicies` | get, create, patch, delete | delete — Service интерфейса и NetworkPolicy, когда их выключили (только свои: проверяется владелец) |
| `statefulsets`, `deployments`, `poddisruptionbudgets` | get, create, patch | копии, контроллер, PDB, всё через server-side apply (`patch`); `update` нет. Удалять не может: убирает сборщик мусора |
| `secrets` | **create** | только создать: клиентскую пару peers и ключ сессий интерфейса. Читать секреты оператор не может — отпечаток пары сообщает контроллер |
| `events` | create | события по объектам |
| `serviceaccounts` | get, create | ServiceAccount контроллера `<имя>-controller` (владелец — Egress) |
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

### Контроллер копий (ServiceAccount `<имя>-controller`, по одному на Egress)

Его создаёт оператор в namespace объекта вместе с RoleBinding к роли
контроллера `<релиз>-operator-controller` (ClusterRole в режиме `all`,
иначе Role в каждом namespace), поэтому контроллер действует только в
своём namespace, даже когда роль — ClusterRole: `statefulsets`
list/watch, `statefulsets/scale` get/update, `daemonsets`
list/watch/create/update/delete, `pods` list/watch, `pods/eviction` create,
`configmaps` list/watch и глагол-метка `watari-controller` на `egresses`
(на него не действует ни один API-сервер; по нему политики допуска узнают
контроллер) — те же права, что в файловой установке
(`docs/reference.ru.md`, «Права контроллера»), без `resourceNames` (имена
зависят от имени Egress). `configmaps` контроллер использует только для
своей конфигурации: следит за ConfigMap, который монтирует (имя — в
`WATARI_CONFIGMAP`, по `fieldSelector`), чтобы изменение объекта
применялось за секунды, а не когда kubelet обновит файл. Без
`resourceNames` право распространяется на все ConfigMap namespace; это не
даёт токену контроллера ничего нового: он и так может создать там
DaemonSet, монтирующий любой ConfigMap (и при этом уже: ни секретов, ни
записи). При `controllerNodeAccess` — `nodes` list/watch через привязку
чтения нод. Токен регистрации (`agent.joinTokenSecretRef`) — файл,
смонтированный kubelet, как и остальные секреты контроллера. Секреты,
запись ConfigMap, exec, создание подов — нет (проверено `kubectl auth
can-i` в сквозном прогоне: `update daemonsets` в чужом namespace — нет;
`watch configmaps` в своём namespace — да, в чужом — нет).

### Кто может создавать и менять объекты Egress

С `rbac.aggregate` (по умолчанию) чарт добавляет объекты `Egress` во
встроенные роли через агрегацию: у кого в namespace есть `admin` или `edit`,
тот может создавать, менять и удалять там объекты, у кого `view` — читать.
Без этого может только cluster-admin.

**Право записи объектов `Egress`** — `create`/`update` на `egresses` в
namespace — **равносильно администрированию этого namespace**. Выдавайте
его так же, как выдали бы там `admin`, а не как безобидное «может
настраивать прокси». Поэтому чарт агрегирует его в `admin` и `edit` — они и
так могут запускать поды и читать Secret — и больше никому; там, где
редакторы namespace не должны создавать объекты, задайте
`rbac.aggregate: false` и привяжите свою роль. Автор объекта распоряжается
вот чем:

- `spec.image` — любой образ: оператор запускает его как копии (и только
  копии; контроллер всегда работает на образе самого оператора);
- `spec.tunnels.keysSecretName` (Secret целиком, при сервере с
  `keySource: file`), `notifications.telegram.tokenSecretRef`,
  `notifications.queue.redis.passwordSecretRef` и
  `notifications.queue.redis.tls.caSecretRef` (по одному ключу) называют
  любой Secret этого namespace, и kubelet монтирует его в поды копий — поды
  того самого образа, так что автор объекта может прочитать любой Secret
  namespace. (Остальные ссылки — пароль и ключ сессий интерфейса, пара
  ключей и CA для агентов, токены регистрации — монтируются в контроллер,
  а он работает на образе оператора.);
- поды — авторские: размещение по нодам, tolerations, метки, аннотации и
  ресурсы передаются как есть.

Чего оператор по умолчанию **не** даёт — больше, чем и так мог бы иметь под
этого namespace: у копий нет токена ServiceAccount, нет пространств имён
хоста, нет `hostPath`, а передаваемые `spec.copies.securityContext` /
`podSecurityContext` отклоняются, если просят `privileged`,
`allowPrivilegeEscalation`, добавленные capabilities, `procMount` не по
умолчанию, профили seccomp/AppArmor `Unconfined` (AppArmor — и аннотацией
пода `unconfined` в `spec.copies.podAnnotations`) или `hostProcess` в Windows
(объект получает `Reconciled=False`, причина `InvalidSpec`, поле названо, и
из него ничего не применяется; уже работающие объекты продолжают работать
как были). Администратор кластера снимает этот отказ для всего оператора
значением чарта `allowUnsafeSecurityContext: true` (флаг оператора
`-allow-unsafe-security-context`, переменная
`WATARI_ALLOW_UNSAFE_SECURITY_CONTEXT`); тогда право писать Egress — это
доступ уровня ноды. Проверка не смотрит на `runAsUser`, `runAsNonRoot` и на
контекст, в котором `allowPrivilegeEscalation` просто не указан: это
обеспечивает **Pod Security Admission** — пометьте namespace с объектами
Egress `pod-security.kubernetes.io/enforce: restricted`; поды Egress по
умолчанию этот уровень проходят.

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
  копий; читать список нод и ConfigMap своего namespace.
- **Служебные порты без аутентификации.** Порт 9090 копии (`/status`,
  `/metrics`, `PUT /v1/tunnels/{выход}`) и контроллера (`/status`,
  `/v1/replica`) закрыты NetworkPolicy, которую оператор создаёт по
  умолчанию: в копии — только контроллер своего Egress; в контроллер — его
  копии и поды оператора из namespace оператора. Подмена параметров туннеля
  не уводит трафик (копия сверяет ключ сервера с закреплённым) и не
  подменяет DNS той стороны (оператор закрепляет `tunnels.dns` в
  конфигурации копий; при `tunnels.dnsFromServer: true` — не закрепляет, и
  DNS этого выхода подменить можно до следующей проверки контроллера: он
  сравнивает DNS, о котором сообщает копия, с DNS агента и доставляет
  параметры заново) — остаётся отказ в обслуживании. CNI без NetworkPolicy — `proxy.networkPolicy.enabled:
  false`, порты тогда открыты всем подам кластера: это осознанный риск.
- **Под с метками контроллера.** Реплики контроллера не проверяют
  подлинность друг друга. Они находят друг друга через headless Service
  (выбор по меткам пода), ведущая — реплика с наименьшим адресом, отвечающая
  на `/healthz`; NetworkPolicy тоже узнают контроллер по меткам. Поэтому
  тот, кто может создать под в namespace объекта Egress, может дать ему
  метки контроллера и (а) выдать себя за ведущую реплику: настоящие реплики
  становятся ведомыми и перестают делать то, что делает только ведущая, —
  регистрировать и продлевать места на VPN-серверах (без продления за
  `peers.lease_ttl` агенты их удаляют: туннели к этим серверам теряются),
  доставлять параметры, слать оповещение «нет исправных копий»; (б) прийти
  на служебный порт копий как «контроллер» (см. предыдущий пункт: отказ в
  обслуживании, трафик не уводится). Заставить копии ходить через другой
  сервер или прочитать ключи так нельзя. Право создавать поды в этом
  namespace, таким образом, — это право остановить этот выход; оно такое и
  без того: такой под может смонтировать Secret с ключами. Держите Egress в
  namespace, где поды создают только его администраторы (`watch.mode: own`:
  namespace оператора). Lease в Kubernetes API закрыл бы (а) ценой
  зависимости контроллера от API в его основной работе; этого не сделано.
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
  (`SECURITY.md`), и этот прокси вносят в `ui.trustedProxies` (`Secure` у
  cookie, предел попыток входа по клиентам). Выход передаётся между
  репликами контроллера; реплика, которая была недоступна или запущена
  позже, принимает скопированную cookie до `ui.sessionTTL`.

### Политики допуска

`admissionPolicy.enabled` (включено по умолчанию; Kubernetes ≥ 1.30) ставит
ValidatingAdmissionPolicy с привязками; они закрывают большую часть того,
что не может RBAC. Что делает нарушение — `admissionPolicy.validationActions`:

- `[Warn, Audit]` (по умолчанию): запрос проходит; клиент получает
  предупреждение, и оператор пишет его в журнал (`"msg":"Kubernetes API
  warning"` с политикой и правилом), в журнал аудита ложится аннотация,
  API-сервер считает его (`apiserver_validating_admission_policy_check_total`,
  `enforcement_action="warn"`). Ничего не отклоняется, поэтому ни одно
  правило не может остановить сверку работающего выхода — ни при
  обновлении, которое включает политики, ни с другим компонентом допуска
  (изменяющим вебхуком или движком политик), который переписывает шаблоны
  подов, ни для объекта в namespace, который политики исключают
  (`deniedNamespaces`).
- `[Deny]` (или `[Deny, Audit]`): нарушение отклоняется; именно это
  останавливает украденный токен. Включайте, когда в журнале оператора
  какое-то время нет `Kubernetes API warning` (каждый объект пишется хотя
  бы при каждой полной сверке): `--set
  'admissionPolicy.validationActions={Deny}'`. Сквозной прогон выполняет все
  шаги под `Deny`.

`Deny` и `Warn` исключают друг друга (Kubernetes такую пару не принимает).
`failurePolicy` — `Fail`: ошибка при вычислении правила считается
нарушением и получает то же действие. Выключить: `admissionPolicy.enabled:
false` — для установки с правами только в namespace (политики — объекты
уровня кластера) или там, где то же самое делает другой движок политик.

Правила:

- **Оператор** (только запросы ServiceAccount оператора). Ничего в
  `admissionPolicy.deniedNamespaces` (`kube-system`, `kube-public`,
  `kube-node-lease`); при `admissionPolicy.namespaceLabel: ключ=значение` —
  только в namespace с этой меткой (пометьте namespace с объектами Egress —
  тогда украденный токен не дотянется ни до какого другого). У всего, что
  он создаёт, меняет или удаляет, должен быть управляющий владелец Egress
  (объект с несуществующим владельцем к тому же за секунды удалит сборщик
  мусора) и, кроме Service, метка `app.kubernetes.io/managed-by:
  watari-operator` (`spec.proxy.service.labels` объекта может заменить эту
  метку на его Service прокси). При изменении этот владелец должен быть
  у объекта уже до него: запрос, который добавляет метку и владельца Egress
  объекту, не принадлежащему оператору, отклоняется (метки у объекта до
  изменения не требуется). Шаблоны подов: без
  `hostNetwork`/`hostPID`/`hostIPC`, без томов `hostPath`, без
  init-контейнеров, а если оператор не запущен с
  `allowUnsafeSecurityContext` (она снимает ту же проверку в операторе), —
  ещё без привилегированных контейнеров, без `allowPrivilegeEscalation:
  true`, без чего-либо в `capabilities.add`, без `procMount` не `Default`,
  без профилей seccomp и AppArmor `Unconfined` (и в виде аннотации пода);
  Deployment контроллера — только под
  своим ServiceAccount `<имя>-controller`; StatefulSet копий — без
  токена ServiceAccount. Secret — только `kubernetes.io/tls` и `Opaque` (не
  токены ServiceAccount). RoleBinding — только `<x>-controller`,
  привязывающий ServiceAccount с тем же именем из того же namespace к роли
  контроллера.
- **Контроллер копий** (ServiceAccount с именем `<имя>-controller` — в том
  числе `watari-controller` файловой установки, — у которого есть
  глагол-метка `watari-controller` на `egresses` (его даёт только роль
  контроллера) и нет права удалять namespace: одно имя — частое, у другого
  ПО тоже бывают учётки `*-controller`, а одну метку имеет любой
  администратор со всеми глаголами): только DaemonSet копий
  (аннотация владельца, метка набора, имя `*-node`), и шаблон их пода
  подчинён тем же правилам, что шаблоны подов оператора выше, и без токена
  ServiceAccount (`automountServiceAccountToken: false`, без своего
  ServiceAccount) — шаблон, который контроллер пишет на самом деле, это
  копия шаблона StatefulSet копий, и он проходит.

Параметров у политик нет намеренно: Kubernetes разрешает параметры
привязки раньше её `matchConditions`, и привязка «в namespace должен быть
Egress» (`parameterNotFoundAction: Deny`) отклоняла бы запросы всех
пользователей во всех остальных namespace — это нашлось и убрано в ходе
сквозного прогона. Что остаётся при включённых политиках: в разрешённом
namespace (без `namespaceLabel` — в любом, кроме запрещённых) украденный
токен оператора всё ещё может запустить непривилегированный под (ненадолго,
пока его не уберёт сборщик мусора, если у него нет настоящего владельца
Egress) под ServiceAccount с именем `…-controller`, с любым образом и
любым Secret этого namespace, а также менять и удалять объекты egress там.
Украденный токен контроллера всё ещё может запустить непривилегированный
под без токена ServiceAccount на каждой ноде, до которой дотянется его
namespace (DaemonSet с именем `…-node`, любой образ, любой смонтированный
Secret этого namespace, любые селектор нод и tolerations).
«Непривилегированный» здесь значит: без пространств имён хоста, без
`hostPath`, без добавленных capabilities, без явного повышения привилегий;
политики не требуют `runAsNonRoot`, сброса capabilities и
`allowPrivilegeEscalation: false` (шаблон может их не указать и работать от
root с capabilities среды исполнения по умолчанию) — этого требует Pod
Security Admission `restricted` на namespace.
Проверено в сквозном прогоне (server-side dry run от имени оператора:
Deployment в `kube-system`, Deployment в namespace без метки, Deployment
без метки оператора, Secret `service-account-token`, Secret без метки,
RoleBinding для `default`, RoleBinding к `admin`, удаление `kube-dns`,
удаление чужого Service в namespace с Egress, привилегированный Deployment
с `hostNetwork` и правильным владельцем, Deployment под чужим
ServiceAccount — всё отклонено; и все остальные шаги прогона работают при
политиках в `Deny`; шаг `upgrade` проверяет, что объекты выпущенной версии
проходят их как есть и что значения по умолчанию ни разу не отказывают и
не предупреждают при обновлении). Хорошее дополнение — Pod Security
Admission (`restricted`) на namespace с Egress.

### NetworkPolicy оператора

`networkPolicy.enabled` (включено по умолчанию) ставит NetworkPolicy на
поды оператора: **только входящие**, на служебный порт 9090 (метрики и
пробы kubelet), от `networkPolicy.metricsFrom` (пусто — от всех); все
остальные порты закрыты. Без CNI, который исполняет NetworkPolicy, она ни на
что не влияет.

Исходящие **не** ограничены — намеренно. Оператор ходит к API-серверу, в
DNS и на порт `/status` каждого контроллера; трудность в API-сервере. Видит
ли политика адрес Service `kubernetes` (порт 443) или конечную точку за ним
(обычно адрес сети хоста, порт 6443 у kubeadm и k3s), зависит от CNI и его
режима (kube-proxy или обработка Service на eBPF); Cilium вообще не узнаёт
API-сервер по `ipBlock` (ему нужен свой `toEntities: kube-apiserver`), а у
управляемого control plane адреса меняются. Правило, неверное хоть в одном
из этих случаев, отрезает оператора от API-сервера — и все объекты
перестают сверяться, поэтому чарт оставляет исходящие открытыми, а не
угадывает. Ограничьте их своей политикой для своего CNI (Calico — адрес
конечной точки и 6443; Cilium — `toEntities: [kube-apiserver]`), оставив
DNS (53) и порт 9090 контроллеров в namespace объектов Egress.

Остальные меры: `watch.mode: own` или `list`, когда вести объекты по всему
кластеру не нужно.

## Эксплуатация

**Выпуск версии копий.** Поменять образ (`spec.image.tag`) или любую
настройку шаблона подов → контроллер пересоздаёт пробную копию, проверяет
её `rollout.soak` и ждёт подтверждения (`status.rollout.phase:
waiting_promotion`, условие `Progressing` с причиной
`RolloutWaitingPromotion`, в `status.rollout.hint` — готовая команда):

```sh
kubectl -n watari annotate egresses.watari.ifzenelse.space watari watari.ifzenelse.space/promote=v1.6.0 --overwrite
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
обновляет контроллеры копий и — если `spec.image` не задан — копии (тоже
выпуском с воротами); порядок шагов — в разделе [Обновление](#обновление),
а как прежняя и новая версии работают рядом в это время — в разделе
[Обновления и расхождение версий](#обновления-и-расхождение-версий).

**События проб во время выпуска — это нормально.** Каждая новая копия
(выпуск, увеличение числа копий, новая нода в режиме daemonset, перезапуск)
отвечает `503` на пробу готовности (`/readyz`), пока её первый туннель не
станет здоров: до этого она не готова принимать трафик. Каждый такой ответ
Kubernetes записывает событием пода `Readiness probe failed` (Warning);
проба идёт раз в 5 с, поэтому у нового пода обычно 3–4 таких события (по
обновлениям в production), после чего он становится готов. Изредка бывают
ещё два события: проба запуска один раз не дожидается ответа `/healthz`
(`context deadline exceeded`), когда нода нагружена (проба запуска
допускает 30 неудач, по одной в секунду), и один отказ в соединении у пробы
готовности останавливающейся копии или копии контроллера (её слушатель
только что закрылся, за мгновение до того, как под исчезнет). Ни одно из
них не влияет на трафик: Service направляет соединения только в готовые
поды, а останавливающийся под из него уже выведен. Проблема — только когда
они не прекращаются: под не становится готов примерно за минуту (`kubectl
get pods`: `READY 0/1`, события готовности идут дальше), перезапускается
(проба живости или проба запуска провалилась окончательно) или об этом
говорит сам объект: вердикт не `ok`, `Ready` — `False` или выпуск
остановлен (`status.rollout.phase: stopped`, с копией и причиной). Пока
выпуск или увеличение числа копий идёт как положено, вердикт остаётся `ok`,
а `Progressing` — `True`.

**Число копий и режим.** `spec.copies.count` и `spec.copies.mode` —
правкой объекта; переключение fixed ↔ daemonset — без перерыва (сначала
поднимаются новые копии). Число копий StatefulSet ведёт контроллер
(`scale`): оператор поле `spec.replicas` не применяет (при создании отдаёт
его отдельному менеджеру полей). PDB копий — `minAvailable` = копий − 1
(пересчитывается по состоянию контроллера; пока контроллер недоступен или
только что запущен, остаётся последнее названное им число).

**Как быстро применяется изменение объекта.** Изменение `spec` (или
аннотации продвижения) оператор сразу пишет в ConfigMap; когда оно
подействует, решает то, кто и как его читает:

| Изменение | Кто читает | Применяется |
|---|---|---|
| `copies` (число, режим, min, сроки), `rollout` и аннотация продвижения, `peers` и `servers[].agent`, `controller.degradeOn`, настройки тревоги `notifications.telegram`, `logLevel`/`language` контроллера | контроллер, через API (следит за своим ConfigMap) | прочитано за секунды (в сквозном прогоне: новое число копий — в пределах 20 с после правки, в том числе при 3 → 2 → 3 подряд, продвижение — в пределах 20 с); дальше статус объекта следует за 2 с. **`copies.count`** (режим fixed) выполняется сразу, что бы ни говорил `copies.changeInterval`: интервал гасит изменения, о которых никто не просил поштучно (число нод, вместимость нод, следующие шаги уменьшения), а не правку. Ждёт оно только того, что делает изменение небезопасным: прошлого изменения, которое Kubernetes ещё выполняет (удаляемая копия), выпуска версии, готовности остающихся копий (уменьшение — по одной копии; его следующие шаги ждут `changeInterval`); только что перезапущенный контроллер интервал соблюдает. Пока изменение ждёт, `status.copies.pending`, условие `Progressing` (`ScalingPostponed`), `status.message`, одно событие `ScalingPostponed`, `/status` (`planned.waiting`) и веб-интерфейс («Плановые изменения») говорят, что ждёт, почему и до какого времени |
| `tunnels`, `health`, `exitDetection`, лимиты и списки `proxy` (`maxConnections`, тайм-ауты, `allowedClients`, `connectPorts`, `allowedDestinations`, `selection`), `endpoint`/`title`/место сервера, новый или убранный сервер для копий, `notifications` копий, `logLevel`/`language` копий | копии, из смонтированного файла | когда kubelet обновит файл: обычно в пределах минуты, до ~90 с (его период синхронизации плюс разброс; измерено 60–80 с), затем за 5 с перечитывания копией. Без перезапуска |
| всё в шаблоне пода (`image`, ресурсы, порты, размещение, контекст безопасности, `terminationGracePeriodSeconds`) | новые поды | через выпуск версии (пробная копия, ворота продвижения) — см. выше |
| `notifications.queue` (Redis копий) | копии, из смонтированного файла | читается как в строке выше, но действует только после перезапуска копии (её `/status` говорит `restart_needed`) |
| содержимое секрета (пароль веб-интерфейса, токен регистрации, токен бота) | файл, смонтированный kubelet | примерно за минуту (то же обновление, что у ConfigMap) |

У копий нет доступа к API Kubernetes — так задумано, поэтому быстрый путь
им недоступен: контроллер мог бы сказать им «конфигурация изменилась», но
они прочли бы тот же устаревший файл, а доставка самой конфигурации через
их служебный порт открыла бы путь записи без аутентификации. Поэтому
изменение для копий занимает до полутора минут. Контроллер держит
смонтированный файл источником при запуске и запасным, пока API
недоступен (тогда и его изменения идут так же долго, как у копий).

**Обслуживание нод** — как в `docs/reference.ru.md` («Плановые операции»):
cordon/drain не делают вердикт degraded в пределах сроков.

**Что перезапуск копии делает с соединениями.** Под, который заменяется
(выпуск версии, вывод ноды, уменьшение числа копий), сначала ждёт 5 секунд
(`preStop`), пока его убирают из Service, затем получает SIGTERM: перестаёт
принимать новые соединения, а уже идущие живут ещё до 25 секунд, после чего
закрываются (на завершение у пода 35 секунд,
`copies.terminationGracePeriodSeconds`). Туннель, который клиент держит
открытым между запросами (пул соединений HTTP), закрывается, как только
он затих после ответа, так что следующий запрос клиента идёт через другую
копию, а не обрывается посередине в конце срока (с 1.9.1; у клиента,
говорящего HTTP/2 внутри TLS, — с 1.10.0, а раньше его туннель обрывался в
конце срока, см. ниже). Долгий поток CONNECT (загрузка,
WebSocket) через эту копию поэтому рвётся примерно через 30 секунд после
того, как поду велели остановиться, и клиенту нужно переподключиться — он
попадёт на другую копию. Более долгий срок завершения продлевает и
ожидание: копия ждёт соединения столько, сколько срок завершения минус 10
секунд (5 секунд `preStop` и 5 секунд на выход), так что
`terminationGracePeriodSeconds: 315` даёт им 5 минут. Срок меньше 35 секунд
25 секунд не сокращает (тогда Kubernetes останавливает под по истечении
срока завершения). Выпуск трогает копии по одной, так что при двух и более
копиях новым соединениям всегда есть куда идти.

**Клиенты, которые держат соединения (keep-alive).** Пул HTTP-клиента
держит по туннелю на соединение (CONNECT к назначению `https://` или
SOCKS5) и шлёт через него запрос за запросом. Когда копию, через которую
идёт туннель, заменяют, она закрывает туннель в момент, когда соединение
ждёт следующего запроса клиента, — и для HTTP/1.1, и для HTTP/2, — а
запрос в пути даёт довести до конца (правила и случаи, которых они не
различают, — в `docs/reference.ru.md`, «Завершение»). Делает она это,
как только получит SIGTERM, то есть после 5 секунд `preStop`, когда под
уже убран из адресов Service: если закрыть раньше, новое соединение
клиента попало бы на ту же копию. С этого момента она ничего не передаёт
по такому туннелю, так что запрос, отправленный в него, до назначения не
доходит.

Что увидит клиент, зависит от его HTTP-стека. Большинство отбрасывает
соединение из пула, которое сервер закрыл, до повторного использования;
но закрытие может разминуться в сети со следующим запросом клиента, и
тогда этот запрос оборвётся на повторно используемом соединении до первого
байта ответа («connection reset», «server closed the connection», «broken
pipe», «Remote end closed connection without response»). **Клиенту стоит
повторить запрос, оборвавшийся на повторно используемом соединении до
первого байта ответа, по новому соединению.** Кроме случаев HTTP/2,
названных в справочнике, такой запрос до назначения не дошёл; и всё же
неидемпотентный запрос повторяйте только там, где дубль безвреден (или
посылайте ключ идемпотентности). Замер на боевом обновлении, заменившем
три копии одну за другой, запрос в секунду на клиента: клиент, который
вручную переиспользует одно удерживаемое соединение и не повторяет, —
4 неудачных запроса из 1028; ни одного неудачного — новое соединение на
каждый запрос (511 запросов), POST без повтора по новым соединениям (507),
клиент с повтором (988), HTTP/2 GET (1026), HTTP/2 POST с телом 256 КиБ
(234) и 1 КиБ (522) и HTTP/2 к адресу, который отвечает медленнее темпа
клиента (452). По стекам:

- Go `net/http`: замечает закрытие, как только оно приходит, и отбрасывает
  соединение; повторяет запрос, оборвавшийся на повторно используемом
  соединении до первого байта ответа, если его можно воспроизвести (GET,
  HEAD, OPTIONS, TRACE или с заголовком `Idempotency-Key`; без тела или с
  `GetBody`, который `http.NewRequest` ставит для тела в памяти).
- curl и libcurl: повторяют один раз по новому соединению. Браузеры:
  повторяют.
- Python `requests`: urllib3 проверяет соединение из пула перед
  использованием и заменяет закрытое сервером, но `requests` по умолчанию
  не повторяет (`max_retries` 0); подключите
  `HTTPAdapter(max_retries=Retry(...))`. urllib3 напрямую (`PoolManager`)
  по умолчанию повторяет.
- Python `httpx`: заменяет соединение из пула, если находит его закрытым,
  но не повторяет запрос, оборвавшийся после этого (`RemoteProtocolError:
  Server disconnected without sending a response`); повторяйте в
  приложении (клиентские библиотеки API поверх него часто это делают:
  смотрите их `max_retries`).
- Python `aiohttp` и то, что построено на нём (aiogram и другие каркасы
  ботов Telegram): не отправляет POST заново, если тот оборвался на
  повторно используемом соединении (`ServerDisconnectedError: Server
  disconnected`). aiogram отправляет каждый вызов Bot API, и `getUpdates`
  тоже, методом POST: он пишет в журнал `TelegramNetworkError … Server
  disconnected` и после своей паузы опрашивает заново сам (см. «Долгие
  опросы» ниже).
- Python `http.client` или любое соединение, переиспользуемое вручную: не
  проверяет и не повторяет; переподключитесь и повторите.
- Java OkHttp: повторяет (`retryOnConnectionFailure`, по умолчанию включён).

**Клиенты, у которых запрос в пути всегда,** соединение в ожидании не
оставляют никогда: клиент, который раз в секунду спрашивает адрес,
отвечающий за 1–2 с, цикл POST, долгий опрос, отправленный сразу, как
вернулся предыдущий. На таком туннеле (TLS 1.3) копия дожидается целого
ответа, придерживает следующий запрос клиента вместо того, чтобы его
передать, и закрывает туннель: до назначения запрос не доходит, и клиент
отправляет его заново по новому соединению, если его стек повторяет такой
запрос, как выше; клиент без повтора сообщает об одной ошибке на
удерживаемый туннель при каждой остановке копии («Долгие опросы» ниже) (с
1.10.0; раньше такие туннели доживали до срока завершения и обрывались в срок,
посреди запроса, с WARN `shutdown deadline expired, closing connections
forcibly`). Придерживается только запись, с которой может начаться новый
запрос, и никогда — часть запроса, который сервер уже начал получать (тело
после `100 Continue`, DATA после своих HEADERS), или байты, которых ждёт
идущий ответ (WINDOW_UPDATE); если копия не может этого различить, она
передаёт запрос, и туннель ждёт следующего ответа или срока. Потоки в обе стороны внутри одного запроса (двунаправленный
стриминг gRPC, WebSocket) от запросов не отличаются: сообщение, которое
клиент во время завершения пошлёт сразу после сообщения сервера, может
быть придержано, и поток оборвётся раньше срока, если сервер ждёт этого
сообщения.

**Долгие опросы (long polling).** Клиент, который по удерживаемому
соединению шлёт долгий опрос за долгим опросом, при остановке копии, через
которую идёт его туннель, увидит вот что:

- Опрос, который был в пути, когда копия получила SIGTERM, раньше времени
  не закрывается: он получит ответ, если сервер ответит в пределах
  `shutdown.timeout` (по умолчанию 25 с: срок завершения 35 с минус 5 с
  `preStop` и 5 с на выход). Опрос, на который сервер ответит позже,
  обрывается в срок, уже дойдя до сервера (сброс соединения, ответ,
  оборванный посередине; копия пишет WARN `shutdown deadline expired,
  closing connections forcibly`).
- Следующий опрос клиент отправляет, как только пришёл ответ, так что его
  туннель никогда не ждёт в тишине между двумя опросами и закрыть его в
  промежутке нельзя. Копия придерживает этот следующий опрос и закрывает
  туннель, не передав его: до сервера опрос не доходит и обрывается на
  стороне клиента до первого байта ответа. Так бывает один раз на
  удерживаемый туннель при каждой остановке, **какой бы ни была длина
  опроса и `shutdown.timeout`**: опрос в 10 с при 25 с по умолчанию
  обрывается так же. curl, браузеры, urllib3 и Go `net/http` с GET
  отправляют его заново сами; POST заново не отправляют ни Go `net/http`,
  ни aiohttp, ни httpx. aiogram, у которого `getUpdates` — POST, один раз
  на остановленную копию пишет `TelegramNetworkError …
  ServerDisconnectedError: Server disconnected` и опрашивает заново. Лучше
  копия сделать не может: конца ответа внутри TLS она не видит, что ответ
  целый, показывает только следующий запрос клиента, а закрыв раньше, она
  могла бы оборвать ответ посередине.

Что делать: пусть клиент повторяет опрос, оборвавшийся до первого байта
ответа, по новому соединению (до сервера он не дошёл; обычные API долгих
опросов, и `getUpdates` Telegram Bot API со своим `offset` тоже,
подтверждают следующим опросом и от повторного ничего не теряют), или
считайте эту единственную ошибку ожидаемой, а не тревогой. Чтобы ни один
опрос не обрывался в пути, держите время, на которое сервер задерживает
опрос, меньше `shutdown.timeout` с запасом в несколько секунд (`timeout`
у `getUpdates` не больше 20 при 25 с по умолчанию) или поднимите
`spec.copies.terminationGracePeriodSeconds` у Egress, который обслуживает
таких клиентов, до самой долгой задержки плюс 15 с (45 для `getUpdates` с
`timeout=30`; `shutdown.timeout` — это значение минус 10 с). Ни то ни
другое не убирает один оборванный следующий опрос; скрывает его только
повтор. Опрос, который на стороне сервера не идемпотентен (забирает то,
что вернул, без подтверждения следующим опросом), может потерять ответ,
если его оборвали в пути.

**Как убрать сервер.** Удалите его запись из `spec.servers` (о добавлении —
`introducing` в [status](#status)). Копии отбрасывают его, когда kubelet
обновит их файл (до 90 с), и перестают пользоваться его туннелем;
контроллер узнаёт за секунды. Для управляемого сервера оператор хранит то,
что нужно контроллеру, чтобы достучаться до его агента и чего в spec больше
нет, в `status.peers.leaving` (адрес, имя в сертификате, отпечатки, когда
сервер убрали; берёт их из конфигурации контроллера, применённой
последней) и пишет в конфигурацию контроллера как `accounts.leaving`.
Контроллер там ничего не регистрирует и не продлевает; когда ни одна копия
больше не сообщает о сервере (не позже чем через 3 минуты после того, как
его убрали: копия, чей файл не обновился, например копия прежнего поколения
конфигурации во время обновления оператора, тогда теряет этот туннель), он
снимает все места кластера у этого агента, как при удалении объекта, и
сообщает об этом; оператор убирает запись. Пока это идёт, это плановое
изменение (`server_removed`: `Progressing` `ChangeInProgress`, `/status`
контроллера и веб-интерфейс, «Убираемые серверы»), вердикт остаётся `ok`, а
`status.peers.slotsHeldAt` хранит сервер, пока его места не сняты. События:
одно Normal `SlotsReleasing` с именем сервера, затем одно Normal
`SlotsReleased`. Те же сокращения, что при удалении: у агента, который не
знает ключа контроллера, или который не отвечает и у которого мест кластера
не было, снимать нечего. Снятия ждут до `spec.deletion.timeout` (5 мин) от
того, как сервер убрали, — перезапуск оператора или контроллера в это время
его не теряет, память — статус; потом запись убирается с Warning
`SlotsReleaseTimeout`, где назван сервер и команда, которая снимает то, что
могло остаться (`runuser -u bannin -- bannin delete -cluster <кластер> -yes`
на этом сервере); остальное снимет аренда агента. С
`spec.deletion.releaseSlots: false` ничего не снимается (одно Normal
`SlotsReleaseSkipped` с этой командой). Сервер, **возвращённый** (то же имя)
до конца снятия, перестаёт убираться и сохраняет места: ни удаления, ни
новой регистрации. **Переименованный** сервер (его запись под другим именем,
тот же адрес агента) не снимается: места называются по кластеру и копии, а
не по серверу, так что места у этого агента — места переименованного
сервера (`slotsHeldAt` переходит на новое имя). Смена адреса агента у
сервера с тем же именем переводит его к новому агенту; места у старого
оставлены его аренде. Если убран **последний** сервер с агентом, его места
тоже снимаются: контроллер сохраняет связь с агентами (блок `accounts` без
серверов, кроме убираемого, смонтированные ключевая пара клиента и центр,
`status.peers` с кластером), пока о снятии не сообщат или не выйдет время;
потом они убираются, и поды контроллера один раз перезапускаются.
Контроллер старше 1.9.0 (только пока его заменяет обновление: он читает
конфигурацию своего поколения) места убранного сервера не снимает; если ни
один новый контроллер не сообщит о снятии в срок, запись кончается с её
Warning.

**Удаление.** `kubectl delete egresses.watari.ifzenelse.space X`: финализатор
`watari.ifzenelse.space/release-slots` включает у контроллера `accounts.decommission`
(снять все места своего кластера у агентов — кластера из
`status.peers.cluster`), ждёт `accounts.decommissioned` (до
`deletion.timeout`, 5 мин; агентов, у которых снимать нечего, не ждут, см.
[Удаление](#удаление)), затем снимается; объекты (вместе с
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
`no_answer_yet` / `lists_pending` (с 1.9.3) / `discovery_pending` (с 1.10.0; см. «Запуск контроллера» в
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
(JSON); метрики оператора `watari_operator_reconciles_total{result}`,
`watari_operator_egresses`, `watari_operator_leader` и всё, что отдают
контроллер и копии (ниже).
Под-клиент в первые секунды своей жизни может получить отказ или потерять
соединение. Некоторые CNI (например, k3s и k3d с kube-router) пропускают
новый под через NetworkPolicy только после того, как их контроллер политик
узнал адрес пода, а это занимает около секунды. Разовый клиент, который
подключается сразу после запуска, получает `connection refused` или
истечение времени подключения (встречались оба случая); хватит повтора
любой ошибки с коротким временем подключения (`curl --connect-timeout 3
--retry 5 --retry-delay 1 --retry-all-errors`; один `--retry-connrefused`
не повторяет истечение времени) или задержки готовности, а долгоживущий
клиент этого не замечает.
Если в кластере есть другой CRD вида `Egress` (во множественном числе
`egresses`) из другой группы API, например `egresses.crd.antrea.io` у Antrea
или прежняя установка с другой группой, `kubectl` может понять `egress` как
его. Поэтому каждая команда этой документации, которая меняет или удаляет
объекты, и каждая команда, которую печатает сам продукт
(`status.rollout.hint`, команда подтверждения в условиях, событиях и
веб-интерфейсе), использует полное имя `egresses.watari.ifzenelse.space`;
примеры только для чтения оставляют короткое `egress` — в таком кластере и
там пишите полное имя (`kubectl get egresses.watari.ifzenelse.space -A`).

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

Что где собирается:

- **копии** (`watari_upstream_*`, `watari_proxy_*`, `watari_config_*`,
  `watari_notify_*`, `watari_build_info`): их туннели, соединения и трафик;
- **контроллер** каждого объекта (`watari_controller_*`): вердикт, копии,
  серверы, статистика соединений по серверам, выпуск версий и
  масштабирование, менеджер подключений;
- **агенты bannin** (`bannin_*`) — через контроллер: агент на VPN-сервере
  отдаёт свои метрики по тому API, которым контроллер и так пользуется
  (`GET /v1/metrics`, mTLS, агенты 1.10.0 и новее), а контроллер, ведущий
  менеджер подключений, читает их раз в минуту и отдаёт на своём порту
  метрик с меткой `upstream`; остальные реплики контроллера их не отдают
  (см. «Ряды ведущего контроллера» ниже). Для этого на VPN-сервере ничего не слушает и
  правила экрана не меняются; кластеру агент отдаёт только своё состояние
  (версия, режим только для чтения, сверка, расхождения, срок сертификата,
  все слоты и свой лимит слотов) и цифры самого этого кластера (его слоты и
  лимит, его операции и отказанные запросы) и ничего о других кластерах.
  У агента 1.8.0–1.9.x этой ручки нет: он просто не даёт рядов `bannin_*`
  (без ошибок и предупреждений);
- **оператор** (`watari_operator_*`) — на порту 9090 своих подов.

Каждый путь ниже работает буквально как написан: выберите один.

**1. Prometheus Operator** (kube-prometheus-stack и подобные):

```sh
helm upgrade watari oci://ghcr.io/ifzenelse-team/charts/watari -n watari-system --reuse-values \
  --set metrics.serviceMonitor.enabled=true --set metrics.podMonitor.enabled=true \
  --set metrics.prometheusRule.enabled=true --set metrics.grafanaDashboard.enabled=true
# ваш Prometheus выбирает мониторы и правила по метке, часто release: <его релиз>:
#   --set metrics.serviceMonitor.labels.release=prometheus (так же для podMonitor, prometheusRule)
kubectl patch egresses.watari.ifzenelse.space watari -n watari --type merge \
  -p '{"spec":{"metrics":{"enabled":true,"podAnnotations":false}}}'
```

`metrics.podMonitor` — один PodMonitor для контроллеров и копий всех
объектов (поды с метками `app.kubernetes.io/managed-by: watari-operator`,
`app.kubernetes.io/name` `watari` или `watari-controller` и портом с
именем `metrics`; все namespace при `watch.mode: all`, иначе наблюдаемые);
имя объекта становится меткой цели `app_kubernetes_io_instance`.
`podAnnotations: false` не даёт задаче по аннотациям опрашивать поды второй
раз; если задан `spec.metrics.from`, пустите в него Prometheus.
`metrics.serviceMonitor` опрашивает оператора (`namespace`, `interval`,
`scrapeTimeout`, `labels`, `relabelings`, `metricRelabelings`; кто может
подключаться — `networkPolicy.metricsFrom`).

**2. Обычный Prometheus** с поиском целей в Kubernetes. Ему нужно читать и
отслеживать поды (ClusterRole с `get`, `list`, `watch` на `pods` для его
ServiceAccount); конфигурация опроса (сквозной прогон берёт ровно этот
блок из английской версии документа):

```yaml
scrape_configs:
  - job_name: watari                    # контроллеры и копии объектов Egress (и агенты — через контроллеры)
    kubernetes_sd_configs: [{role: pod}]
    relabel_configs:
      - {action: keep, source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_managed_by], regex: watari-operator}
      - {action: keep, source_labels: [__meta_kubernetes_pod_container_port_name], regex: metrics}
      - {source_labels: [__meta_kubernetes_namespace], target_label: namespace}
      - {source_labels: [__meta_kubernetes_pod_name], target_label: pod}
      - {source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_instance], target_label: app_kubernetes_io_instance}
      - {source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_name], target_label: app_kubernetes_io_name}
  - job_name: watari-operator           # оператор (порт 9090 его подов); имя задачи оставьте: это имя оператора, по нему выбирает WatariOperatorNoLeader
    kubernetes_sd_configs: [{role: pod, namespaces: {names: [watari-system]}}]
    relabel_configs:
      - {action: keep, source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_name], regex: watari-operator}
      - {action: keep, source_labels: [__meta_kubernetes_pod_container_port_name], regex: metrics}
      - {source_labels: [__meta_kubernetes_namespace], target_label: namespace}
      - {source_labels: [__meta_kubernetes_pod_name], target_label: pod}
```

Затем `spec.metrics.enabled: true` в объектах (как в пути 1, с
`podAnnotations: false`, если у того же Prometheus есть и задача по
аннотациям). Правила — файлом правил (`rule_files:`) из чарта:

```sh
helm template watari oci://ghcr.io/ifzenelse-team/charts/watari -n watari-system \
  --set metrics.prometheusRule.enabled=true --show-only templates/prometheusrule.yaml | yq '.spec' > watari-rules.yaml
```

Дашборд: импортируйте `charts/watari/dashboards/watari.json` в Grafana
(Dashboards → New → Import) и выберите источник данных Prometheus.

**3. Поиск по аннотациям** (`metrics.podAnnotations`, по умолчанию
включено): `prometheus.io/scrape: "true"`, `prometheus.io/port: "9091"`,
`prometheus.io/path: /metrics` на подах копий и контроллера — для
Prometheus, который опрашивает поды по этим аннотациям (задача
`kubernetes-pods` чарта prometheus-community, она переносит метки подов
через `labelmap`, так что у целей есть `app_kubernetes_io_instance`, как
выше). Ключ, заданный и в `copies.podAnnotations`, берёт значение оттуда:
старую `prometheus.io/port: "9090"` оттуда нужно убрать. Оператора
опрашивает отдельная задача (путь 2).

**Метки.** Дашборд и правила опираются на метки целей `namespace`, `pod` и
`app_kubernetes_io_instance` (объект Egress; `app_kubernetes_io_name`
отличает контроллер от копий). Свои метки у метрик: `upstream` (сервер из
`spec.servers`; и у метрик агентов), `watari_instance` (копия, у рядов
контроллера по копиям) и небольшие постоянные наборы (`state`, `kind`,
`result`, `cause`, `reason`, `direction`, `proxy`, `op`, `phase`,
`scope`). У рядов контроллера по копиям есть и метка `instance` (с 1.0);
опрос даёт каждой цели свою метку `instance`, поэтому без `honor_labels`
та приходит как `exported_instance`: пользуйтесь `watari_instance` (1.10.0),
у неё то же значение при любой конфигурации опроса.

**Ряды каждой реплики контроллера.** Остальные ряды `watari_controller_*`
приходят с каждого пода контроллера с одинаковыми значениями: каждая
реплика сама опрашивает копии. Запрашивайте их по объекту, не суммируя по
`pod` или `instance`: при двух репликах `sum by` удваивает. Счётчики
статистики соединений (`watari_controller_tunnel_*`) берутся по рядам и
сводятся по репликам до любой суммы:
`sum by (namespace, app_kubernetes_io_instance, upstream) (max by (namespace, app_kubernetes_io_instance, watari_instance, upstream) (rate(watari_controller_tunnel_connections_established_total[5m])))`
(дашборд делает так с 1.10.0; это проверяет тест).

**Выбор копии.** Переменная дашборда `instance` — имя копии
(`watari_instance`): имя пода в режиме fixed, имя ноды в режиме daemonset.
Панели собственных метрик копий, у которых метка `pod` их опроса, находят
поды по этому имени в `watari_build_info` самой копии (её метка `instance`,
после опроса без `honor_labels` — `exported_instance`), поэтому одну копию
можно выбрать в обоих режимах (с 1.10.0; раньше в режиме daemonset эти
панели были пустыми).

**Ряды ведущего контроллера.** Ряды агентов `bannin_*` приходят только
с одного пода контроллера — реплики, ведущей менеджер подключений (у неё
`watari_controller_accounts_leader` равен 1); при двух репликах
контроллера их отдаёт один под, другой — ни одного, так задумано. При
смене ведущего (перезапуск контроллера, выкатка его Deployment,
освобождение ноды) ряды переезжают на под нового ведущего: ряды старого
пода заканчиваются, ряды нового начинаются с другой меткой `pod`, с
промежутком до одного чтения агентов (минута; новый ведущий читает агента
при первом удачном списке у него, не дольше `accounts.interval`).
Счётчики агента (`bannin_client_operations_total`,
`bannin_client_rejected_total`, `bannin_reconcile_total`) считает сам
агент, поэтому ряды нового пода начинаются со значения агента, а не с
нуля. Запрашивайте их по объекту, никогда по `pod` или `instance`:
датчики — `max by (namespace, app_kubernetes_io_instance, upstream, …)`,
счётчики — сведя поды до `rate`:
`rate((max by (namespace, app_kubernetes_io_instance, upstream, op, result) (bannin_client_operations_total))[5m:30s])`
(`sum by` от `rate` по подам удваивается, пока две реплики на миг отдают
их обе, `max by` от него — вдвое меньше при смене). Так устроено каждое
выражение дашборда с `bannin_*` (это проверяет тест); ни одно правило
оповещений чарта их не читает, а своё правило по ним сводите так же и с
`for` длиннее промежутка, чтобы смена ведущего его не включала и не
снимала.

**Число рядов** ограничено конфигурацией, а не трафиком: ни одна метка не
несёт клиента, адрес назначения или соединение. На объект: около 40 рядов
контроллера, плюс около 25 на сервер, плюс 15 на пару копия × сервер (с
гистограммами соединений, по 12 корзин), плюс до 200 рядов агента на
сервер (контроллер пропускает не больше и только известные ему имена); на
под копии — около 30 на сервер. Значения извне несут только метки `exit_ip`
и `country` (`watari_upstream_exit_info`,
`watari_controller_upstream_exit_info`: по ряду на используемый адрес
выхода, новый — когда выход сервера меняется) и `node`
(`watari_controller_instance_node_info`).

**Стабильность.** С 1.10.0 имена, типы, единицы и имена меток метрик,
перечисленных в `docs/reference.ru.md` (копии — «Служебный порт»,
контроллер — его `GET /metrics`, менеджер подключений и агенты —
«Подключения в контракте»), метрик оператора
(`watari_operator_reconciles_total{result}`, `watari_operator_egresses`,
`watari_operator_leader`, `watari_operator_build_info{version}`) и самого
агента (`bannin/README.ru.md`, «Метрики») стабильны, включая ряды
`bannin_*`, которые отдаёт контроллер: в пределах 1.x к ним только
добавляют (новые метрики, новые значения меток вроде нового `result` или
`kind`, новые метки у ряда — только если старые сохраняют смысл). Метрика,
которую переименуют или уберут, остаётся ещё хотя бы на одну минорную
версию и сначала помечается устаревшей в этом списке и в CHANGELOG. Не
входят: тексты `help`, метрики Go и процесса (`go_*`, `process_*`) и
значения `exit_ip`, `country`, `node`, `version`. Счётчики обнуляются при
перезапуске процесса, который их держит (счётчики соединений по серверам у
контроллера — при его перезапуске, счётчики агента — при перезапуске
агента); `rate()` и `increase()` это учитывают.

**Дашборд.** `charts/watari/dashboards/watari.json` (собирается из
`internal/dashboard`, `go generate ./internal/dashboard`; тест проверяет,
что каждое выражение называет метрику, которую код регистрирует, а
сквозной прогон — что каждое возвращает данные): обзор (вердикт, копии,
серверы по состоянию, проблемы, трафик, запросы, ошибки), строки по
объектам, по серверам и по копиям, хронология выпуска версий и
масштабирования, агенты (ответы, отказы, слоты и лимиты, аренды, операции,
версии, сертификаты) и оператор. Переменные: источник данных, namespace,
Egress, сервер, копия; несколько объектов в одном кластере суммируются или
показываются рядом. `metrics.grafanaDashboard.enabled: true` кладёт его в
ConfigMap для sidecar дашбордов Grafana (метка `grafana_dashboard: "1"`,
задаётся `label` и `labelValue`; `namespace`, `labels`, `annotations`,
например `grafana_folder`).

### Правила оповещений

`metrics.prometheusRule.enabled: true` создаёт PrometheusRule (обычный
Prometheus берёт те же группы файлом правил, путь 2 выше). Метки — те, что
дают пути выше. Каждое правило можно выключить (`disabled: [<имя>]`);
`for.*`, `severity.*` и `thresholds.*` задают, когда оно срабатывает и
насколько громко; `runbook_url` ведёт к абзацам ниже в документации
выпуска самой диаграммы (`blob/<тег>/docs/operator.md` на GitHub, тег — из
`appVersion` диаграммы; `main` для диаграммы из дерева исходников);
`runbookURL` задаёт другой адрес (свою копию документации), пустое
значение — без `runbook_url`. Всем, кроме последнего, нужны метрики контроллеров (`spec.metrics.enabled`):
контроллер, который не опрашивается вовсе, не даёт ни рядов, ни
срабатывания, поэтому добавьте и `absent(watari_controller_verdict)`, если
объект должен быть в каждом кластере. Каждое выражение сводит ряды по
объекту без `pod` и `instance` и читает ряды, которые отдаёт каждая
реплика контроллера (ни одно не читает `bannin_*` ведущего): перезапуск
контроллера или смена ведущего сами по себе правило не включают и не
снимают.

| Правило | Срабатывает, когда | Через (по умолчанию) | Важность |
|---|---|---|---|
| `WatariEgressVerdict` | вердикт critical или unknown | `for.verdict`, 5m | critical |
| `WatariEgressDegraded` | вердикт degraded | `for.degraded`, 30m | warning |
| `WatariRolloutWaitingPromotion` | проверенная пробная копия ждёт подтверждения | `for.promotion`, 1h | warning |
| `WatariServerStandsOut` | сервер выделяется среди серверов объекта | `for.standsOut`, 30m | warning |
| `WatariAgentSlotsNearLimit` | слоты у агента дошли до `thresholds.slotsRatio` (0.9) лимита | `for.slots`, 15m | warning |
| `WatariAgentRefusesCluster` | агент отвечает, но не пускает контроллер | `for.agentRefused`, 15m | warning |
| `WatariAgentUnreachable` | агент не отвечает | `for.agentDown`, 15m | warning |
| `WatariClientCertificateExpiry` | клиентский сертификат контроллера истекает в пределах `thresholds.certificateDays` (14) дней | `for.certificate`, 10m | warning |
| `WatariOperatorNoLeader` | нет ведущей копии оператора | `for.leader`, 5m | critical |

#### WatariEgressVerdict

Контроллер объекта говорит critical (ни одна копия не может обслуживать:
нигде нет здорового туннеля или нет готовой копии) или unknown (свежего
цикла опроса не было). Клиенты прокси получают ошибки.
`kubectl -n <ns> describe egress <имя>` и
`kubectl -n <ns> get egress <имя> -o jsonpath='{.status.issues}'` называют
причину; веб-интерфейс и строка «Servers» дашборда показывают, какие
серверы лежат. Обычные причины: VPN-серверы не работают или недоступны из
кластера (проверьте сервер, его экран, выход кластера), копии падают
(`kubectl get pods -l app.kubernetes.io/instance=<имя>`) или контроллер до
них не достаёт (NetworkPolicy, DNS). Unknown при работающих копиях — завис
или перезапускается сам контроллер. Только что запущенный контроллер
говорит unknown (`no_answer_yet`, `lists_pending`, `discovery_pending`) не
дольше `poll.stale_after` (15 с) — гораздо меньше `for.verdict`: перезапуск
контроллера тревогу не поднимает.

#### WatariEgressDegraded

Прокси работает, но с меньшим запасом: часть серверов или копий не
работает, есть расхождение из `spec.controller.degradeOn`, или застрял шаг
выпуска версии или масштабирования. `status.issues` перечисляет каждую
причину и что делать. Срочного ничего, пока не стало critical; исправьте до
следующего отказа сервера.

#### WatariRolloutWaitingPromotion

Новая версия (обновление оператора или смена образа) проверена на пробной
копии и ждёт подтверждения, а остальные копии ещё на прежней. Если пробная
копия в порядке, выполните команду из `status.rollout.hint`
(`kubectl annotate ... promote=<версия>` или `spec.rollout.promote` в
GitOps); иначе откатите изменение.

#### WatariServerStandsOut

За последний час соединения через сервер чаще обрываются (`kind="abnormal"`:
сбросы, тайм-ауты, нет данных) или дольше ждут первого байта
(`kind="slow"`), чем через другие серверы объекта. На вердикт не влияет.
Сравните строку сервера на дашборде (доля обрывов, p95 первого байта,
задержка проверок) с остальными; посмотрите нагрузку VPN-сервера, его сеть
и провайдера. Если не проходит — уберите его из `spec.servers` (или выведите
из работы).

#### WatariAgentSlotsNearLimit

Слоты у агента занимают почти весь лимит: `scope="client"` — лимит этого
кластера у агента (`clients[].max_slots`), `scope="server"` — лимит сервера
(`peers.max_slots`, все клиенты). Следующей копии (запас при выпуске
версии, рост числа копий, новая нода в режиме daemonset) слот не дадут.
Поднимите лимит на VPN-сервере (`bannin client add -update ... -max-slots N`
для клиента, `peers.max_slots` в конфигурации агента для сервера) или
удалите слоты-сироты (`status.upstreams[].agent.orphan_slots`).

#### WatariAgentRefusesCluster

Агент отвечает, но не пускает контроллер: `reason="source"` (адреса, с
которого подключается кластер, нет в `allowed_sources` клиента) или
`reason="key"` (ключ или имя контроллера не зарегистрированы или удалены).
Сразу после создания объекта это ожидаемое ожидание регистрации.
`status.peers.refused` объекта и его события содержат точную команду
`bannin client add` для сервера; `bannin rejected` на сервере показывает
отклонённые адреса. Туннели работают, пока не истекут аренды слотов.

#### WatariAgentUnreachable

Контроллер дольше порога не достаёт до агента (тайм-аут, отказ в
соединении, ошибка TLS). Туннели работают, но слоты там не регистрируются,
не продлеваются и не освобождаются, и истекают вместе с арендой
(`status.upstreams[].agent.slots_expire_at`). Проверьте службу агента на
VPN-сервере (`systemctl status bannin`), его порт (7443) из кластера и
сертификат агента против отпечатков или CA объекта.

#### WatariClientCertificateExpiry

Клиентский сертификат, который контроллер предъявляет агентам
(`spec.peers.clientSecretName` или пара, созданная оператором), истекает
в пределах `thresholds.certificateDays`. В режиме CA его должен обновить
выпускающий (cert-manager: проверьте ресурс Certificate и его issuer);
обновлённый файл контроллер подхватывает сам. Истёкший сертификат агенты
отвергают (следом сработает WatariAgentRefusesCluster), и аренды
кончаются. Самоподписанный сертификат, созданный оператором, живёт долго, и
на практике это правило по нему не срабатывает.

#### WatariOperatorNoLeader

Ни одна копия оператора не держит аренду: объекты Egress не приводятся к
`spec` (нет новых объектов, изменений, подтверждений выпуска, освобождения
слотов при удалении), а работающие прокси и контроллеры продолжают
работать. Проверьте поды оператора в его namespace
(`kubectl -n watari-system get pods,lease`), их журналы и доступ к API.
Правило выбирает метрики оператора по `namespace` и `job` (имя оператора):
на пути 2 оставьте имя задачи `watari-operator` (релиз `watari`) или
замените его на имя своего оператора.

## Обновления и расхождение версий

**Начиная с 1.8.0 версия обновляется на месте**: `helm upgrade` на более
новый чарт ([Обновление](#обновление)) по правилам ниже, а агент на
VPN-сервере — `sh install.sh -S -v <новая версия>` (`bannin/README.ru.md`,
«Повседневное»: `-S` ещё проверяет подпись выпуска). **Сама 1.8.0 ставится с нуля.** Пути обновления до неё
нет ни с 1.7 и более ранних (другая группа API и другие имена: поставьте
1.8.0 рядом со старой версией, как [Обновление](#обновление) описывает для
другой группы API), ни с кандидата в выпуск 1.8.0 (удалите его объекты,
пока работает его оператор, удалите его ([Удаление](#удаление)), снимите
его агентов, затем поставьте 1.8.0 и её агентов заново).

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
образа и версии сборки оператора (при дайджесте — образа под тегом своей
сборки: одна сборка — одно поколение, с каким бы тегом её ни запустили).
ConfigMap назван в шаблоне пода, поэтому:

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
шаблоне пода и нет ни выпуска, ни планового изменения. В обоих случаях
контроллер должен ещё сообщить по своим спискам подов, что ни один под
объекта этот ConfigMap больше не монтирует — поды контроллера и копий в
любой фазе, в том числе завершающиеся (`scaling.config_mounts` его
`/status`): статус Deployment не считает завершающиеся поды, а только что
запущенный контроллер ещё не прочитал списки подов (до этого он считает все
копии стоящими на текущем шаблоне). Без этих подтверждений они остаются; пока
под из списка ещё монтирует такой ConfigMap, условие `Reconciled` говорит,
что поды прежнего поколения ещё работают.
ConfigMap, не принадлежащий объекту Egress, не удаляется никогда.

**2. Программа не падает от ключа, которого не знает.** Работающие копия и
контроллер пропускают ключи конфигурации, которых их версия не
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
| оператор N, копии закреплены через `spec.image` на более старой версии (1.8.0 или новее) | неограниченно | копии пропускают незнакомые ключи (`config_unknown_keys` их называет); то, что эти ключи включают, на таких копиях не работает |
| оператор N−1 (`helm rollback`), поды N | пока не закончится выпуск обратно | те же правила зеркально, см. ниже |
| агент на VPN-сервере N−1 (1.8.0 или новее), оператор и контроллер N | пока агента не обновят вручную (`sh install.sh -S -v <версия>`) | контроллер говорит с агентом по API своей версии; чего агент ещё не сообщает, то не используется (с агентом 1.8.0 команды `-update` опознают клиента так, как решает сертификат контроллера, а не так, как его зарегистрировали у агента; `bannin rejected` есть только у нового агента). Эту пару проверяет `E2E_OLD_AGENT=1` сквозного прогона |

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
6. Когда контроллер сообщает, что выпуск закончен, и по его спискам подов
   ни один под (старые копии контроллера и копии, в том числе
   завершающиеся) не монтирует прежний ConfigMap, оператор удаляет прежние
   ConfigMap и убирает аннотацию. ConfigMap никогда не удаляется из-под
   работающего пода, поэтому событий `FailedMount` нет.

**Изменение `spec`, пока работают старые поды.** Изменение применяется к
объектам и к текущим ConfigMap сразу: пробная копия и все уже заменённые
копии его перечитывают. Копии, которые ещё на прежней версии, его **не
получают**: их конфигурация заморожена. Они получат его, когда выпуск их
заменит, — после подтверждения. Объект говорит об этом, пока это так:
условие `Reconciled` остаётся `True` с сообщением «объекты созданы и
приведены к spec (generation N); копии, которые ещё не на целевой версии,
работают с конфигурацией, написанной для их версии: изменения spec дойдут до
них, когда выпуск версии их заменит (см. status.rollout)» (и то же про копии
контроллера, пока выкатывается Deployment). То, что не входит в файл конфигурации копий, не
замораживается: контроллер заменяется за минуту, так что `spec.rollout`,
`spec.copies`, `spec.controller`, агенты серверов, а также Service, PDB и
NetworkPolicy следуют за `spec` сразу. Если изменение должно дойти до всех
копий сейчас (заменён сервер, умер адрес пробы) — подтвердите выпуск или
на время задайте `spec.rollout.promote: auto`.

**Откат.** `helm rollback` запускает прежний оператор. Он пишет конфигурации
*своего* поколения (под прежними именами; если они были удалены — заново) и
применяет свои шаблоны; поды более новой версии держат ConfigMap более
нового поколения, пока контроллер не вернёт их назад (копии возвращаются тем
же порядком, без ворот), после чего этот ConfigMap удаляется. Вернуть только копии (прежний `spec.image.tag` при
том же операторе) — обычный выпуск в пределах одного поколения.

**Чего не закрывает правило 1.** Два случая держатся только на правиле 2:
тег образа, который перезаписали и скачали под тем же именем с той же
версией сборки (пользуйтесь неизменяемыми тегами или дайджестами), и копии,
закреплённые на более старом образе.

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

**Готовность.** Каждая копия оператора, ведущая или нет, готова (`/readyz`
200), когда сама один раз получила список вида `Egress` в каждой области
наблюдения (все namespace или каждый namespace режима `watch.mode: own`/`list`);
смена ведущей на это не влияет, и готовая копия остаётся готовой. Область,
список которой пока не получить (CRD не установлен, Role наблюдаемого
namespace ещё не создана), повторяется с паузой от 1 с, удваивающейся до
15 с, так что копия готова не позже чем примерно через 15 с после того, как
список стал доступен; уже полученные области повторно не запрашиваются.
Пока копия не готова, `/readyz` отвечает 503 и называет каждую область без
списка и её последнюю ошибку, а в журнале — одна строка `WARN` на область и
смену ошибки.

**Server-side apply с `force`**: оператор владеет полями, которые задаёт;
объект с тем же именем, не принадлежащий объекту Egress (созданный руками,
другим инструментом или файловой установкой), он не забирает никогда
(`OwnedByOther`). `spec.replicas` StatefulSet не применяет (иначе сбрасывал бы число копий, которое ведёт контроллер).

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
| оператор (условия, события, `status.message`) | чарт: `lang` → `WATARI_LANG` | `en` |
| конфигурация копии | `language`; `notify.telegram.language` | `en`; язык копии |
| конфигурация контроллера | `language`; `alert.language` | `en`; язык контроллера |

Оператор переносит `spec.language` в обе конфигурации (копий и
контроллера), а `spec.notifications.language` — в `notify.telegram.language`
копий и `alert.language` контроллера.

**Порядок выбора.** Службы (копия `watari`, `watari controller`, `watari
operator`): флаг `-lang` → переменная `WATARI_LANG` → `language` в
конфигурации → `en`; локаль службы не учитывают. Разовые команды (`-check`,
`-check-config`, `controller -check`, `keygen`, `fingerprint`,
`ui-password`, `-notify-test`, справка): флаг → переменная → конфигурация
(если команда её читает) → локаль (`LC_ALL`, `LC_MESSAGES`, `LANG`) → `en`.
HTTP (`/status`, `/check`, веб-интерфейс, `/v1/*`): параметр `?lang=en|ru` →
заголовок `Accept-Language` → язык сервера; в ответе — `Content-Language` и
`Vary: Accept-Language`. Веб-интерфейс: переключатель языка в шапке
запоминается в cookie `watari_lang`; без него — `Accept-Language`, затем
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

**После** неё оператор новой группы не видит объектов старой, и миграции
нет: поставьте новую версию с нуля (объекты старой группы удалите при
работающем старом операторе, чтобы освободились их места).

Путь модуля Go — `github.com/ifZenElse-team/watari` (адрес репозитория).
Сменить его — это `go.mod`, импорты (`gofmt -r` или `sed`) и команды
сборки, задающие версию (`-ldflags -X <модуль>/internal/app.Version=…` для
`watari` в `deploy/Dockerfile`, `-X
<модуль>/bannin/internal/version.Version=…` для агента). Клиент агента (`bannin/client`) — часть того же модуля: частный
модуль и токен для сборки не нужны.

## Сквозной прогон (k3d)

`hack/e2e-k3d.sh` — на чистом кластере k3d без внешних сервисов (кроме
интернета для проб; k3s исполняет NetworkPolicy): собирает образ,
`helm install` в `watari-system` (следит за всеми namespace, политики
допуска в `Deny`), поднимает VPN-сервер (контейнер
`amneziavpn/amneziawg-go` в сети кластера, NAT) с настоящим агентом bannin
внутри (режим pinned), создаёт объекты Egress в других namespace и
проверяет:

| Шаг | Что доказано |
|---|---|
| `upgrade` | обновление на месте с выпущенной версии, как в рабочей установке (первым, на кластере без релиза): **опубликованный** чарт `E2E_FROM_VERSION` (1.8.0), установленный без значений (его образ с ghcr.io), Egress в `e2e-up-fixed` (fixed, 2 копии; как рабочая установка в режиме CA: клиентский сертификат от одноразового центра с URI SAN в `spec.peers.clientSecretName`, агент в режиме mixed, регистрация вручную по `-uri`, потому что 1.8.0 печатает `-key`; `E2E_UPGRADE_CA=0` оставляет его и агента на закреплённых ключах) и в `e2e-up-ds` (daemonset, закреплённый ключ, созданный оператором), зарегистрированы, ok; их объекты как есть проходят политики допуска этого дерева (серверный пробный update от имени оператора и контроллера под копиями политик в `Deny`); проба через каждый прокси раз в секунду; `helm upgrade --reset-then-reuse-values` на чарт и образ этого дерева с его значениями по умолчанию, так, как Flux применяет версию чарта и `image.digest`, изменённые вместе (`E2E_UPGRADE_DIGEST=1`, по умолчанию): сначала чарт `E2E_FROM_VERSION` с дайджестом образа этого дерева под старым тегом, через `E2E_UPGRADE_CHART_LAG` (8) с — чарт этого дерева (`0`: один `helm upgrade` без дайджеста); с этого момента до конца раскатки VPN-сервер применяет новый пир с опозданием `E2E_UPGRADE_PEER_DELAY` (8) с, так что каждый новый туннель поднимается медленно, как на настоящем сервере; пробная копия ждёт продвижения (на новой версии ровно одна копия), команда из `status.rollout.hint` продвигает, выкатка заканчивается `done`. Ни одного неудачного запроса пробы (медленные ответы считаются отдельно, не как неудачи: `--max-time 60`); `VERDICT` ok или degraded и не больше одной неготовой копии в каждом замере (раз в 5 с); кластер мест, клиентский ключ контроллера, конфигурация клиентов агента и имена мест не изменились (новая регистрация не нужна), а объект в режиме CA теперь показывает `clientIdentityKind: uri` и `registerCommand` с `-uri`; ConfigMap старого поколения удалены; ConfigMap объекта и шаблоны подов Deployment контроллера, StatefulSet и DaemonSet записываются каждую секунду: промежуточное поколение конфигурации показывается со временем жизни, а шаблон, изменившийся больше одного раза (или больше одного нового ReplicaSet или ControllerRevision с начала обновления), — провал шага (лишняя выкатка, #67); первый вердикт новых контроллеров в журнале — не `degraded`, ни один не пишет «Kubernetes API unavailable» (#68) и ни один не пишет «verdict changed» на уровне предупреждения: они запускаются во время выкатки, а переход в причину запуска — info (#84); фаза выпуска каждого объекта, записанная каждую секунду и по журналу новых контроллеров, ни разу не `blocked` (#71), `status.version` объекта (записывается вместе с ней) меняется не больше одного раза и не возвращается к уже показанной версии (#92), фаза одной цели движется только вперёд (pending, canary, verify/waiting_promotion/promoting) и не бывает `idle` или `done` до того, как выпуск продолжится (#95), и предупреждения «instance poll failed» они не пишут (#72); ни одного события Warning, кроме проваленных проб стартующих или уходящих подов и повторов EndpointSlice; политики допуска релиза ни разу не отказали и не предупредили (`apiserver_validating_admission_policy_check_total` API-сервера), оператор не получил предупреждений API; оператор достаёт до контроллеров. Затем релиз удаляется (CRD остаётся), агент возвращается в режим pinned. Если чарт или образ этой версии не скачиваются (5 попыток через 15 с), шаг пропускается со строкой об этом, и последняя строка его называет («passed except the skipped: upgrade»); `E2E_REQUIRE_UPGRADE=1` делает это ошибкой. `E2E_UPGRADE_MODES` выбирает объекты |
| `managed` | Egress в `e2e-a`: оператор создал объекты там; кластер мест по умолчанию — `e2e-a-e2e-<id>` с первыми 6 знаками UID `kube-system`; контроллер зарегистрировал места у агента; копии подняли туннели по ключам, рождённым в них; вердикт ok; HTTP CONNECT и SOCKS5 через Service прокси; NetworkPolicy контроллера пускает оператора из `watari-system` (status доходит) и больше никого (под `watari-system` без метки оператора и клиентский под — отказ). Затем оба пода контроллера устоявшегося объекта заменяются: в их журналах нет вердикта `degraded` и нет «Kubernetes API unavailable» (#68) |
| `limits` | Egress `lim` в `e2e-a` с одной копией, зарегистрированный у агента так, как это сделал бы человек для одной копии (`bannin client add … -max-slots 1`); число копий поднято до 2: за 60 с причина `Ready` — `AgentSlotLimit`, `status.peers.refused` называет сервер, причину, копию и команду `bannin client add -update … -max-slots <n>`, событие Warning; команда, выполненная у агента, → `2/2`; удаление объекта снимает оба места |
| `ca` | Egress `ca` в `e2e-a` с клиентским сертификатом от одноразового центра (openssl, URI SAN) в `spec.peers.clientSecretName`, агент в режиме mixed с этим центром: до регистрации причина `Ready` — `AwaitingRegistration`, без событий Warning; `status.peers.clientIdentityKind` — `uri`, `registerCommand` опознаёт клиента по `-uri` (не `-key`); сначала регистрация с неверным `-source`: `bannin rejected` считает отклонённые подключения по мере их прихода (растёт за 15 с), объект всё ещё ждёт регистрации; напечатанная команда с `-update`, выполненная после того, как объект прождал `E2E_REGISTER_AFTER` (180 с): место не позже 12 с после неё, а от регистрации до ok при опросе раз в секунду — ни разу не `critical` и ни одного `outage` в журнале контроллера; сертификат перевыпущен с новым ключом — объект остаётся ok, команда не меняется |
| `firststart` | обычный первый запуск: Egress `fs` в `e2e-a` с 2 экземплярами, ключ контроллера которого при создании у агента не зарегистрирован; через `E2E_FIRSTSTART_WAIT` (60 с) выполняется выведенная `registerCommand`; от создания до ok 2/2, с опросом каждую секунду: ни разу не `critical`, ни одного события Warning объекта, ни одного `outage` в журнале контроллера, и второе место не позже чем через 15 с после первого; затем объект удаляется и сразу применяется снова (его поды ещё завершаются): те же проверки по UID нового объекта, ни разу не `ok` до его собственной регистрации, ни разу не ключ прежнего объекта |
| `addserver` | второй VPN-сервер (второй контейнер) добавлен в здоровый Egress `add`: пока его агент ждёт регистрации, вердикт остаётся ok, сервер `introducing`; после регистрации он поднимается; одно событие `ServerAdded` и одно `ServerIntroduced`, ни одного Warning. Затем его убирают из объекта: его места у второго агента исчезают за 4 минуты, `SlotsReleasing` и `SlotsReleased` называют его, ни одного Warning, вердикт всё время ok |
| `multi` | второй Egress с тем же именем в `e2e-b` (режим daemonset) и второй в `e2e-a`: все работают одновременно, `kubectl get egress -A`, ServiceAccount и RoleBinding на объект, в привязке чтения нод — все контроллеры |
| `metrics` | ServiceMonitor, PodMonitor, PrometheusRule и ConfigMap дашборда из чарта отрисовываются с включёнными значениями (ConfigMap проходит проверку сервером, dry run); два объекта Egress в `e2e-m` с `spec.metrics.enabled`; обычный Prometheus (`E2E_PROM_IMAGE`, `mirror.gcr.io/prom/prometheus:v3.17.0`; без Prometheus Operator) с конфигурацией опроса из [Метрики](#метрики), взятой дословно из английской версии, и правилами чарта файлом правил; трафик через оба прокси; затем у каждого запроса дашборда, которому положены данные, они есть (цели оператора, контроллеров и копий подняты, среди них ряды агентов `bannin_*` через контроллеры), остальные (данные только после события или при сбое) и все выражения правил выполняются без ошибки, все правила загружены и здоровы (`hack/e2e/promcheck`); затем объекты, Prometheus и его ClusterRole удаляются |
| `rollout` | смена `spec.image.tag`: обновлена ровно одна (пробная) копия, `waiting_promotion`, в подсказке `-n e2e-a`; аннотация promote — остальные; фаза выпуска, записанная каждую секунду и по журналу контроллеров, ни разу не `blocked` (#71), `status.version` объекта (записывается вместе с ней) меняется не больше одного раза и не возвращается к уже показанной версии (#92), фаза одной цели движется только вперёд (pending, canary, verify/waiting_promotion/promoting) и не бывает `idle` или `done` до того, как выпуск продолжится (#95), и предупреждения «instance poll failed» о заменяемых копиях контроллеры не пишут (#72: это info с причиной) |
| `daemonset` | fixed → daemonset: DaemonSet с владельцем Egress, копия на каждой ноде, StatefulSet 0; два объекта в режиме daemonset одновременно сохраняют свои места (`<кластер>/<нода>`, кластеры разные); выпуск объекта в daemonset с клиентами, которые держат туннели (curl внутри TLS: запрос в секунду к публичному адресу, HTTP/2 и HTTP/1.1; и к `hack/e2e/slowserver` в контейнере VPN-сервера, через `spec.proxy.allowedDestinations`, клиенты, у которых запрос в пути всегда: HTTP/2 запрос в секунду с ответом за 1,1–1,9 с, долгие опросы по 5 с один за другим по HTTP/1.1 и HTTP/2, POST по HTTP/2 в 256 КиБ и 1 КиБ раз в секунду), с проверками как в `rollout` и с `pending` первым: кроме того, ни один запрос не обрывается, и ни одна заменённая копия не обрывает туннели в срок завершения (#58, #66, #90, #94); обратно fixed |
| `conflict` | Egress в `e2e-c` с кластером мест `e2e-a/e2e` у того же агента (и агент даже разрешает его клиенту этот кластер): `PeersClusterConflict`, из него ничего не создано, первый сохраняет места и вердикт; с другим кластером работает; его удаление снимает только его места |
| `security` | `kubectl auth can-i` оператора и контроллера (таблица в [Правах](#права-и-модель-угроз); из namespace оператору можно только get `kube-system`); отказы политик допуска |
| `delete` | удаление объекта: его места сняты (0), чужие на месте, все его объекты (с ServiceAccount и RoleBinding) убраны, его строка в привязке чтения нод убрана |
| `nsdelete` | удаление namespace с работающим Egress внутри: namespace уходит (финализатор ждёт только 30 с, `SlotsReleaseAbandoned`), строка в привязке чтения нод убрана; места у агента остаются до истечения его аренды |
| `modes` | после удаления релиза на все namespace (CRD остаётся): `watch.mode: own` и `watch.mode: list` — объект в наблюдаемом namespace работает, вне — не тронут; права следуют режиму (`auth can-i`); идентификатор кластера в кластере мест по умолчанию есть и там (`controllerNodeAccess` включён в обоих) |

Нужны docker, k3d, kubectl, helm, git, openssl (и go — если не задан готовый
бинарник агента `E2E_BANNIN_BIN`). Переменные — в начале скрипта;
`E2E_STEPS` выбирает шаги. `E2E_OLD_AGENT=1` запускает **выпущенный** агент
`E2E_FROM_VERSION` (`bannin-linux-amd64` из GitHub-выпуска, сверенный с его
`SHA256SUMS`) с оператором и контроллером этого дерева; шаги по умолчанию
тогда `install managed` (случай расхождения версий, когда агент обновлён
позже кластера). В проверки
каждого изменения прогон не входит (нужны `/dev/net/tun` и NET_ADMIN для
контейнера AmneziaWG, и он долгий): его запускают вручную,
`.github/workflows/e2e.yml`. Его входы соответствуют переменным (`steps`,
`from_version`, `upgrade_modes`, `old_agent`, `registry_mirror` →
`E2E_REGISTRY_MIRROR`); `require_upgrade` там по умолчанию включён, так что
пропущенный шаг upgrade проваливает прогон (`E2E_REQUIRE_UPGRADE=1`).

Если шаг не прошёл, скрипт до удаления кластера собирает улики в `diag/`
своего рабочего каталога (путь печатается в конце, каталог остаётся и без
`E2E_KEEP`): ноды и поды всех namespace, `describe` и журналы (текущие и
предыдущие) подов оператора, контроллеров и копий, события всех namespace
по времени, `helm list -A`, объекты `Egress` в YAML и журнал агента bannin из
контейнера VPN-сервера; для шага `upgrade` ещё его замеры состояния,
результаты проб, проверки политик и `helm history`. Workflow выкладывает его артефактом `e2e-diag`.

## Ограничения

- `v1alpha1`: поля могут меняться до `v1beta1` (с переходом без потери данных).
  У CRD эта версия единственная, она и отдаётся, и хранится, так что
  обновление ничего не преобразует; схема должна быть не старше оператора
  ([Обновление](#обновление)), а изменения, требующие действий, перечислены
  в `CHANGELOG.md`.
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
  Оно обновляется при каждой сверке, не реже раза в 15 с; пока выход не
  достиг цели (не все копии на месте и готовы, идёт шаг выпуска или
  запланированное изменение, вердикт не `ok`, контроллер перезапускается) —
  раз в 5 с, так что `kubectl get egress` отстаёт от контроллера на
  несколько секунд. Состояние, которое не достигает цели и не меняет статус
  10 минут, снова обновляется с обычным периодом.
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
