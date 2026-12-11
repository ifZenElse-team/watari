# watari

English: [README.md](README.md)

watari (渡り) по-японски — «переправа»: выход кластера Kubernetes в интернет через VPN-серверы
[AmneziaWG](https://github.com/amnezia-vpn/amneziawg-go): HTTP- и
SOCKS5-прокси, туннели **внутри процесса** (без устройства tun, без
NET_ADMIN, без root), несколько серверов одновременно с обходом отказов, и
оператор Kubernetes, который ставит и ведёт всё это по одному объекту.

```
 поды кластера ──HTTP CONNECT / SOCKS5──► копии egress ──туннели AmneziaWG──► VPN-серверы ──► интернет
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

```sh
# оператор (следит за всеми namespace); <версия> — выпуск без «v», например 1.8.0
helm install watari oci://ghcr.io/ifzenelse-team/charts/watari --version <версия> -n watari-system --create-namespace
kubectl create namespace watari
kubectl -n watari apply -f examples/minimal.yaml     # свой сервер, ключ сервера и отпечаток агента
kubectl -n watari get egress watari -o jsonpath='{.status.peers.clientKeyFingerprint} {.status.peers.cluster}'   # → агенту bannin
# sha256:…  watari-3fa9c1                            # хвост второго значения обозначает ваш кластер: у вас он другой
kubectl get egress -A                                # VERDICT ok, READY 2/2
curl -x http://watari.watari.svc:8888 https://example.com/   # из пода namespace watari
```

Примеры (`examples/minimal.yaml`) лежат в репозитории
(`git clone https://github.com/ifZenElse-team/watari`). У чарта из исходников
(`charts/watari`) адрес образа — заглушка `registry.example.com/watari`, а
опубликованный чарт указывает на образ проекта; поэтому при установке из
дерева образ называют явно:

```sh
helm install watari charts/watari -n watari-system --create-namespace \
  --set image.repository=ghcr.io/ifzenelse-team/watari --set image.tag=v<версия>
```

Подробно — [docs/operator.ru.md](docs/operator.ru.md).

## Документация

| Документ | Что |
|---|---|
| [docs/operator.ru.md](docs/operator.ru.md) | оператор: устройство, быстрый старт, раскладка и режимы наблюдения, справочник `Egress`, чарт, права и модель угроз, эксплуатация, переезд оператора в свой namespace, миграция с файловой установки, проектные решения, языки |
| [docs/reference.ru.md](docs/reference.ru.md) | копии и контроллер копий: конфигурация, управляемые подключения, выбор туннеля, `/status` и `/check`, оповещения, управление копиями, выпуск версии, веб-интерфейс; установка без оператора (файлами) |
| [docs/glossary.ru.md](docs/glossary.ru.md) | словарь терминов: одно слово на понятие в обоих языках |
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

## Лицензия

MIT, см. [LICENSE](LICENSE). Лицензии сторонних модулей —
`THIRD_PARTY_LICENSES/` (в образе — `/licenses`); копия `internal/netstack`
сохраняет свою лицензию MIT (рядом с ней).
