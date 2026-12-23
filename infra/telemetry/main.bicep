// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

param location string
param workspaceName string
param appInsightsName string
@minValue(30)
@maxValue(730)
param retentionInDays int
param dailyQuotaGb string
param enableDirectIngestion bool = false
param enablePublicQuery bool = false
param lockResources bool = false
param alertActionGroupIds array = []
param alertEmail string = ''
@minValue(0)
param monthlyBudget int = 0

var ingestionAccess = enableDirectIngestion ? 'Enabled' : 'Disabled'
var queryAccess = enablePublicQuery ? 'Enabled' : 'Disabled'

resource workspace 'Microsoft.OperationalInsights/workspaces@2023-09-01' = {
  name: workspaceName
  location: location
  properties: {
    sku: {
      name: 'PerGB2018'
    }
    retentionInDays: retentionInDays
    workspaceCapping: {
      dailyQuotaGb: json(dailyQuotaGb)
    }
    publicNetworkAccessForIngestion: ingestionAccess
    publicNetworkAccessForQuery: queryAccess
  }
}

resource appInsights 'Microsoft.Insights/components@2020-02-02' = {
  name: appInsightsName
  location: location
  kind: 'web'
  properties: {
    Application_Type: 'web'
    WorkspaceResourceId: workspace.id
    IngestionMode: 'LogAnalytics'
    DisableLocalAuth: !enableDirectIngestion
    publicNetworkAccessForIngestion: ingestionAccess
    publicNetworkAccessForQuery: queryAccess
  }
}

resource appInsightsDailyCap 'Microsoft.Insights/components/pricingPlans@2017-10-01' = {
  parent: appInsights
  name: 'current'
  properties: {
    planType: 'Basic'
    cap: json(dailyQuotaGb)
    stopSendNotificationWhenHitCap: false
  }
}

module alerts './alerts.bicep' = if (!empty(alertEmail) || !empty(alertActionGroupIds)) {
  name: '${workspaceName}-alerts'
  params: {
    location: location
    workspaceName: workspace.name
    actionGroupIds: alertActionGroupIds
    alertEmail: alertEmail
    monthlyBudget: monthlyBudget
  }
}

resource workspaceLock 'Microsoft.Authorization/locks@2020-05-01' = if (lockResources) {
  name: 'do-not-delete'
  scope: workspace
  properties: {
    level: 'CanNotDelete'
  }
}

resource appInsightsLock 'Microsoft.Authorization/locks@2020-05-01' = if (lockResources) {
  name: 'do-not-delete'
  scope: appInsights
  dependsOn: [appInsightsDailyCap]
  properties: {
    level: 'CanNotDelete'
  }
}
