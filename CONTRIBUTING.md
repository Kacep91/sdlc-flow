# Разработка SDLC Flow

Собирайте CLI из корня проекта. [main.go](main.go) передает аргументы в [flow.Run](internal/flow/cli.go) и возвращает код выхода команды. Go-тесты лежат рядом с кодом своих пакетов. Сквозные тесты на Python запускают собранный CLI.

## Где искать код

| Что меняете | С чего начать |
|---|---|
| Команды и вывод в терминале | [Разбор аргументов](internal/flow/cli.go), [запуск из папки](internal/flow/start.go), [ход работы](internal/flow/terminal.go) |
| Профили | [Встроенный профиль](configs/defaults.json), [загрузка](internal/flow/profile.go), [проверка полей](internal/flow/config.go) |
| Выбор файлов | [Поиск](internal/flow/discovery.go), [сравнение путей](internal/projectpath/path.go), [рабочая папка](internal/flow/worktree.go), [папка без Git](internal/flow/plain_folder.go), [снимок Git](internal/flow/snapshot.go) |
| Порядок этапов | [Оркестратор](internal/flow/workflow.go), [уровни S, M, L и доработки](internal/flow/review.go), [журнал запуска](internal/flow/journal.go) |
| Инструкции моделей | [Поиск файлов](internal/prompts/discovery.go), [основные роли](internal/prompts/roles.go) и [режим документации](internal/prompts/docs.go) |
| Вызовы моделей | [Запросы и ответы](internal/flow/roles.go), [выбор маршрута](internal/flow/routing.go), [Claude Code](internal/flow/claude.go) |
| Документацию по коду | [Волны](internal/flow/docs_pipeline.go), [ссылки](internal/markdown/links.go), [оглавления](internal/markdown/navigation.go), [проверка страниц](internal/flow/docs_check.go) |
| Продолжение после ответа в CI | [Команды CI](internal/flow/ci.go), [уведомления](internal/flow/ci_channels.go), [отложенный вопрос](internal/flow/deferred.go), [сохраненные ответы](internal/flow/checkpoint.go) |
| Проверки и применение патча | [Пробный запуск](internal/flow/preflight.go), [песочница](internal/flow/process.go), [запись в проект](internal/flow/apply.go) |
| Плагин BB | [Сборка и установка](integrations/bb/README.md), [запуск CLI](integrations/bb/server.ts), [интерфейс](integrations/bb/app.tsx) |

## Как проверить изменения

### macOS

Для полной проверки нужны Go 1.27.1 или новее с включенным cgo и компилятор C.
Тесты используют `/usr/bin/git`, `/usr/bin/diff` и `/usr/bin/patch`, а также ищут `node` в `PATH`. Запускайте команды из корня проекта.

```sh
go vet ./...
go test -race -count=1 ./...
```

Для быстрой проверки одной части, например [плана документации](internal/flow/docs_pipeline_test.go), укажите пакет и имя теста.

```sh
go test ./internal/flow -run '^TestDocsSchedule$'
```

#### Сквозные тесты и демо

Тесты в `tests/` создают временные проекты и подменяют `pi` и `claude` заглушками. Доступ к моделям не нужен.

Для сквозных тестов нужны Python 3.9 или новее, `/usr/bin/sandbox-exec` и Node.js с поддержкой `--test-isolation=none`.
При запуске проверок в песочнице CLI ищет `python3` и `node` сначала в `/opt/homebrew/bin`, затем в `/usr/local/bin`, `/usr/bin` и `/bin`.

Соберите CLI и передайте путь к нему через `FLOW_BIN`. Без этой переменной `unittest` пропустит сквозные тесты.

```sh
go build -o ./sdlc . && FLOW_BIN="$PWD/sdlc" python3 -B -m unittest discover -v
```

Можно отдельно проверить [уровни ревью и две волны исправлений](tests/test_flow_tiers.py), [запуск в обычной папке](tests/test_flow_start.py) и [волны документации](tests/test_flow_doc_waves.py). [Демо](examples/demo.py) использует [те же заглушки](tests/test_flow_autonomy.py).

```sh
FLOW_BIN="$PWD/sdlc" python3 -B -m unittest -v tests.test_flow_tiers tests.test_flow_start tests.test_flow_doc_waves
python3 -B examples/demo.py ./sdlc
python3 -B examples/demo.py ./sdlc --docs
```

### Linux amd64

Из корня исходников соберите бинарник с Go 1.27.1 или новее. Команда подходит и для кросс-сборки, но проверка запуска требует Linux amd64:

```sh
GOTOOLCHAIN=local GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -mod=readonly -o ./sdlc-linux .
```

На Linux amd64 с Git и Python 3 запустите проверки с заглушкой Pi:

```sh
FLOW_BIN="$PWD/sdlc-linux" python3 -B -m unittest -v tests.test_oss_ci tests.test_oss_linux
```

Этот набор проверяет [патч из `HEAD` и границы режима Linux](docs/guide.md#первый-запуск-на-linux-amd64). Он не заменяет проверки macOS, где есть песочница внешних команд, режим документации и запись в проект. Локальный прогон CLI также не заменяет запуск шаблонов в GitHub Actions или GitLab CI.
