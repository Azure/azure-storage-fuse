# BlobFuse telemetry infrastructure

These pipelines manage Azure resources and settings, not package releases or log queries.

## Test: existing workspace

Blobfuse2 Nightly (#77) defaults to `None`, which omits the telemetry stage.
Before using it, authorize only Nightly to use `blobfuse-telemetry-test-wif`,
an ARM workload-identity connection for the test subscription. Limit Azure RBAC to
workspace read and, for Apply, workspace write on `blobfuse-telemetry-test-law`.
Use a branch-control check on the connection so only approved branches can use it.

Set the pipeline variable `TelemetryTestSubscriptionId` to the approved test
subscription ID. The desired settings are **0.1 GB/day** and **90 days** of
workspace retention. Queue Nightly manually with `Preview` to compare the
current and desired settings, then run `Apply` separately to update them.
Neither action creates or replaces the existing workspace or Application Insights.
An Application Insights cap or auth change would be a different operation.

## Production: 1ES/Ev2

Fill in the blanks and nulls in `ev2/telemetry/ServiceGroupRoot` after confirming
the ServiceTree ID, Ev2 service group, tenant, subscription and subscription key,
and owner contact. The production region is East US
(`eastus`). The production resource group is
`blobfuse-telemetry-prod-rg`, with Application Insights
`blobfuse-telemetry-prod-ai` and Log Analytics `blobfuse-telemetry-prod-law`.
The workspace is configured for **1 GB/day** and **730 days** of retention.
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
