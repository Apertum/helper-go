<#
    Удаление предоставленной схемы вместе с её содержимым.

        .\deploy\schema-drop.ps1 -Name helper_shared_test
        .\deploy\schema-drop.ps1 -Name helper_shared_test -WhatIf   # показать, что будет удалено

    Операция необратима, поэтому подтверждение запрашивается до выполнения. Схема вне префикса helper_
    отвергается: иначе одна опечатка в имени снесла бы рабочую схему.
#>
[CmdletBinding(SupportsShouldProcess = $true, ConfirmImpact = 'High')]
param(
    [Parameter(Mandatory = $true)]
    [string]$Name
)

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

. (Join-Path $PSScriptRoot 'db-common.ps1')

Assert-HelperSchemaName -Name $Name

if (-not $PSCmdlet.ShouldProcess("схема $Name со всем содержимым", 'DROP SCHEMA CASCADE')) {
    return
}

# Имя схемы проверено Assert-HelperSchemaName: в DDL попадают только строчные буквы, цифры и
# подчёркивания, а идентификатор схемы плейсхолдером не передать.
$code = Invoke-HelperPsql -Sql ('DROP SCHEMA IF EXISTS ' + $Name + ' CASCADE')

if ($code -ne 0) {
    throw "схема $Name не удалена (код $code) — проверьте, что база поднята и схема не занята прогоном"
}

Write-Host "схема $Name удалена"
