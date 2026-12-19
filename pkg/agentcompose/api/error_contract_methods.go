package api

import (
	agentcomposev2connect "github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
)

// rpcContracts is the exhaustive read/write and resource classification of the
// agentcompose v2 API. The interceptor needs it because neither direction nor
// the primary resource can be inferred from a generic sentinel error alone.
//
// Every procedure must have an entry. TestErrorContractCoversEveryRPC walks the
// proto descriptor and fails when a new RPC is not classified, so a missing
// entry cannot silently default to a write in production.
//
// The table is read-only after initialization.
var rpcContracts = map[string]rpcContract{
	// ProjectService
	agentcomposev2connect.ProjectServiceValidateProjectProcedure:              {rpcRead, ResourceProject}, // pure validation; no mutation
	agentcomposev2connect.ProjectServiceApplyProjectProcedure:                 {rpcWrite, ResourceProject},
	agentcomposev2connect.ProjectServicePatchProjectProcedure:                 {rpcWrite, ResourceProject},
	agentcomposev2connect.ProjectServiceGetProjectProcedure:                   {rpcRead, ResourceProject},
	agentcomposev2connect.ProjectServiceListProjectsProcedure:                 {rpcRead, ResourceProject},
	agentcomposev2connect.ProjectServiceRemoveProjectProcedure:                {rpcWrite, ResourceProject},
	agentcomposev2connect.ProjectServiceRemoveRunHistoryProcedure:             {rpcWrite, ResourceProject},
	agentcomposev2connect.ProjectServiceWatchProjectProcedure:                 {rpcRead, ResourceProject},
	agentcomposev2connect.ProjectServiceGetSchedulerProcedure:                 {rpcRead, ResourceScheduler},
	agentcomposev2connect.ProjectServiceListSchedulersProcedure:               {rpcRead, ResourceScheduler},
	agentcomposev2connect.ProjectServiceListSchedulerEventsProcedure:          {rpcRead, ResourceScheduler},
	agentcomposev2connect.ProjectServiceListProjectSchedulerEventsProcedure:   {rpcRead, ResourceScheduler},
	agentcomposev2connect.ProjectServiceStreamProjectSchedulerEventsProcedure: {rpcRead, ResourceScheduler}, // read-only event stream
	agentcomposev2connect.ProjectServiceInvokeSchedulerProcedure:              {rpcWrite, ResourceScheduler},
	agentcomposev2connect.ProjectServiceRunSchedulerProcedure:                 {rpcWrite, ResourceScheduler},
	agentcomposev2connect.ProjectServiceStartSchedulerRunProcedure:            {rpcWrite, ResourceScheduler},
	agentcomposev2connect.ProjectServiceGetSchedulerRunProcedure:              {rpcRead, ResourceSchedulerRun},
	agentcomposev2connect.ProjectServiceListSchedulerRunsProcedure:            {rpcRead, ResourceSchedulerRun},
	agentcomposev2connect.ProjectServiceBatchGetLatestSchedulerRunsProcedure:  {rpcRead, ResourceSchedulerRun},
	agentcomposev2connect.ProjectServiceStreamSchedulerRunsProcedure:          {rpcRead, ResourceSchedulerRun}, // read-only run stream
	agentcomposev2connect.ProjectServicePruneSchedulerRunsProcedure:           {rpcWrite, ResourceSchedulerRun},
	agentcomposev2connect.ProjectServiceStopSchedulerRunProcedure:             {rpcWrite, ResourceSchedulerRun},
	agentcomposev2connect.ProjectServiceSetSchedulerEnabledProcedure:          {rpcWrite, ResourceScheduler},
	agentcomposev2connect.ProjectServiceSetSchedulerTriggerEnabledProcedure:   {rpcWrite, ResourceScheduler},

	// RunService
	agentcomposev2connect.RunServiceRunAgentProcedure:             {rpcWrite, ResourceRun},
	agentcomposev2connect.RunServiceStartAgentRunProcedure:        {rpcWrite, ResourceRun},
	agentcomposev2connect.RunServiceStreamAgentRunProcedure:       {rpcWrite, ResourceRun}, // creates a run and drives an agent
	agentcomposev2connect.RunServiceAttachAgentRunProcedure:       {rpcWrite, ResourceRun}, // drives an interactive agent run
	agentcomposev2connect.RunServiceGetRunProcedure:               {rpcRead, ResourceRun},
	agentcomposev2connect.RunServiceListRunsProcedure:             {rpcRead, ResourceRun},
	agentcomposev2connect.RunServiceFollowRunLogsProcedure:        {rpcRead, ResourceRun},
	agentcomposev2connect.RunServiceStopRunProcedure:              {rpcWrite, ResourceRun},
	agentcomposev2connect.RunServiceAbandonRunCompletionProcedure: {rpcWrite, ResourceRun},
	agentcomposev2connect.RunServiceListRunEventsProcedure:        {rpcRead, ResourceRun},
	agentcomposev2connect.RunServiceListRunMessagesProcedure:      {rpcRead, ResourceRun},
	agentcomposev2connect.RunServiceListSandboxRunEventsProcedure: {rpcRead, ResourceRun},
	agentcomposev2connect.RunServiceUploadRunInputProcedure:       {rpcWrite, ResourceRun}, // stages content for a later run

	// EventService
	agentcomposev2connect.EventServiceGetEventStreamCapabilitiesProcedure: {rpcRead, ResourceGeneric},
	agentcomposev2connect.EventServiceWatchEventsProcedure:                {rpcRead, ResourceGeneric}, // read-only observation stream

	// ExecService
	agentcomposev2connect.ExecServiceExecProcedure:       {rpcWrite, ResourceSandbox}, // executes a command that may mutate the sandbox
	agentcomposev2connect.ExecServiceStreamExecProcedure: {rpcWrite, ResourceSandbox}, // same as Exec, streamed
	agentcomposev2connect.ExecServiceAttachExecProcedure: {rpcWrite, ResourceSandbox}, // drives an interactive process

	// ImageService
	agentcomposev2connect.ImageServiceListImagesProcedure:   {rpcRead, ResourceImage},
	agentcomposev2connect.ImageServicePullImageProcedure:    {rpcWrite, ResourceImage},
	agentcomposev2connect.ImageServiceInspectImageProcedure: {rpcRead, ResourceImage},
	agentcomposev2connect.ImageServiceRemoveImageProcedure:  {rpcWrite, ResourceImage},
	agentcomposev2connect.ImageServiceBuildImageProcedure:   {rpcWrite, ResourceImage},

	// CacheService
	agentcomposev2connect.CacheServiceListCachesProcedure:   {rpcRead, ResourceGeneric},
	agentcomposev2connect.CacheServiceInspectCacheProcedure: {rpcRead, ResourceGeneric},
	agentcomposev2connect.CacheServicePruneCachesProcedure:  {rpcWrite, ResourceGeneric},
	agentcomposev2connect.CacheServiceRemoveCacheProcedure:  {rpcWrite, ResourceGeneric},

	// VolumeService
	agentcomposev2connect.VolumeServiceListVolumesProcedure:   {rpcRead, ResourceVolume},
	agentcomposev2connect.VolumeServiceCreateVolumeProcedure:  {rpcWrite, ResourceVolume},
	agentcomposev2connect.VolumeServiceInspectVolumeProcedure: {rpcRead, ResourceVolume},
	agentcomposev2connect.VolumeServiceRemoveVolumeProcedure:  {rpcWrite, ResourceVolume},
	agentcomposev2connect.VolumeServicePruneVolumesProcedure:  {rpcWrite, ResourceVolume},

	// SandboxService
	agentcomposev2connect.SandboxServiceRemoveSandboxProcedure:                {rpcWrite, ResourceSandbox},
	agentcomposev2connect.SandboxServicePruneSandboxesProcedure:               {rpcWrite, ResourceSandbox},
	agentcomposev2connect.SandboxServiceGetSandboxStatsProcedure:              {rpcRead, ResourceSandbox},
	agentcomposev2connect.SandboxServiceGetSandboxProcedure:                   {rpcRead, ResourceSandbox},
	agentcomposev2connect.SandboxServiceStopSandboxProcedure:                  {rpcWrite, ResourceSandbox},
	agentcomposev2connect.SandboxServiceResumeSandboxProcedure:                {rpcWrite, ResourceSandbox},
	agentcomposev2connect.SandboxServiceListSandboxesProcedure:                {rpcRead, ResourceSandbox},
	agentcomposev2connect.SandboxServiceListSandboxHistoryProcedure:           {rpcRead, ResourceSandbox},
	agentcomposev2connect.SandboxServiceWatchSandboxProcedure:                 {rpcRead, ResourceSandbox},
	agentcomposev2connect.SandboxServiceListSandboxWorkspaceProcedure:         {rpcRead, ResourceSandbox},
	agentcomposev2connect.SandboxServiceDownloadSandboxWorkspaceFileProcedure: {rpcRead, ResourceSandbox},

	// DashboardService
	agentcomposev2connect.DashboardServiceGetDashboardOverviewProcedure:   {rpcRead, ResourceGeneric},
	agentcomposev2connect.DashboardServiceWatchDashboardOverviewProcedure: {rpcRead, ResourceGeneric},

	// SettingsService
	agentcomposev2connect.SettingsServiceGetGlobalEnvProcedure:                  {rpcRead, ResourceGeneric},
	agentcomposev2connect.SettingsServiceUpdateGlobalEnvProcedure:               {rpcWrite, ResourceGeneric},
	agentcomposev2connect.SettingsServiceGetCapabilityGatewayConfigProcedure:    {rpcRead, ResourceGeneric},
	agentcomposev2connect.SettingsServiceUpdateCapabilityGatewayConfigProcedure: {rpcWrite, ResourceGeneric},
	agentcomposev2connect.SettingsServiceGetEventDeliveryScopeProcedure:         {rpcRead, ResourceGeneric},
	agentcomposev2connect.SettingsServiceListWorkspacePresetsProcedure:          {rpcRead, ResourceGeneric},
	agentcomposev2connect.SettingsServiceCreateWorkspacePresetProcedure:         {rpcWrite, ResourceGeneric},
	agentcomposev2connect.SettingsServiceUpdateWorkspacePresetProcedure:         {rpcWrite, ResourceGeneric},
	agentcomposev2connect.SettingsServiceDeleteWorkspacePresetProcedure:         {rpcWrite, ResourceGeneric},

	// CapabilityService
	agentcomposev2connect.CapabilityServiceGetCapabilityStatusProcedure:  {rpcRead, ResourceGeneric},
	agentcomposev2connect.CapabilityServiceListCapabilitySetsProcedure:   {rpcRead, ResourceGeneric},
	agentcomposev2connect.CapabilityServiceGetCapabilityCatalogProcedure: {rpcRead, ResourceGeneric},

	// LLMService
	agentcomposev2connect.LLMServiceCreateProviderProcedure:    {rpcWrite, ResourceGeneric},
	agentcomposev2connect.LLMServiceGetProviderProcedure:       {rpcRead, ResourceGeneric},
	agentcomposev2connect.LLMServiceListProvidersProcedure:     {rpcRead, ResourceGeneric},
	agentcomposev2connect.LLMServiceUpdateProviderProcedure:    {rpcWrite, ResourceGeneric},
	agentcomposev2connect.LLMServiceDeleteProviderProcedure:    {rpcWrite, ResourceGeneric},
	agentcomposev2connect.LLMServiceGetDefaultModelProcedure:   {rpcRead, ResourceGeneric},
	agentcomposev2connect.LLMServiceSetDefaultModelProcedure:   {rpcWrite, ResourceGeneric},
	agentcomposev2connect.LLMServiceClearDefaultModelProcedure: {rpcWrite, ResourceGeneric},
	agentcomposev2connect.LLMServiceGenerateProcedure:          {rpcRead, ResourceGeneric}, // stateless upstream call; no daemon state changes

	// ResourceService
	agentcomposev2connect.ResourceServiceResolveIDProcedure: {rpcRead, ResourceGeneric},

	// EngineService
	agentcomposev2connect.EngineServiceGetCapabilitiesProcedure: {rpcRead, ResourceGeneric},
}
