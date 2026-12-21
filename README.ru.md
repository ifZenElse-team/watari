# watari

English: [README.md](README.md)

watari (渡り) по-японски — «переправа»: выход кластера Kubernetes в интернет через VPN-серверы
[AmneziaWG](https://github.com/amnezia-vpn/amneziawg-go): HTTP- и
SOCKS5-прокси, туннели **внутри процесса** (без устройства tun, без
NET_ADMIN, без root), несколько серверов одновременно с обходом отказов, и
оператор Kubernetes, который ставит и ведёт всё это по одному объекту.

```
 поды кластера ──HTTP CONNECT / SOCKS5──► копии watari ──туннели AmneziaWG──► VPN-серверы ──► интернет
                                             ▲  (каждое соединение — через любой исправный туннель,
                                             │   неудачное повторяется через другой)
 kubectl apply ── Egress ──► оператор ──► контроллер копий: число копий, выпуск версии, места на
                                          серверах (агент bannin), вердикт, /status, веб-интерфейс
```

- **Копии-прокси** — один статический бинарник на основе `scratch`; пробы
  исправности через каждый туннель, определение фактического выхода,
  запрет назначений в частных и служебных сетях, оповещения (необязательно).
- **Контроллер копий** — держит число копий (`fixed`) или копию на каждой
  ноде (`daemonset`), выпускает новую версию по одной копии с пробной копией
  и ручным подтверждением, заводит места копий на VPN-серверах через агента
  peers (ключ туннеля рождается в копии и её не покидает), сводит состояние
  всех копий в один вердикт.
- **Оператор** — `helm install` в свой namespace любого кластера, затем
  `kubectl apply` объекта `Egress` в любом namespace: всё остальное
  (ConfigMap, StatefulSet/DaemonSet, Service, PDB, NetworkPolicy,
  контроллер, ключи) он создаёт рядом с объектом и приводит к `spec`;
  удаление объекта убирает всё, включая места на серверах.

## Быстрый старт

Весь путь от нуля до работающего прокси. Что предполагается:

- **Kubernetes ≥ 1.30** (копии используют хук `preStop` `sleep`, он включён
  по умолчанию с 1.30) и Helm ≥ 3.8.
- **CNI, который исполняет NetworkPolicy.** Без него шаги работают так же,
  но прокси открыт всем подам кластера.
- **По одной ноде на копию.** Копии встают по одной на ноду и только на
  ноды без taint `NoSchedule`. Пример просит одну копию, так что хватит
  кластера kind, k3d или minikube из одной ноды.
- **Сеть.** Ноды достают VPN-сервер по UDP (порт AmneziaWG); поды
  контроллера копий достают агента на сервере по TCP (в примерах 7443).

1. **VPN-сервер с AmneziaWG и агентом bannin.** Поставьте и запустите
   агента на сервере, шаги 1–6 из
   [bannin/README.ru.md, «Быстрый старт»](bannin/README.ru.md#быстрый-старт-закреплённые-ключи-без-центра).
   Агент запускается без клиентов: кластер регистрируется ниже, на шаге 4.
   Шаг 4 там, `bannin egress`, печатает то, что кластеру нужно знать о
   сервере, в готовом для объекта шага 3 виде: адрес сервера AmneziaWG
   (`хост:порт`), его открытый ключ, адрес агента и отпечаток агента.

2. **Оператор** — в своём namespace (CRD ставится тем же чартом; `<версия>` —
   выпуск без «v», например `1.10.1`):

   ```sh
   helm install watari oci://ghcr.io/ifzenelse-team/charts/watari --version <версия> \
     -n watari-system --create-namespace
   ```

3. **Объект** — в том namespace, где должен жить выход: строки ниже, а за
   ними строки, которые печатает `bannin egress` на сервере (элемент
   сервера в `spec.servers`). Допишите эти строки как есть, не меняя
   отступ: они уже начинаются с четырёх пробелов, нужных файлу под
   `servers:` (пример ниже кажется сдвинутым сильнее только потому, что
   стоит внутри этого списка):

   ```sh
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
       count: 1                  # на ноде одна копия; в кластере с несколькими нодами увеличьте
     servers:
   EOF
   ssh root@vpn1.example.com bannin egress >> egress.yaml   # или: cat >> egress.yaml, вставить строки, Ctrl-D
   kubectl -n watari apply -f egress.yaml
   ```

   Файл получается такой:

   ```yaml
   apiVersion: watari.ifzenelse.space/v1alpha1
   kind: Egress
   metadata:
     name: watari
     namespace: watari
   spec:
     language: ru
     copies:
       count: 1                  # на ноде одна копия; в кластере с несколькими нодами увеличьте
     servers:
       - name: vpn1
         endpoint: "vpn1.example.com:33355"
         serverPublicKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
         agent:
           url: "https://vpn1.example.com:7443"
           pins: ["sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="]
   ```

   Тот же объект с комментариями — [examples/minimal.ru.yaml](examples/minimal.ru.yaml).
   Один объект — одна точка выхода; ещё несколько, в этом namespace или в
   других, — [Несколько точек выхода](#несколько-точек-выхода).

4. **Зарегистрировать кластер у агента.** Оператор создал пару ключей
   клиента для контроллера копий и имя для его мест на сервере (*кластер
   мест*). В статусе есть команда, которая регистрирует оба:

   ```sh
   kubectl -n watari get egress watari -o jsonpath='{.status.peers.registerCommand}{"\n"}'
   # (egress — короткое имя, для чтения годится; команды, которые меняют или
   #  удаляют, пишут полное egresses.watari.ifzenelse.space: вид Egress может
   #  быть и у другой группы API)
   # bannin client add -name watari-watari-3fa9c1 -key sha256:… -cluster watari-watari-3fa9c1 -max-slots 4 -source <address>
   #   (watari-watari-3fa9c1: <namespace>-<имя>-<id>; хвост обозначает ваш кластер Kubernetes, у вас он другой)
   ```

   Выполните её на VPN-сервере от root, заменив `<address>` адресом, с
   которого сервер видит ваш кластер (публичный адрес нод или их NAT;
   контроллер узнать его не может):

   ```sh
   bannin client add -name watari-watari-3fa9c1 -key sha256:… -cluster watari-watari-3fa9c1 -max-slots 4 -source 198.51.100.7/32
   ```

   `-max-slots` — предел мест клиента этого объекта на сервере, с запасом,
   чтобы не поднимать его при каждом наращивании: вдвое больше числа копий
   или число копий плюс подходящие ноды (при смене режима какое-то время
   существуют оба набора), не меньше 4, с округлением вверх до кратного 4
   (здесь 4 — одна копия). Когда объекту может понадобиться больше, чем
   предел у агента, он говорит об этом до того, как в предел упрутся
   (`status.peers.limitWarnings`), с командой `bannin client add -update …`;
   отказ в месте — `AgentSlotLimit` с той же командой
   ([operator.ru.md](docs/operator.ru.md#несколько-кластеров-kubernetes-на-одном-vpn-сервере)).

   Агент будет принимать этот адрес для этого ключа, общий
   `allowed_sources` может остаться пустым. До регистрации объект говорит,
   чего не хватает: причина `AwaitingRegistration` (`VERDICT unknown`, это
   не сбой: событие Normal, без тревоги), и эта команда — в
   `status.message` и в `kubectl describe egress`; `bannin rejected` на
   сервере покажет отклонённый адрес. Агент, который перестал пускать
   кластер, у которого там уже были места, — это сбой: `VERDICT critical`
   с причиной `NotRegisteredAtAgent` (агент не знает ключ) или
   `AgentSourceNotAdmitted` (агент закрывает соединения с адреса
   кластера).

   Вместо того чтобы нести отпечаток на сервер, администратор сервера
   может выпустить одноразовый токен регистрации (`bannin token create
   -cluster watari-watari-3fa9c1 -max-slots 4 -source 198.51.100.7/32`); токен кладут в Secret,
   на который объект ссылается в `spec.servers[].agent.joinTokenSecretRef`,
   и кластер регистрируется сам:
   [docs/operator.ru.md](docs/operator.ru.md#быстрый-старт).

5. **Дождаться вердикта.** Обычно заметно меньше минуты после шага 4: пока
   агент отказывает, контроллер обращается к нему каждые 10 с, поэтому копия
   получает место через несколько секунд после регистрации и поднимает туннель
   (тем временем причина — `TunnelsStarting`, `VERDICT unknown` — это не сбой,
   без тревоги, не дольше 3 минут):

   ```sh
   kubectl get egress -A
   # NAMESPACE   NAME     VERDICT   READY   VERSION   ROLLOUT   REASON       AGE
   # watari      watari   ok        1/1     v1.10.1   done      AllHealthy   2m
   ```

   Если вердикт остаётся `unknown` или `critical`, `kubectl -n watari
   describe egress watari` скажет, чего не хватает (условия и события).

6. **Пользоваться прокси** — из пода того же namespace:

   ```sh
   kubectl -n watari run curl --rm -it --restart=Never --image=curlimages/curl -- \
     curl -sS --connect-timeout 3 --retry 5 --retry-delay 1 --retry-all-errors \
       -x http://watari:8888 https://www.cloudflare.com/cdn-cgi/trace
   # … ip=<адрес VPN-сервера> …
   ```

   Повторы здесь нужны: в первые секунды нового пода контроллер
   NetworkPolicy кластера (например, k3s и k3d с kube-router) может ещё не
   знать его адрес, и его соединения получают отказ (`Could not connect to
   server`) или теряются (истекает время подключения). Следующая попытка
   проходит; `--retry-all-errors` повторяет оба случая, а один
   `--retry-connrefused` — нет.

   Прокси — `http://watari.watari.svc:8888` (HTTP CONNECT) и
   `socks5://watari.watari.svc:1080`. NetworkPolicy пускает поды своего
   namespace объекта; чтобы пустить другие namespace, перечислите их в
   `spec.proxy.networkPolicy.from` (они добавляются к своему namespace —
   закомментированный блок в примере).

7. **После любого обновления** чарта копии получают новую версию выпуском,
   который заменяет одну копию и затем **ждёт подтверждения**:

   ```sh
   kubectl -n watari annotate egresses.watari.ifzenelse.space watari watari.ifzenelse.space/promote=v<новая версия> --overwrite
   ```

   (готовая команда — в `status.rollout.hint`; с `spec.rollout.promote:
   auto` ожидания нет).

Веб-страница выхода только для чтения (вердикт, копии, туннели, выпуск
версии) — это один Secret и две строки `spec.ui`:
[Веб-интерфейс](docs/operator.ru.md#веб-интерфейс).

Чтобы убрать всё, удаляйте объекты раньше оператора: `kubectl delete egresses.watari.ifzenelse.space
--all -A --wait`, затем `helm uninstall watari -n watari-system`
([Удаление](docs/operator.ru.md#удаление)).

У чарта из исходников (`charts/watari`) адрес образа — заглушка
`registry.example.com/watari`, а опубликованный чарт указывает на образ
своего выпуска; поэтому при установке из дерева образ называют явно:

```sh
helm install watari charts/watari -n watari-system --create-namespace \
  --set image.repository=ghcr.io/ifzenelse-team/watari --set image.tag=v<версия>
```

Подробно — [docs/operator.ru.md](docs/operator.ru.md); чарт и его значения —
[charts/watari/README.md](charts/watari/README.md) (на английском).

## Несколько точек выхода

Один оператор ведёт сколько угодно объектов `Egress` — в одном namespace
или в разных. Каждый объект — отдельная точка выхода: свой контроллер и
копии, свой Service прокси `<объект>` (`http://<объект>.<namespace>.svc:8888`,
SOCKS5 на порту 1080), свой ключ клиента и своя регистрация у каждого
агента, свой веб-интерфейс. Два выхода в namespace `egress`, каждый через
свой VPN-сервер (строки `bannin egress` с этого сервера, как на шаге 3):

```sh
kubectl create namespace egress
for x in nl de; do
  printf 'apiVersion: watari.ifzenelse.space/v1alpha1\nkind: Egress\nmetadata:\n  name: %s\n  namespace: egress\nspec:\n  servers:\n' "$x" > "$x.yaml"
  ssh "root@vpn-$x.example.com" bannin egress >> "$x.yaml"
done
kubectl -n egress apply -f nl.yaml -f de.yaml
kubectl -n egress get egress nl -o jsonpath='{.status.peers.registerCommand}{"\n"}'   # выполнить на vpn-nl
kubectl -n egress get egress de -o jsonpath='{.status.peers.registerCommand}{"\n"}'   # выполнить на vpn-de
kubectl get egress -A
```

Приложение выбирает выход адресом: `http://nl.egress.svc:8888` или
`http://de.egress.svc:8888`. Каждый объект регистрируется отдельно: его
кластер мест — `<namespace>-<имя>-<id>` (`egress-nl-3fa9c1`,
`egress-de-3fa9c1`). Несколько объектов могут работать с одним VPN-сервером —
каждый занимает там свои места и считается отдельным клиентом со своим
пределом. У двух объектов на одном агенте не может быть общего кластера мест
(более новый не применяется: `PeersClusterConflict`). Поды одного объекта —
`-l app.kubernetes.io/instance=nl`, всех объектов —
`-l app.kubernetes.io/part-of=watari`. Подробнее —
[Несколько точек выхода](docs/operator.ru.md#несколько-точек-выхода).

## Документация

| Документ | Что |
|---|---|
| [docs/operator.ru.md](docs/operator.ru.md) | оператор: устройство, быстрый старт, раскладка и режимы наблюдения, справочник `Egress`, веб-интерфейс, чарт (обновление, удаление, GitOps, подписи), права и модель угроз, эксплуатация, обновления и расхождение версий, проектные решения, языки |
| [docs/reference.ru.md](docs/reference.ru.md) | копии и контроллер копий: конфигурация, управляемые подключения, выбор туннеля, `/status` и `/check`, оповещения, управление копиями, выпуск версии, веб-интерфейс; установка без оператора (файлами) |
| [docs/glossary.ru.md](docs/glossary.ru.md) | словарь терминов: одно слово на понятие в обоих языках |
| [charts/watari/](charts/watari/README.md) | чарт оператора: требования, установка, проверка подписей, установка без доступа в интернет, обновление, удаление, значения (на английском) |
| [examples/](examples/) | минимальный и полный объект `Egress` |
| [bannin/](bannin/README.ru.md) | агент для VPN-серверов (bannin, 番人 — «сторож»): заводит и убирает места копий на сервере AmneziaWG по запросу контроллера; установка, настройка, API |
| [SECURITY.md](SECURITY.md) | модель безопасности, сообщения об уязвимостях |
| [CONTRIBUTING.md](CONTRIBUTING.md) | сборка, тесты, сквозной прогон, генерация CRD |
| [CHANGELOG.md](CHANGELOG.md) | изменения по версиям |

## Состояние

API оператора — `v1alpha1`. Тексты для людей — на двух языках: английский
по умолчанию, русский — настройкой (`language: ru` в конфигурациях копии и
контроллера, `spec.language: ru` объекта или `lang: ru` чарта; запрос —
`?lang=` или `Accept-Language`); подробно — [docs/operator.ru.md](docs/operator.ru.md#языки).

Безопасность: см. [SECURITY.md](SECURITY.md) (на английском) — об
уязвимостях сообщают закрыто, через GitHub
([Report a vulnerability](https://github.com/ifZenElse-team/watari/security/advisories/new)),
а не в открытых issue.

## Лицензия

MIT, см. [LICENSE](LICENSE). Лицензии сторонних модулей —
`THIRD_PARTY_LICENSES/` (в образе — `/licenses`); копия `internal/netstack`
сохраняет свою лицензию MIT (рядом с ней).
