// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

param location string
param workspaceName string
param actionGroupIds array
param alertEmail string = ''
@minValue(0)
param monthlyBudget int = 0
param budgetStartDate string = '2027-01-01T00:00:00Z'

resource workspace 'Microsoft.OperationalInsights/workspaces@2023-09-01' existing = {
  name: workspaceName
}

resource emailActionGroup 'Microsoft.Insights/actionGroups@2023-01-01' = if (!empty(alertEmail)) {
  name: '${workspaceName}-alert-email'
  location: 'global'
  properties: {
    groupShortName: 'blobfusetel'
    enabled: true
    emailReceivers: [
      {
        name: 'BlobFuseDev'
        emailAddress: alertEmail
        useCommonAlertSchema: true
      }
    ]
  }
}

var notificationGroups = empty(alertEmail) ? actionGroupIds : concat(actionGroupIds, [emailActionGroup.id])

resource capAlert 'Microsoft.Insights/scheduledQueryRules@2023-12-01' = if (!empty(notificationGroups)) {
  name: '${workspaceName}-daily-cap-reached'
  location: location
  kind: 'LogAlert'
  properties: {
    displayName: '${workspaceName}: workspace daily cap reached'
    description: 'The workspace daily cap stopped ingestion.'
    enabled: true
    severity: 2
    scopes: [workspace.id]
    evaluationFrequency: 'PT5M'
    windowSize: 'PT5M'
    criteria: {
      allOf: [
        {
          query: '_LogOperation | where Category =~ "Ingestion" | where Detail contains "OverQuota"'
          timeAggregation: 'Count'
          operator: 'GreaterThan'
          threshold: 0
          failingPeriods: {
            numberOfEvaluationPeriods: 1
            minFailingPeriodsToAlert: 1
          }
        }
      ]
    }
    autoMitigate: false
    actions: {
      actionGroups: notificationGroups
    }
  }
}

var budgetThresholds = [
  { name: 'actual80', type: 'Actual', threshold: 80 }
  { name: 'actual100', type: 'Actual', threshold: 100 }
  { name: 'forecast100', type: 'Forecasted', threshold: 100 }
]

resource budget 'Microsoft.Consumption/budgets@2024-08-01' = if (monthlyBudget > 0 && !empty(notificationGroups)) {
  name: '${workspaceName}-monthly-budget'
  properties: {
    category: 'Cost'
    amount: monthlyBudget
    timeGrain: 'Monthly'
    timePeriod: {
      startDate: budgetStartDate
    }
    notifications: toObject(budgetThresholds, item => item.name, item => {
      enabled: true
      operator: 'GreaterThanOrEqualTo'
      threshold: item.threshold
      thresholdType: item.type
      contactEmails: []
      contactGroups: notificationGroups
    })
  }
}
