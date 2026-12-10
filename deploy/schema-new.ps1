<#
    Создание предоставленной схемы для интеграционных проверок.

        .\deploy\schema-new.ps1 -Name helper_shared_test

    Имя обязано начинаться с helper_ — то же правило, что проверяет internal/testdb до первого
    обращения к базе, поэтому отказ здесь и отказ прогона совпадают. Схема переживает прогоны:
    проверки в этом режиме не выполняют ни CREATE SCHEMA, ни DROP SCHEMA.
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [string]$Name
)

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

. (Join-Path $PSScriptRoot 'db-common.ps1')

Assert-HelperSchemaName -Name $Name

# Имя схемы идёт в DDL без кавычек: проверка формата выше оставляет только строчные буквы, цифры и
# подчёркивания, а идентификатор схемы плейсхолдером не передать.
$code = Invoke-HelperPsql -Sql ('CREATE SCHEMA IF NOT EXISTS ' + $Name)

if ($code -ne 0) {
    throw "схема $Name не создана (код $code) — проверьте, что база поднята: .\deploy\db-up.ps1"
}

Write-Host "схема $Name готова"
Write-Host "прогон в ней: .\deploy\test-db.ps1 -Schema $Name"
