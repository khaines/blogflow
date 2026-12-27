// ============================================================================
// BlogFlow — Azure Container Apps deployment orchestrator
// ============================================================================
// Deploys BlogFlow to Azure Container Apps with:
//   - Serverless Container Apps Environment (Consumption plan)
//   - Log Analytics workspace for container diagnostics
//   - Azure Monitor workspace for Prometheus metrics
//   - DCE/DCR pipeline for OTLP metrics ingestion
//   - Self-managed OpenTelemetry Collector sidecar:
//       • Traces → Application Insights
//       • Metrics → DCE/DCR → Azure Monitor workspace with Entra auth
//   - Container App with user-assigned managed identity for the collector
//
// All account-specific values (subscription, resource group, connection
// strings, credentials) are passed as parameters — never hardcoded.
//
// Usage:
//   az deployment group create \
//     --resource-group <RG_NAME> \
//     --template-file deploy/azure/main.bicep \
//     --parameters deploy/azure/parameters/prod.bicepparam \
//     --parameters ghcrPassword='<PAT>' \
//                  appInsightsConnectionString='<CS>'
// ============================================================================

targetScope = 'resourceGroup'

// ---------------------------------------------------------------------------
// Parameters — non-secret
// ---------------------------------------------------------------------------

@description('Azure region for all resources')
param location string = 'eastus2'

@description('Base name prefix for all resources')
@minLength(1)
param environmentName string

@description('Full container image reference')
param containerImage string = 'ghcr.io/khaines/blogflow:main'

@description('GitHub username for GHCR image pulls')
param ghcrUsername string = 'khaines'

@description('OpenTelemetry Collector Contrib image repository and tag, without @ or digest. The template rejects embedded digests so tag-only overrides remain impossible.')
param otelCollectorImageRepository string = 'otel/opentelemetry-collector-contrib:0.148.0'

@description('OpenTelemetry Collector Contrib image lowercase-hex SHA-256 digest, without the sha256: prefix. The template enforces ^[0-9a-f]{64}$ before rendering @sha256:<digest>.')
@minLength(64)
@maxLength(64)
param otelCollectorImageDigest string = '8164eab2e6bca9c9b0837a8d2f118a6618489008a839db7f9d6510e66be3923c'

@description('Data Collection Endpoint public network access. Keep Enabled for public Azure Monitor ingestion; set Disabled only with a private endpoint path for ingestion.')
@allowed([
  'Enabled'
  'Disabled'
])
param dcePublicNetworkAccess string = 'Enabled'

@description('Enable a Prometheus alert when no blogflow_* metrics are ingested into the Azure Monitor workspace. Effective only when scaleMinReplicas > 0 to avoid scale-to-zero false positives.')
param enableMetricsIngestionAbsenceAlert bool = true

@description('Optional Azure Monitor action group resource ID for the metrics ingestion absence alert. Empty creates the alert rule without notification actions.')
param metricsIngestionAbsenceActionGroupId string = ''

@description('Minimum replica count (0 = scale to zero)')
@minValue(0)
@maxValue(10)
param scaleMinReplicas int = 0

@description('Maximum replica count')
@minValue(1)
@maxValue(10)
param scaleMaxReplicas int = 2

@description('Custom domain hostname (e.g. www.blogflow.io). Empty = no custom domain.')
param customDomainName string = ''

@description('Managed certificate resource ID for custom domain TLS. Empty = no TLS binding.')
param customDomainCertificateId string = ''

@description('Public address of the site: https:// and a host name, nothing else (e.g. https://www.example.com). BlogFlow puts it in the feed, the sitemap and the og:url tags. Empty = https://<customDomainName> when a custom domain and its certificate are both set; otherwise BlogFlow uses http://localhost:8080.')
param siteBaseUrl string = ''

// ---------------------------------------------------------------------------
// Parameters — secrets (must come from GitHub Secrets / CLI --parameters)
// ---------------------------------------------------------------------------

@description('GitHub PAT with read:packages scope for GHCR image pulls')
@secure()
param ghcrPassword string

@description('Application Insights connection string for trace export')
@secure()
param appInsightsConnectionString string

@description('Log Analytics workspace retention in days (7–730). Lower values reduce storage costs.')
@minValue(7)
@maxValue(730)
param logRetentionDays int = 30

var otelCollectorDigestWithoutDigits = replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(otelCollectorImageDigest, '0', ''), '1', ''), '2', ''), '3', ''), '4', ''), '5', ''), '6', ''), '7', ''), '8', ''), '9', '')
var otelCollectorDigestWithoutHex = replace(replace(replace(replace(replace(replace(otelCollectorDigestWithoutDigits, 'a', ''), 'b', ''), 'c', ''), 'd', ''), 'e', ''), 'f', '')
var validatedOtelCollectorImageRepository = contains(otelCollectorImageRepository, '@') ? fail('otelCollectorImageRepository must not contain @ or an embedded digest. Set otelCollectorImageDigest separately.') : otelCollectorImageRepository
var validatedOtelCollectorImageDigest = length(otelCollectorDigestWithoutHex) == 0 ? otelCollectorImageDigest : fail('otelCollectorImageDigest must be a 64-character lowercase hexadecimal SHA-256 digest without the sha256: prefix.')

// Lower case and no final slash: the address is part of every feed ID.
var siteBaseUrlTrimmed = toLower(trim(siteBaseUrl))
var siteBaseUrlNoSlash = endsWith(siteBaseUrlTrimmed, '/') ? substring(siteBaseUrlTrimmed, 0, max(length(siteBaseUrlTrimmed) - 1, 0)) : siteBaseUrlTrimmed
var siteHost = startsWith(siteBaseUrlNoSlash, 'https://') ? substring(siteBaseUrlNoSlash, 8) : ''
// Only letters, digits, dots and hyphens: BlogFlow accepts every such host name.
var siteHostIsValid = !empty(siteHost) && empty(filter(range(0, length(siteHost)), i => !contains('abcdefghijklmnopqrstuvwxyz0123456789.-', substring(siteHost, i, 1))))
var customDomainAddress = !empty(customDomainName) && !empty(customDomainCertificateId) ? 'https://${toLower(customDomainName)}' : ''
var validatedSiteBaseUrl = empty(siteBaseUrlTrimmed) ? customDomainAddress : (siteHostIsValid ? siteBaseUrlNoSlash : fail('siteBaseUrl must be https:// and a host name, such as https://www.example.com. The host name can have only the letters a to z, digits, dots and hyphens, so no port and no path. The Deploy workflow takes it from the GitHub variable SITE_BASE_URL.'))

var metricsIngestionAbsenceAlertEnabled = enableMetricsIngestionAbsenceAlert && scaleMinReplicas > 0

// ---------------------------------------------------------------------------
// Module: Azure Monitor Workspace (Prometheus metrics destination)
// ---------------------------------------------------------------------------
module monitorWorkspace 'modules/monitor-workspace.bicep' = {
  name: 'monitor-workspace'
  params: {
    location: location
    environmentName: environmentName
  }
}

// ---------------------------------------------------------------------------
// Module: Data Collection Endpoint + Rule (OTLP metrics ingestion)
// ---------------------------------------------------------------------------
module dataCollection 'modules/data-collection.bicep' = {
  name: 'data-collection'
  params: {
    location: location
    environmentName: environmentName
    monitorWorkspaceId: monitorWorkspace.outputs.workspaceId
    publicNetworkAccess: dcePublicNetworkAccess
  }
}

// ---------------------------------------------------------------------------
// Module: Metrics ingestion absence alert
// ---------------------------------------------------------------------------
module metricsIngestionAlerts 'modules/metric-alerts.bicep' = {
  name: 'metrics-ingestion-alerts'
  params: {
    location: location
    environmentName: environmentName
    monitorWorkspaceId: monitorWorkspace.outputs.workspaceId
    enabled: metricsIngestionAbsenceAlertEnabled
    actionGroupId: metricsIngestionAbsenceActionGroupId
  }
}

// ---------------------------------------------------------------------------
// Module: Container Apps Environment + Log Analytics
// ---------------------------------------------------------------------------
module environment 'modules/container-app-env.bicep' = {
  name: 'container-app-env'
  params: {
    location: location
    environmentName: environmentName
    logRetentionDays: logRetentionDays
  }
}

// ---------------------------------------------------------------------------
// Module: Container App (BlogFlow + OTel Collector sidecar)
// ---------------------------------------------------------------------------
module containerApp 'modules/container-app.bicep' = {
  name: 'container-app'
  params: {
    location: location
    appName: '${environmentName}-app'
    environmentId: environment.outputs.environmentId
    containerImage: containerImage
    ghcrUsername: ghcrUsername
    ghcrPassword: ghcrPassword
    deploymentEnvironmentName: environmentName
    otelCollectorImageRepository: validatedOtelCollectorImageRepository
    otelCollectorImageDigest: validatedOtelCollectorImageDigest
    appInsightsConnectionString: appInsightsConnectionString
    dataCollectionRuleName: dataCollection.outputs.dataCollectionRuleName
    dataCollectionRuleImmutableId: dataCollection.outputs.dataCollectionRuleImmutableId
    metricsIngestionEndpoint: dataCollection.outputs.metricsIngestionEndpoint
    otelMetricsStreamName: dataCollection.outputs.otelMetricsStreamName
    scaleMinReplicas: scaleMinReplicas
    scaleMaxReplicas: scaleMaxReplicas
    customDomainName: customDomainName
    customDomainCertificateId: customDomainCertificateId
    siteBaseUrl: validatedSiteBaseUrl
  }
}

// ---------------------------------------------------------------------------
// Outputs
// ---------------------------------------------------------------------------

@description('Container App FQDN — point DNS here')
output containerAppFqdn string = containerApp.outputs.fqdn

@description('Container App resource name')
output containerAppName string = containerApp.outputs.name

@description('Log Analytics workspace ID')
output logAnalyticsWorkspaceId string = environment.outputs.logAnalyticsWorkspaceId

@description('Azure Monitor workspace ID (Prometheus metrics)')
output monitorWorkspaceId string = monitorWorkspace.outputs.workspaceId

@description('Prometheus query endpoint (for Grafana / PromQL dashboards)')
output prometheusQueryEndpoint string = monitorWorkspace.outputs.prometheusQueryEndpoint

@description('Data Collection Rule resource ID for OTLP metrics ingestion')
output dataCollectionRuleId string = dataCollection.outputs.dataCollectionRuleId

@description('Data Collection Rule immutable ID for OTLP metrics ingestion')
output dataCollectionRuleImmutableId string = dataCollection.outputs.dataCollectionRuleImmutableId

@description('DCE metrics ingestion endpoint')
output metricsIngestionEndpoint string = dataCollection.outputs.metricsIngestionEndpoint

@description('Container App managed identity principal ID used by the OTel Collector')
output containerAppManagedIdentityPrincipalId string = containerApp.outputs.principalId

@description('Container App managed identity client ID used by the OTel Collector')
output containerAppManagedIdentityClientId string = containerApp.outputs.clientId
