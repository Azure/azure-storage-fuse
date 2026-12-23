# BlobFuse telemetry infrastructure

These pipelines manage Azure resources and settings, not package releases or log queries.

## Test: existing workspace

Blobfuse2 Nightly (#77) defaults to `None`, which omits the telemetry stage.
Before using it, authorize only Nightly to use `blobfuse-telemetry-test-wif`,
an ARM workload-identity connection for the test subscription. Limit Azure RBAC to
workspace read and, for Apply, workspace write on `blobfuse-telemetry-test-law`.
For `blobfuse-telemetry-test-ai`, grant billing settings read for Preview and
write for Apply (`Microsoft.Insights/components/CurrentBillingFeatures/read`
and `Microsoft.Insights/components/CurrentBillingFeatures/write`).
Use a branch-control check on the connection so only approved branches can use it.

Set the pipeline variable `TelemetryTestSubscriptionId` to the approved test
subscription ID. The daily cap is **0.1 GB/day** on both resources, with
**90 days** of workspace retention. Queue Nightly manually with `Preview` to
compare the settings, then run `Apply` separately to update them. The agent
needs Azure CLI 2.71.0 or later and access to the `application-insights` extension.
Neither action creates or replaces the existing workspace or Application Insights.

The stage configures cap and budget notifications for `blobfusedev@microsoft.com`.
The monthly budget defaults to **50** in the subscription's billing currency;
`TelemetryTestMonthlyBudget` can override it (`0` omits the budget).
`TelemetryTestAlertActionGroupIds` optionally adds existing Azure Monitor action
groups as a JSON array of resource IDs. Preview shows the ARM what-if; Apply
deploys the alerts without redeploying the workspace. The deployment identity
also needs ARM deployment permissions at the test resource group and permission
to manage action groups, scheduled query rules, and budgets.

## Production: 1ES/Ev2

Fill in the blanks and nulls in `ev2/telemetry/ServiceGroupRoot` after confirming
the ServiceTree ID, Ev2 service group, tenant, subscription and subscription key,
and owner contact. The production region is East US
(`eastus`). The production resource group is
`blobfuse-telemetry-prod-rg`, with Application Insights
`blobfuse-telemetry-prod-ai` and Log Analytics `blobfuse-telemetry-prod-law`.
Both resources are configured for **10 GB/day**, with **730 days** of
workspace retention. The Ev2 identity also needs permission to write the
Application Insights pricing plan (`Microsoft.Insights/components/pricingPlans/write`).
The first production rollout should have Ev2 create the resource group named
by `azureResourceGroupName` in `ServiceModel.json`. The Bicep template remains
resource-group scoped and deploys the telemetry resources into that group.
Confirm that the Ev2 provisioning identity can create the group in the target
subscription; resource-group access alone cannot create a group that does not
yet exist.
Confirm the Ev2 deployment identity and Approval Service before registering the
manual `telemetry-prod-infrastructure-pipeline.yml` pipeline. Its `serviceTreeId`
and `region` inputs must match the checked-in Ev2 and ARM settings.

Direct connection-string ingestion is enabled. Public query access is enabled
for both Application Insights and Log Analytics. Queries over public endpoints
still require Azure authorization.
Delete locks are enabled and require lock-write permissions.
Changing it to `false` does not remove locks created by an incremental deployment.

Run `validateOnly: true` first. Verify the intended target and resource changes,
then use `validateOnly: false` only for an approved rollout. Verify the workspace
link and settings before changing BlobFuse's production telemetry destination.

## Alert behavior in both environments

The cap-reached alert checks every five minutes for a workspace ingestion
`OverQuota` event. It reports a cap that has been reached, not an early warning.
The workspace and Application Insights caps reset independently. If Application
Insights reaches its cap first, ingestion can stop without a workspace cap alert.
The resource-group budget notifies at 80% and 100% of actual monthly spend
and 100% of forecast spend; it does not stop ingestion.
Both budgets start on January 1, 2027 at 00:00 UTC. Keep the start date fixed
on redeployment because Azure does not allow changing an existing budget's start date.

Production uses a monthly budget of **5,000** in the subscription's billing
currency and sends notifications to `blobfusedev@microsoft.com`. The Ev2 identity
needs permission to deploy the action group, alert rule, and budget. Additional
action group IDs can be set in `BlobFuseTelemetry.Parameters.json`. Omitting
alert resources from an incremental deployment does not delete existing ones.
