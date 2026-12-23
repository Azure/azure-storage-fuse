# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

param(
    [Parameter(Mandatory)][string]$OutputDirectory,
    [Parameter(Mandatory)][string]$Version,
    [Parameter(Mandatory)][AllowEmptyString()][string]$ServiceTreeId,
    [Parameter(Mandatory)][AllowEmptyString()][string]$Region
)

$ErrorActionPreference = 'Stop'
$source = Join-Path $PSScriptRoot 'ServiceGroupRoot'
$model = Get-Content (Join-Path $source 'ServiceModel.json') -Raw | ConvertFrom-Json
$spec = Get-Content (Join-Path $source 'ServiceGroupSpecification.json') -Raw | ConvertFrom-Json
$subscription = Get-Content (Join-Path $source 'Parameters/SubscriptionProvisioning.RolloutParameters.json') -Raw | ConvertFrom-Json
$settings = (Get-Content (Join-Path $source 'Parameters/BlobFuseTelemetry.Parameters.json') -Raw | ConvertFrom-Json).parameters
$group = $model.serviceResourceGroupDefinitions[0]

$required = @{
    'serviceIdentifier' = $model.serviceMetadata.serviceIdentifier
    'tenantId' = $model.serviceMetadata.tenantId
    'serviceGroup' = $model.serviceMetadata.serviceGroup
    'ownerGroupContactEmail' = $spec.ownerGroupContactEmail
    'subscriptionKey' = $group.subscriptionKey
    'azureResourceGroupName' = $group.azureResourceGroupName
    'backfilledSubscriptionId' = $subscription.subscriptions[0].backfilledSubscriptionId
    'pipeline serviceTreeId' = $ServiceTreeId
    'pipeline region' = $Region
}
foreach ($setting in $settings.PSObject.Properties) {
    if ($setting.Name -in 'alertActionGroupIds', 'alertEmail') {
        continue
    }
    $required[$setting.Name] = $setting.Value.value
}
$missing = @($required.Keys | Where-Object { [string]::IsNullOrWhiteSpace([string]$required[$_]) } | Sort-Object)
if ($missing.Count -gt 0) {
    throw "Fill in required production telemetry settings: $($missing -join ', ')."
}
foreach ($field in 'serviceIdentifier', 'tenantId', 'backfilledSubscriptionId') {
    if ($required[$field] -notmatch '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' -or [guid]$required[$field] -eq [guid]::Empty) {
        throw "Set $field to an approved, nonempty GUID."
    }
}
if ($ServiceTreeId -ne $model.serviceMetadata.serviceIdentifier -or $spec.name -ne $model.serviceMetadata.serviceGroup) {
    throw 'The pipeline, service model, and service group specification must agree on service ownership.'
}
if ($spec.servicePresence.Count -ne 1 -or $spec.servicePresence[0] -ne $Region -or $settings.location.value -ne $Region) {
    throw 'The pipeline region, service presence, and ARM location must match.'
}
$quota = 0d
if ($settings.dailyQuotaGb.value -isnot [string] -or
    $settings.dailyQuotaGb.value -notmatch '^[0-9]+(\.[0-9]+)?$' -or
    ![decimal]::TryParse($settings.dailyQuotaGb.value, [Globalization.NumberStyles]::AllowDecimalPoint, [cultureinfo]::InvariantCulture, [ref]$quota) -or
    $quota -lt 0.023d) {
    throw 'Set dailyQuotaGb to a decimal string of at least 0.023 GB.'
}
if ($settings.retentionInDays.value -isnot [ValueType] -or
    "$($settings.retentionInDays.value)" -notmatch '^\d+$' -or $settings.retentionInDays.value -notin (30..730)) {
    throw 'Set retentionInDays to an integer between 30 and 730.'
}
foreach ($field in 'enableDirectIngestion', 'enablePublicQuery', 'lockResources') {
    if ($settings.$field.value -isnot [bool]) {
        throw "Set $field explicitly to true or false."
    }
}
if ($settings.alertActionGroupIds.value -isnot [array]) {
    throw 'Set alertActionGroupIds to an array of approved Azure Monitor action group resource IDs, or [].'
}
foreach ($id in $settings.alertActionGroupIds.value) {
    if ($id -notmatch '^/subscriptions/[^/]+/resourceGroups/[^/]+/providers/Microsoft\.Insights/actionGroups/[^/]+$') {
        throw 'Each alertActionGroupIds entry must be an Azure Monitor action group resource ID.'
    }
}
$email = $settings.alertEmail.value
if ($email -isnot [string] -or ($email -ne '' -and $email -notmatch '^[^@\s]+@[^@\s]+\.[^@\s]+$')) {
    throw 'Set alertEmail to an email address or an empty string.'
}
$budget = $settings.monthlyBudget.value
if (($budget -isnot [int] -and $budget -isnot [long]) -or $budget -lt 0 -or
    ($budget -gt 0 -and !$email -and $settings.alertActionGroupIds.value.Count -eq 0)) {
    throw 'Set monthlyBudget to 0, or use a positive whole amount with an email or action group.'
}

$serviceRoot = Join-Path $OutputDirectory 'ServiceGroupRoot'
if (Test-Path $serviceRoot) {
    throw 'Choose an output directory without an existing ServiceGroupRoot.'
}
New-Item -ItemType Directory -Force $OutputDirectory | Out-Null
Copy-Item -Recurse $source $serviceRoot
$templates = Join-Path $serviceRoot 'Templates'
New-Item -ItemType Directory $templates | Out-Null
$bicep = Join-Path $PSScriptRoot '../../infra/telemetry/main.bicep'
az bicep build --file $bicep --outfile (Join-Path $templates 'BlobFuseTelemetry.Template.json')
if ($LASTEXITCODE -ne 0) {
    throw 'BlobFuse telemetry Bicep compilation failed.'
}
[IO.File]::WriteAllText((Join-Path $serviceRoot 'version.txt'), $Version, [Text.Encoding]::ASCII)
