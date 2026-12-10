<#
    Остановка локальной базы (docker, docker-compose.yml).

        .\deploy\db-down.ps1

    Данные остаются в ./postgres_data (в docker-варианте это монтирование каталога, а не именованный
    том), поэтому остановка их не трогает. Полный сброс базы = этот скрипт + ручное удаление
    каталога ./postgres_data: «docker compose down -v» здесь ничего не удаляет, и полагаться на него
    как на «очистить данные» нельзя.
#>
[CmdletBinding()]
param()

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

. (Join-Path $PSScriptRoot 'db-common.ps1')

$code = Invoke-HelperCompose -Arguments @('down')

if ($code -ne 0) {
    throw "compose завершился кодом $code"
}

Write-Host 'контейнеры остановлены и удалены; данные остались в ./postgres_data'
