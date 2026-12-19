<#
    Загрузка настроек базы из .env в переменные текущей сессии PowerShell — аналог
    «set -a && source .env» из bash-разделов README.

    Запускать точечно, чтобы переменные появились в самой сессии:
        . .\deploy\use-env.ps1

    Имена уже заданных переменных не перезаписываются: приоритет у того, что разработчик выставил
    вручную (то же правило, что у сервиса: переменная окружения важнее значения из файла).
    Значения в вывод не попадают — строка подключения содержит пароль, печатаются только имена.
#>
[CmdletBinding()]
param(
    [string]$EnvFile = '',
    # Имена, которые имеют смысл для подъёма базы и для прогонов тестов.
    [string[]]$Names = @(
        'DB_USER',
        'DB_PASSWORD',
        'DB_NAME',
        'DATABASE_DSN',
        'TEST_DATABASE_DSN',
        'TEST_DATABASE_SCHEMA'
    )
)

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

. (Join-Path $PSScriptRoot 'db-common.ps1')

$path = $EnvFile

if (-not $path) {
    $path = Join-Path (Get-HelperRepoRoot) '.env'
}

$values = Read-HelperEnv -Path $path

$loaded = @()
$kept = @()
$empty = @()

foreach ($name in $Names) {
    if (Test-Path -LiteralPath ('Env:' + $name)) {
        $kept += $name

        continue
    }

    if ($values[$name]) {
        Set-Item -Path ('Env:' + $name) -Value $values[$name]

        $loaded += $name
    }
    else {
        $empty += $name
    }
}

Write-Host "файл настроек: $path"

if ($loaded.Count -gt 0) {
    Write-Host ('загружены переменные: ' + ($loaded -join ', '))
}

if ($kept.Count -gt 0) {
    Write-Host ('уже заданы в сессии — оставлены как есть: ' + ($kept -join ', '))
}

if ($empty.Count -gt 0) {
    Write-Host ('пустые в файле: ' + ($empty -join ', '))
}

$dsn = Get-HelperVariable -Name $HelperEnvDsn

if ($dsn -and -not (Test-HelperUrlDsn -Dsn $dsn)) {
    Write-Warning "$($HelperEnvDsn) не в URL-форме postgres://… — интеграционные проверки отвергнут её до обращения к базе"
}

if (-not $dsn) {
    Write-Warning "$($HelperEnvDsn) не задана: интеграционные проверки пропустятся, go test сообщит SKIP, а не pass"
}
