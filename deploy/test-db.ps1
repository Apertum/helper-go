<#
    Прогон тестов с базой из .env — тот же набор, что bash-блок README, одной командой на Windows.

        .\deploy\test-db.ps1                                   # все пакеты, у каждого своя схема
        .\deploy\test-db.ps1 -Schema helper_shared_test         # предоставленная схема (один прогон за разом)
        .\deploy\test-db.ps1 -Race                              # -race и CGO_ENABLED=1 (нужен gcc)
        .\deploy\test-db.ps1 -Packages ./internal/repository/   # часть пакетов

    Явно переданный -Schema важнее TEST_DATABASE_SCHEMA из .env: вызов называет схему этого прогона.
    Без -Schema действует то, что уже задано в сессии, — скрипт только сообщает выбранный режим, а не
    меняет его молча. Код возврата — код go test: 0 штатный исход, иначе прогоны красные.
#>
[CmdletBinding()]
param(
    [string]$Schema = '',
    [string[]]$Packages = @('./...'),
    [switch]$Race
)

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

. (Join-Path $PSScriptRoot 'db-common.ps1')
. (Join-Path $PSScriptRoot 'use-env.ps1')

if ($Schema) {
    Assert-HelperSchemaName -Name $Schema

    Set-Item -Path ('Env:' + $HelperEnvSchema) -Value $Schema
}

$dsn = Get-HelperVariable -Name $HelperEnvDsn
$schemaMode = Get-HelperVariable -Name $HelperEnvSchema

if (-not $dsn) {
    throw "$($HelperEnvDsn) не задана: без базы интеграционные проверки пропустятся, и прогон ничего не подтвердит"
}

if (-not (Test-HelperUrlDsn -Dsn $dsn)) {
    throw "$($HelperEnvDsn) не в URL-форме postgres://…: internal/testdb подставляет в неё search_path и отвергает keyword/value-форму"
}

if ($schemaMode) {
    Write-Host "режим схемы: предоставленная $schemaMode (advisory-блокировка, один прогон за разом)"
}
else {
    Write-Host 'режим схемы: собственная — каждый пакет создаёт свою helper_* и удаляет её в уборке'
}

$goArgs = @('test')

if ($Race) {
    if (-not (Get-Command gcc -ErrorAction SilentlyContinue)) {
        throw "-race требует gcc (пакет mingw64 в PATH): без него гоняйте без -race, а проверки конкурентности переносите на Linux-машину"
    }

    Set-Item -Path 'Env:CGO_ENABLED' -Value '1'

    $goArgs += '-race'
}

$goArgs += '-count=1'
$goArgs += $Packages

Write-Host ('выполняется: go ' + ($goArgs -join ' '))

$output = @(& go @goArgs 2>&1 | ForEach-Object { [string]$_ })
$code = $LASTEXITCODE

foreach ($line in $output) {
    Write-Host $line
}

$passed = @($output | Where-Object { $_ -like '*--- PASS*' }).Count
$skipped = @($output | Where-Object { $_ -like '*--- SKIP*' }).Count
$failed = @($output | Where-Object { $_ -like '*--- FAIL*' }).Count

Write-Host ''
Write-Host "итог: код $code, строк PASS $passed, SKIP $skipped, FAIL $failed"

if ($skipped -gt 0) {
    Write-Warning "пропущено $skipped проверок: зелёный прогон с пропусками работу с базой не подтверждает"
}

exit $code
