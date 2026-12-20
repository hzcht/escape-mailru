# Участие в разработке

## Коммиты

Сообщения соответствуют [Conventional Commits 1.0.0](https://www.conventionalcommits.org/ru/v1.0.0/):

```text
<type>(<scope>)!: <description>

[body]

[footer]
```

- **type**: `feat`, `fix`, `docs`, `style`, `refactor`, `perf`, `test`, `build`, `ci`, `chore`, `revert`.
- **scope** (необязательно): `cmd`, `exporter`, `journal`, `mailapi`, `capture`, `cdp`, `session`, `layout`, `config`, `tui`, `mbox`, `fsutil`, `util`, `scripts`, `docs`, `ci`.
- **description**: на английском, повелительное наклонение, без точки в конце. Заголовок до 72 символов (лимит валидатора — 100).
- `!` перед двоеточием или footer `BREAKING CHANGE:` — несовместимое изменение.
- Тело отделяется пустой строкой и объясняет причину изменения, а не пересказывает дифф.

Примеры:

```text
feat(exporter): reuse expanded threads between runs
fix(journal): repair a torn last JSONL line on open
refactor(session): pass the current time into Validate
docs(scripts): document the IMAP migration journal format
feat(api)!: require the web-session token

BREAKING CHANGE: sessions with only access_token must be refreshed.
```

Проверка:

```powershell
python scripts/check_commit_msg.py --range origin/main..HEAD
git config core.hooksPath .githooks     # локальный хук commit-msg, один раз на клон
```

На Linux/macOS хук должен быть исполняемым: `chmod +x .githooks/commit-msg`. Хук принимает `fixup!`/`squash!`/`amend!`; перед merge они должны быть переписаны. CI проверяет сообщения коммитов в PR и push в `main`, обходить проверку через `--no-verify` бессмысленно.

## Гигиена

- Один коммит — одно логическое изменение; рефакторинг не смешивается с новым поведением.
- Перед коммитом: `git status`, `git diff --stat`; стейдж только относящиеся к задаче файлы.
- Не коммитить: `session/`, `mexporter.json`, `scripts/config.json`, `*.log`, `mail-export/`, `dist/`, `cover*`, журналы миграции.
- Сообщения и код на английском; пользовательская документация на русском.
- Пользовательские изменения дублируются в `CHANGELOG.md`.

## Ветки, PR и релизы

- Рабочая ветка `main`; изменения вливаются через PR с squash-merge. Заголовок PR — в формате Conventional Commits, он становится сообщением коммита.
- Опубликованная история до внедрения стандарта (`12e9c2d` и раньше) не переписывается.
- Релизные теги — аннотированные, семантического версионирования на конкретном коммите: `git tag -a v2.0.0 -m "v2.0.0"`. Тег после публикации не переносится.
- Перед тегом: обновить `CHANGELOG.md`, прогнать проверки, собрать архивы `scripts/package-release.ps1 -Version vX.Y.Z`. Push тега `v*` запускает `.github/workflows/release.yml`.

## Проверки

```powershell
cd go
gofumpt -l .
go vet ./...
go test ./... -count=1
golangci-lint run
govulncheck ./...
gosec ./...
cd ..
python -m unittest discover -s scripts -p "test_*.py"
```

Те же проверки выполняет `.github/workflows/ci.yml`; версии инструментов закреплены там.
