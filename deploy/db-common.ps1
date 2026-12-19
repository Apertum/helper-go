# Служебные функции скриптов deploy/ — файл рассчитан на точечную загрузку другими скриптами
# (dot-source), а не на запуск руками.
#
# Зачем он один на все скрипты: разбор .env и правило имени тестовой схемы должны совпадать со
# скриптами прогонов и с internal/testdb. Значения паролей наружу не печатаются ни в одном режиме —
# сообщения содержат только имена переменных.

# Имя compose-файла и контейнера взяты из docker-compose.yml: этот каталог обслуживает машину с
# docker, а podman-вариант (docker-compose.podman.yml) живёт bash-командами из docker-readme.md.
$HelperComposeFile = 'docker-compose.yml'
$HelperContainer   = 'local_postgres'

# Имена переменных прогона совпадают с экспортом internal/testdb (testdb.EnvDSN, testdb.EnvSchema):
# расхождение имён означало бы «прогон зелёный, база не тронута».
$HelperEnvDsn    = 'TEST_DATABASE_DSN'
$HelperEnvSchema = 'TEST_DATABASE_SCHEMA'

# Корень модуля вычисляется один раз при загрузке файла: $PSScriptRoot внутри функции зависит от того,
# какой скрипт запускается, и из точечно загруженного файла вёл бы в каталог вызывающего скрипта.
$HelperRoot = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path

function Get-HelperRepoRoot {
    return $HelperRoot
}

# Get-HelperVariable читает переменную окружения и возвращает пустую строку, когда она не задана:
# при Set-StrictMode отсутствие переменной — особый случай, а здесь это штатное состояние
# («переменная не задана → интеграционные проверки пропустятся»).
function Get-HelperVariable {
    param(
        [Parameter(Mandatory = $true)][string]$Name
    )

    $path = 'Env:' + $Name

    if (-not (Test-Path -LiteralPath $path)) {
        return ''
    }

    return [string](Get-Item -LiteralPath $path).Value
}

# Read-HelperEnv разбирает .env: пустые строки и комментарии пропускает, кавычки вокруг значений
# снимает, префикс export допускает. Пустое значение само по себе не ошибка — какое поле обязательно,
# решает вызывающий скрипт.
function Read-HelperEnv {
    param(
        [string]$Path = (Join-Path (Get-HelperRepoRoot) '.env')
    )

    if (-not (Test-Path -LiteralPath $Path)) {
        throw ".env не найден ($Path) — выполните «copy .env.example .env» и заполните DB_USER, DB_PASSWORD, DB_NAME"
    }

    $values = @{}

    foreach ($line in @(Get-Content -LiteralPath $Path)) {
        $text = $line.Trim()

        if ($text.Length -eq 0 -or $text.StartsWith('#')) {
            continue
        }

        # Делим по первому «=»: пароль тоже может содержать этот символ.
        $split = $text.IndexOf('=')

        if ($split -lt 1) {
            continue
        }

        $name = $text.Substring(0, $split).Trim()
        $name = $name -replace '^export\s+', ''
        $value = $text.Substring($split + 1).Trim()

        # Кавычки снимаются только парой — одиночная кавычка внутри пароля остаётся на месте.
        if ($value.Length -ge 2) {
            $quoted = ($value.StartsWith('"') -and $value.EndsWith('"')) -or
                      ($value.StartsWith("'") -and $value.EndsWith("'"))

            if ($quoted) {
                $value = $value.Substring(1, $value.Length - 2)
            }
        }

        if ($name.Length -gt 0) {
            $values[$name] = $value
        }
    }

    return $values
}

# Assert-HelperSchemaName повторяет правило internal/testdb (schemaNamePattern): имя обязано
# начинаться с helper_ и содержать строчные буквы, цифры и подчёркивания. Регистр значим, поэтому
# сравнение чувствительное к нему (-cmatch): «helper_Bad» отвергают и проверка, и прогон.
function Assert-HelperSchemaName {
    param(
        [Parameter(Mandatory = $true)][string]$Name
    )

    if ($Name -cnotmatch '^helper_[a-z0-9_]*$') {
        throw "имя схемы «$Name» запрещено: разрешены только схемы с префиксом `"helper_`" из строчных букв, цифр и подчёркиваний; схема public тестам недоступна"
    }
}

# Test-HelperUrlDsn различает форму строки подключения: интеграционные проверки принимают только
# URL-форму (internal/testdb.WithSearchPath подставляет в неё search_path), keyword/value-форма
# отвергается до обращения к базе.
function Test-HelperUrlDsn {
    param(
        [string]$Dsn
    )

    return $Dsn -like '*://*'
}

# Get-HelperComposeCommand выбирает способ вызвать compose: подкоманда v2 («docker compose») или
# отдельный исполняемый файл v1 («docker-compose»). Возвращает команду и её постоянные аргументы.
function Get-HelperComposeCommand {
    param(
        [string]$File = $HelperComposeFile
    )

    if (Get-Command docker -ErrorAction SilentlyContinue) {
        & docker compose version *> $null

        if ($LASTEXITCODE -eq 0) {
            return @{ Command = 'docker'; Args = @('compose', '-f', $File) }
        }
    }

    if (Get-Command docker-compose -ErrorAction SilentlyContinue) {
        return @{ Command = 'docker-compose'; Args = @('-f', $File) }
    }

    throw 'ни «docker compose», ни «docker-compose» недоступен — установите Docker Desktop или поднимайте базу на Linux-машине'
}

# Invoke-HelperCompose выполняет команду compose из корня модуля: compose-имя проекта берётся из
# каталога, поэтому запуск из deploy/ дал бы проект с другим именем и другой том данных.
function Invoke-HelperCompose {
    param(
        [Parameter(Mandatory = $true)][string[]]$Arguments,
        [string]$File = $HelperComposeFile
    )

    $compose = Get-HelperComposeCommand -File $File
    $command = $compose.Command
    # Имена переменных в PowerShell не различают регистр: локальная $arguments была бы тем же
    # параметром $Arguments, поэтому полное имя сборки аргументов другое.
    $invocation = $compose.Args + $Arguments

    Push-Location -LiteralPath (Get-HelperRepoRoot)

    try {
        & $command $invocation

        return $LASTEXITCODE
    }
    finally {
        Pop-Location
    }
}

# Invoke-HelperPsql выполняет запрос клиентом из того же контейнера: psql на хосте не требуется,
# а пароль не попадает в командную строку — внутри контейнера соединение идёт по локальному сокету.
function Invoke-HelperPsql {
    param(
        [Parameter(Mandatory = $true)][string]$Sql,
        [hashtable]$Values
    )

    if (-not $Values) {
        $Values = Read-HelperEnv
    }

    $user = $Values['DB_USER']
    $database = $Values['DB_NAME']

    if (-not $user -or -not $database) {
        throw 'в .env не заполнены DB_USER и DB_NAME — подготовить схему нечем'
    }

    & docker exec $HelperContainer psql -v ON_ERROR_STOP=1 -tA -U $user -d $database -c $Sql

    return $LASTEXITCODE
}
