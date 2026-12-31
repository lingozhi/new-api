package constant

var StreamingTimeout int
var DifyDebug bool
var MaxFileDownloadMB int
var StreamScannerMaxBufferMB int
var ForceStreamOption bool
var CountToken bool
var GetMediaToken bool
var GetMediaTokenNotStream bool
var UpdateTask bool
var MaxRequestBodyMB int

// PluginMemoryLimitMB is the memory the JavaScript of one plugin hook call may
// keep, in MiB; 0 means no limit.
var PluginMemoryLimitMB = 512

// PluginConcurrency is how many JavaScript hook calls one plugin may run at
// once; 0 picks GOMAXPROCS clamped to [8, 32].
var PluginConcurrency int

// PluginMaxParked is how many hook calls of one plugin may lend their execution
// slot while waiting in utils.fetch or utils.mediaText; 0 picks
// max(64, concurrency*4).
var PluginMaxParked int

// PluginIdlePoolSize is how many idle runtimes one plugin keeps between calls;
// 0 matches its effective concurrency.
var PluginIdlePoolSize int

var AnonymousRequestBodyLimitKB int

// UploadIdleTimeoutSeconds bounds how long a request body may deliver nothing
// before the request is abandoned. 0 disables it (wait forever, the old
// behaviour).
var UploadIdleTimeoutSeconds int
var AzureDefaultAPIVersion string
var NotifyLimitCount int
var NotificationLimitDurationMinute int
var GenerateDefaultToken bool
var ErrorLogEnabled bool
var TaskQueryLimit int
var TaskTimeoutMinutes int
var TaskPollMaxFailures = 20
var TaskPluginProtocolTimeoutSeconds int
var TaskPluginProtocolTickMilliseconds int
var TaskPluginProtocolTickJitterMilliseconds int
var TaskPluginProtocolHeartbeatSeconds int

// temporary variable for sora patch, will be removed in future
var TaskPricePatches []string

// TaskPricePerSecondModels use a fixed per-second price but reconcile the
// maximum submit-time precharge to the provider-reported duration on completion.
var TaskPricePerSecondModels = []string{
	ArgolinkSeedance25Model,
	ArgolinkSeedance20Model,
	ArgolinkSeedance20FastModel,
	"MiniMax-H3",
	"depth-anything-v2-small-video",
	"subtitle-remove",
	"video-upscale-quality-2x",
	"video-upscale-quality-4x",
	"video-background-remove-fast",
	"video-background-remove-quality",
}

// TrustedRedirectDomains is a list of trusted domains for redirect URL validation.
// Domains support subdomain matching (e.g., "example.com" matches "sub.example.com").
var TrustedRedirectDomains []string
