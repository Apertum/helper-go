<#
    Подъём локальной базы для Windows-машины (docker, docker-compose.yml) и ожидание готовности.

        .\deploy\db-up.ps1

    Данные остаются в ./postgres_data, повторный запуск ничего не пересоздаёт. Для Linux-машины с
    podman этот скрипт не используется — там bash-команды из docker-readme.md.
#>
[CmdletBinding()]
param(
    [int]$ReadyTimeoutSec = 90
)

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

. (Join-Path $PSScriptRoot 'db-common.ps1')

$values = Read-HelperEnv

foreach ($name in @('DB_USER', 'DB_PASSWORD', 'DB_NAME')) {
    if (-not $values[$name]) {
        throw "в .env не заполнена $name — compose поднимет контейнер с пустым именем роли или базы"
    }
}

$code = Invoke-HelperCompose -Arguments @('up', '-d')

if ($code -ne 0) {
    throw "compose завершился кодом $code — проверьте, что Docker Desktop запущен"
}

# Готовность смотрим тем же pg_isready, что и healthcheck контейнера: без ожидания следующий шаг
# (миграции, тесты) мог бы подключиться к кластеру, который ещё не принимает соединения.
# Значения из хеш-таблицы берутся через $() — в аргументах внешней команды PowerShell подставляет
# только простые переменные.
$deadline = (Get-Date).AddSeconds($ReadyTimeoutSec)
$ready = $false

while ((Get-Date) -lt $deadline) {
    & docker exec $HelperContainer pg_isready -U $($values['DB_USER']) -d $($values['DB_NAME']) *> $null

    if ($LASTEXITCODE -eq 0) {
        $ready = $true

        break
    }

    Start-Sleep -Seconds 2
}

& docker ps --filter ('name=' + $HelperContainer) --format '{{.Names}} {{.Status}}'

if (-not $ready) {
    throw "база не приняла подключения за $ReadyTimeoutSec с — смотрите вывод «docker logs $HelperContainer»"
}

Write-Host 'база готова; загрузите настройки в сессию: . .\deploy\use-env.ps1'
