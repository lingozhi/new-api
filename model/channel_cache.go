package model

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

var group2model2channels map[string]map[string][]int // enabled channel
var channelsIDM map[int]*Channel                     // all channels include disabled
// channel2advancedCustomConfig caches parsed Advanced Custom (type 58) configs so
// path-aware selection avoids re-parsing JSON per request. Refreshed on full sync.
var channel2advancedCustomConfig map[int]*kitdto.AdvancedCustomConfig
var channel2ImageRoutingConfig map[int]cachedImageRoutingConfig
var channelSyncLock sync.RWMutex

type cachedImageRoutingConfig struct {
	configured bool
	config     *kitdto.ImageRoutingConfig
}

// channelCacheReloadLock runs one channel cache reload at a time, so a reload
// that read the database earlier never publishes over a later one.
var channelCacheReloadLock sync.Mutex

func InitChannelCache() {
	channelCacheReloadLock.Lock()
	defer channelCacheReloadLock.Unlock()
	if !common.MemoryCacheEnabled {
		InvalidatePricingCache()
		rebuildTaskAliasView()
		return
	}
	newChannelId2channel := make(map[int]*Channel)
	newChannel2advancedCustomConfig := make(map[int]*kitdto.AdvancedCustomConfig)
	newChannel2ImageRoutingConfig := make(map[int]cachedImageRoutingConfig)
	var channels []*Channel
	if err := DB.Find(&channels).Error; err != nil {
		// Publishing a cache built from no channels would drop every route.
		common.SysError(common.LogText("channel cache: failed to load channels, keeping the previous cache: %v", err))
		return
	}
	for _, channel := range channels {
		newChannelId2channel[channel.Id] = channel
		settings, err := channel.parseOtherSettings()
		if err != nil {
			logger.LogError(nil, fmt.Sprintf("failed to parse channel settings for cache: channel_id=%d, error=%v", channel.Id, err))
			newChannel2ImageRoutingConfig[channel.Id] = cachedImageRoutingConfig{configured: true}
			continue
		}
		if channel.Type == constant.ChannelTypeAdvancedCustom {
			if config := settings.AdvancedCustom; config != nil {
				newChannel2advancedCustomConfig[channel.Id] = config
			}
		}
		if settings.ImageRouting != nil {
			state := cachedImageRoutingConfig{configured: true, config: settings.ImageRouting}
			if err := settings.ImageRouting.Validate(); err != nil {
				logger.LogError(nil, fmt.Sprintf("invalid image routing settings: channel_id=%d, error=%v", channel.Id, err))
				state.config = nil
			}
			newChannel2ImageRoutingConfig[channel.Id] = state
		}
	}
	var abilities []*Ability
	abilitiesErr := DB.Find(&abilities).Error
	if abilitiesErr != nil {
		// Routes below come from channels; abilities only names the groups.
		common.SysError(common.LogText("channel cache: failed to load abilities, building routes from channels only: %v", abilitiesErr))
	}
	groups := make(map[string]bool)
	for _, ability := range abilities {
		groups[ability.Group] = true
	}
	newGroup2model2channels := make(map[string]map[string][]int)
	for group := range groups {
		newGroup2model2channels[group] = make(map[string][]int)
	}
	enabledChannels := make([]*Channel, 0, len(channels))
	for _, channel := range channels {
		if channel.Status == common.ChannelStatusEnabled {
			enabledChannels = append(enabledChannels, channel)
		}
	}
	// Sort enabled channels once by descending priority so every (group, model)
	// bucket is populated in descending priority order without per-bucket sorts.
	slices.SortFunc(enabledChannels, func(a, b *Channel) int {
		return cmp.Compare(b.GetPriority(), a.GetPriority())
	})
	for _, channel := range enabledChannels {
		models := channel.GetModels()
		for group := range strings.SplitSeq(channel.Group, ",") {
			// Channels and abilities are read in two queries without a shared
			// snapshot, and a channel write updates the two tables separately.
			// An edit between the reads can leave a group out of abilities.
			model2channels := newGroup2model2channels[group]
			if model2channels == nil {
				if abilitiesErr == nil {
					common.SysLog(common.LogText("channel cache: group %q of channel #%d has no abilities rows", group, channel.Id))
				}
				model2channels = make(map[string][]int)
				newGroup2model2channels[group] = model2channels
			}
			for _, model := range models {
				model2channels[model] = append(model2channels[model], channel.Id)
			}
		}
	}

	channelSyncLock.Lock()
	group2model2channels = newGroup2model2channels
	//channelsIDM = newChannelId2channel
	for i, channel := range newChannelId2channel {
		if channel.ChannelInfo.IsMultiKey {
			channel.Keys = channel.GetKeys()
			if channel.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling {
				if oldChannel, ok := channelsIDM[i]; ok {
					// 存在旧的渠道，如果是多key且轮询，保留轮询索引信息
					if oldChannel.ChannelInfo.IsMultiKey && oldChannel.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling {
						channel.ChannelInfo.MultiKeyPollingIndex = oldChannel.ChannelInfo.MultiKeyPollingIndex
					}
				}
			}
		}
	}
	channelsIDM = newChannelId2channel
	channel2advancedCustomConfig = newChannel2advancedCustomConfig
	channel2ImageRoutingConfig = newChannel2ImageRoutingConfig
	channelSyncLock.Unlock()
	// Lock ordering: InvalidatePricingCache acquires updatePricingLock, and
	// GetPricing (holding updatePricingLock) nests channelSyncLock.RLock via
	// loadPricingAdvancedCustomConfigs. channelSyncLock MUST be released before
	// invalidating the pricing cache, otherwise the reversed order deadlocks.
	InvalidatePricingCache()
	rebuildTaskAliasView()
	common.SysLog(common.LogText("channels synced from database"))
}

func SyncChannelCache(frequency int) {
	for {
		time.Sleep(time.Duration(frequency) * time.Second)
		common.SysLog(common.LogText("syncing channels from database"))
		InitChannelCache()
	}
}

type ChannelSelectionOptions struct {
	ExcludedChannelIDs map[int]struct{}
	ImageRequirement   *kitdto.ImageSelectionRequirement
	// ImageRoutingAuthorityGroups makes an explicit image-routing migration in
	// any listed group authoritative for the model across the whole selection.
	// Auto-group callers use this to prevent fallback into legacy channels in a
	// different group after a verified route has been configured.
	ImageRoutingAuthorityGroups []string
	// AvoidChannelHosts is a soft exclusion used after a transport failure.
	// The selected priority tier prefers a different host, while same-host
	// channels remain a fallback so operator priority and availability stay intact.
	AvoidChannelHosts map[string]struct{}
	// PreferDifferentHost is enabled only for request-local capacity recovery.
	// It prefers any healthy different-host candidate across priority tiers, but
	// still falls back to the avoided host when no alternative exists.
	PreferDifferentHost bool
	// DeferAvoidedHostFallback lets auto-group selection scan later groups for a
	// different upstream before falling back to an avoided host.
	DeferAvoidedHostFallback bool
	AllowCoolingFallback     bool
	// RequestPath is the RAW request path, used to match Advanced Custom
	// (type 58) channels against their configured routes.
	RequestPath string
	// Path is the NORMALIZED request path (see service.ChannelHealthPath), used
	// to key the adaptive channel-health circuit per (channel, model, path).
	// It must stay normalized: the health registry is bounded, so raw paths
	// would explode its key cardinality.
	Path string
	// Filters enforces protocol/plugin/WebSocket channel constraints.
	Filters []dto.ChannelFilter

	requireDifferentHost bool
}

func requestPathFromChannelFilters(filters []dto.ChannelFilter) string {
	for _, filter := range filters {
		if filter.Kind == dto.FilterRequestPath && filter.RequestPath != "" {
			return filter.RequestPath
		}
	}
	return ""
}

func GetRandomSatisfiedChannel(
	group string,
	model string,
	retry int,
	filters []dto.ChannelFilter,
) (*Channel, error) {
	requestPath := requestPathFromChannelFilters(filters)
	return GetRandomSatisfiedChannelWithOptions(group, model, max(retry, 0), ChannelSelectionOptions{
		AllowCoolingFallback: true,
		RequestPath:          requestPath,
		Path:                 requestPath,
		Filters:              filters,
	})
}

func GetRandomSatisfiedChannelWithOptions(group string, model string, retry int, options ChannelSelectionOptions) (*Channel, error) {
	retry = max(retry, 0)
	normalizedRequirement, err := normalizeImageSelectionRequirement(options.ImageRequirement)
	if err != nil {
		return nil, err
	}
	options.ImageRequirement = normalizedRequirement
	// if memory cache is disabled, get channel directly from database
	if !common.MemoryCacheEnabled {
		return GetChannelWithOptions(group, model, retry, options)
	}
	if normalizedRequirement != nil {
		common.OptionRuntimeRWMutex.RLock()
		defer common.OptionRuntimeRWMutex.RUnlock()
	}
	if options.PreferDifferentHost && len(options.AvoidChannelHosts) > 0 {
		differentHostOptions := options
		differentHostOptions.PreferDifferentHost = false
		differentHostOptions.DeferAvoidedHostFallback = false
		differentHostOptions.AllowCoolingFallback = false
		differentHostOptions.requireDifferentHost = true
		channel, err := getRandomSatisfiedChannelWithOptions(group, model, 0, differentHostOptions)
		if err != nil || channel != nil || options.DeferAvoidedHostFallback {
			return channel, err
		}
	}
	fallbackOptions := options
	fallbackOptions.PreferDifferentHost = false
	fallbackOptions.DeferAvoidedHostFallback = false
	fallbackOptions.requireDifferentHost = false
	return getRandomSatisfiedChannelWithOptions(group, model, retry, fallbackOptions)
}

func getRandomSatisfiedChannelWithOptions(group string, model string, retry int, options ChannelSelectionOptions) (*Channel, error) {
	requestPath := options.RequestPath
	if requestPath == "" {
		requestPath = requestPathFromChannelFilters(options.Filters)
	}

	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()
	forceExplicitModelRouting := false
	if options.ImageRequirement != nil {
		forceExplicitModelRouting = imageRoutingAuthorityConfiguredForGroupsLocked(
			options.ImageRoutingAuthorityGroups,
			model,
			requestPath,
		)
	}

	filterBucket := func(raw []int) ([]int, error) {
		candidates := raw
		if len(options.Filters) > 0 {
			candidates, _ = filterCandidateIDs(candidates, model, options.Filters)
		}
		candidates = filterChannelsByRequestPathAndModel(candidates, requestPath, model)
		return filterChannelsByImageRequirement(candidates, model, options.ImageRequirement, forceExplicitModelRouting)
	}

	// First, try to find channels with the exact model name.
	channels, err := filterBucket(group2model2channels[group][model])
	if err != nil {
		return nil, err
	}

	// If no channels found, try to find channels with the normalized model name.
	if len(channels) == 0 {
		normalizedModel := ratio_setting.RoutingMatchModelName(model)
		if normalizedModel != "" && normalizedModel != model {
			channels, err = filterBucket(group2model2channels[group][normalizedModel])
			if err != nil {
				return nil, err
			}
		}
	}

	if len(channels) == 0 {
		return nil, nil
	}

	if len(channels) == 1 {
		channel, ok := channelsIDM[channels[0]]
		if !ok {
			return nil, fmt.Errorf("database consistency error: channel #%d does not exist, please contact the administrator", channels[0])
		}
		if _, excluded := options.ExcludedChannelIDs[channel.Id]; excluded {
			return nil, nil
		}
		host := channelRetryHost(channel, channel2advancedCustomConfig[channel.Id], requestPath, model)
		if options.requireDifferentHost {
			if _, avoided := options.AvoidChannelHosts[host]; avoided && host != "" {
				return nil, nil
			}
		}
		cooldown := getChannelCooldownState(channel.Id)
		if cooldown.active {
			if !options.AllowCoolingFallback || !cooldown.allowFallback {
				return nil, nil
			}
		}
		if shouldEnforceChannelHostCircuit(channel.Id, host, model, options.Path) && !options.AllowCoolingFallback {
			return nil, nil
		}
		key := ChannelHealthKey{ChannelID: channel.Id, Model: model, Path: options.Path}
		if !AcquireChannelHealth(key) {
			return nil, nil
		}
		return channel, nil
	}

	availableChannels := make([]*Channel, 0, len(channels))
	coolingChannels := make([]*Channel, 0, len(channels))
	for _, channelId := range channels {
		channel, ok := channelsIDM[channelId]
		if !ok {
			return nil, fmt.Errorf("database consistency error: channel #%d does not exist, please contact the administrator", channelId)
		}
		if _, excluded := options.ExcludedChannelIDs[channel.Id]; excluded {
			continue
		}
		if options.requireDifferentHost {
			host := channelRetryHost(channel, channel2advancedCustomConfig[channel.Id], requestPath, model)
			if _, avoided := options.AvoidChannelHosts[host]; avoided && host != "" {
				continue
			}
		}
		cooldown := getChannelCooldownState(channel.Id)
		if cooldown.active {
			if cooldown.allowFallback {
				coolingChannels = append(coolingChannels, channel)
			}
			continue
		}
		key := ChannelHealthKey{ChannelID: channel.Id, Model: model, Path: options.Path}
		if !IsChannelHealthAvailable(key) {
			continue
		}
		availableChannels = append(availableChannels, channel)
	}
	if len(availableChannels) == 0 && options.AllowCoolingFallback {
		availableChannels = coolingChannels
	}
	priorityCandidates := make([]channelPriorityCandidate, 0, len(availableChannels))
	for _, channel := range availableChannels {
		priorityCandidates = append(priorityCandidates, channelPriorityCandidate{
			channelID: channel.Id,
			priority:  int(channel.GetPriority()),
		})
	}
	sortedUniquePriorities, effectivePriorityRanks, priorityProbeCandidates := buildChannelPriorityRanks(priorityCandidates, model, options.Path)
	if len(sortedUniquePriorities) == 0 {
		return nil, nil
	}

	if retry >= len(sortedUniquePriorities) {
		retry = len(sortedUniquePriorities) - 1
	}

	var hostFallbackPreferred []*Channel
	var hostFallbackAvoided []*Channel
	for priorityIndex := retry; priorityIndex < len(sortedUniquePriorities); priorityIndex++ {
		var preferredChannels []*Channel
		var avoidedChannels []*Channel
		var blockedPreferred []*Channel
		var blockedAvoided []*Channel
		for _, channel := range availableChannels {
			if effectivePriorityRanks[channel.Id] != priorityIndex {
				continue
			}
			host := channelRetryHost(channel, channel2advancedCustomConfig[channel.Id], requestPath, model)
			_, avoided := options.AvoidChannelHosts[host]
			if shouldEnforceChannelHostCircuit(channel.Id, host, model, options.Path) {
				if avoided && host != "" {
					blockedAvoided = append(blockedAvoided, channel)
				} else {
					blockedPreferred = append(blockedPreferred, channel)
				}
				continue
			}
			if avoided && host != "" {
				avoidedChannels = append(avoidedChannels, channel)
			} else {
				preferredChannels = append(preferredChannels, channel)
			}
		}
		if len(hostFallbackPreferred) == 0 && len(hostFallbackAvoided) == 0 &&
			(len(blockedPreferred) > 0 || len(blockedAvoided) > 0) {
			hostFallbackPreferred = blockedPreferred
			hostFallbackAvoided = blockedAvoided
		}
		if len(preferredChannels) == 0 && len(avoidedChannels) == 0 {
			continue
		}

		selected, err := selectAcquirableChannelWithFallback(
			preferredChannels,
			effectiveChannelSelectionWeights(preferredChannels, model, options.Path),
			avoidedChannels,
			effectiveChannelSelectionWeights(avoidedChannels, model, options.Path),
			model,
			options.Path,
			priorityProbeCandidates,
		)
		if err != nil {
			return nil, err
		}
		if selected != nil {
			return selected, nil
		}
	}
	if options.AllowCoolingFallback && (len(hostFallbackPreferred) > 0 || len(hostFallbackAvoided) > 0) {
		return selectAcquirableChannelWithFallback(
			hostFallbackPreferred,
			effectiveChannelSelectionWeights(hostFallbackPreferred, model, options.Path),
			hostFallbackAvoided,
			effectiveChannelSelectionWeights(hostFallbackAvoided, model, options.Path),
			model,
			options.Path,
			priorityProbeCandidates,
		)
	}
	return nil, nil
}

// PickWeightedChannel selects among channels at the same priority. A set
// with only zero weights is distributed uniformly.
func PickWeightedChannel(targetChannels []*Channel) (*Channel, error) {
	if len(targetChannels) == 0 {
		return nil, errors.New("no channel found")
	}
	sumWeight := 0
	for _, channel := range targetChannels {
		sumWeight += channel.GetWeight()
	}
	smoothingFactor := 1
	smoothingAdjustment := 0
	if sumWeight == 0 {
		sumWeight = len(targetChannels) * 100
		smoothingAdjustment = 100
	} else if sumWeight/len(targetChannels) < 10 {
		smoothingFactor = 100
	}
	totalWeight := sumWeight * smoothingFactor
	randomWeight := rand.Intn(totalWeight)
	for _, channel := range targetChannels {
		randomWeight -= channel.GetWeight()*smoothingFactor + smoothingAdjustment
		if randomWeight < 0 {
			return channel, nil
		}
	}
	return nil, errors.New("channel not found")
}

func effectiveChannelSelectionWeights(channels []*Channel, model string, path string) []int {
	if len(channels) == 0 {
		return nil
	}
	sumWeight := 0
	for _, channel := range channels {
		sumWeight += channel.GetWeight()
	}

	// smoothing factor and adjustment
	smoothingFactor := 1
	smoothingAdjustment := 0

	if sumWeight == 0 {
		// when all channels have weight 0, set sumWeight to the number of channels and set smoothing adjustment to 100
		// each channel's effective weight = 100
		sumWeight = len(channels) * 100
		smoothingAdjustment = 100
	} else if sumWeight/len(channels) < 10 {
		// when the average weight is less than 10, set smoothing factor to 100
		smoothingFactor = 100
	}

	// Calculate health-adjusted weights without mutating cached channel config.
	effectiveWeights := make([]int, len(channels))
	for i, channel := range channels {
		baseWeight := channel.GetWeight()*smoothingFactor + smoothingAdjustment
		if baseWeight == 0 {
			continue
		}
		effectiveWeights[i] = EffectiveSelectionWeight(baseWeight, ChannelHealthKey{ChannelID: channel.Id, Model: model, Path: path})
	}
	return effectiveWeights
}

func selectAcquirableChannelWithFallback(preferred []*Channel, preferredWeights []int, fallback []*Channel, fallbackWeights []int, model string, path string, priorityProbeCandidates map[int]bool) (*Channel, error) {
	if len(preferred) > 0 {
		channel, err := selectAcquirableChannel(preferred, preferredWeights, model, path, priorityProbeCandidates)
		if channel != nil || len(fallback) == 0 {
			return channel, err
		}
	}
	return selectAcquirableChannel(fallback, fallbackWeights, model, path, priorityProbeCandidates)
}

// selectAcquirableChannel picks a weighted-random starting candidate, then
// tries every candidate exactly once, wrapping around from that start point,
// until one successfully acquires its health lease. This ensures a lost
// half-open probe race on the initial pick still falls back to other
// available candidates instead of failing outright.
func selectAcquirableChannel(candidates []*Channel, weights []int, model string, path string, priorityProbeCandidates map[int]bool) (*Channel, error) {
	totalWeight := 0
	for _, w := range weights {
		totalWeight += w
	}
	if totalWeight <= 0 {
		return nil, nil
	}

	startIdx := 0
	cumulative := 0
	randomWeight := rand.Intn(totalWeight)
	for i, w := range weights {
		cumulative += w
		if randomWeight < cumulative {
			startIdx = i
			break
		}
	}

	for offset := 0; offset < len(candidates); offset++ {
		idx := (startIdx + offset) % len(candidates)
		if weights[idx] == 0 {
			continue
		}
		channel := candidates[idx]
		key := ChannelHealthKey{ChannelID: channel.Id, Model: model, Path: path}
		if priorityProbeCandidates[channel.Id] {
			if AcquireChannelPriorityProbe(key) {
				return channel, nil
			}
			continue
		}
		if AcquireChannelHealth(key) {
			return channel, nil
		}
	}
	return nil, nil
}

func SetChannelCacheForTest(channels map[int]*Channel, groupModelChannels map[string]map[string][]int) {
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	channelsIDM = channels
	group2model2channels = groupModelChannels
	channel2ImageRoutingConfig = make(map[int]cachedImageRoutingConfig)
	for id, channel := range channels {
		if state := imageRoutingConfigFromChannel(channel); state.configured {
			channel2ImageRoutingConfig[id] = state
		}
	}
}

func ClearChannelCacheForTest() {
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	channelsIDM = nil
	group2model2channels = nil
	channel2advancedCustomConfig = nil
	channel2ImageRoutingConfig = nil
}

// ChannelSupportsImageSelection is shared by automatic routing and callers
// that pin a specific channel. A standalone channel without image_routing
// remains eligible for backwards compatibility; automatic selection separately
// makes explicit profiles authoritative once a model starts migration.
func ChannelSupportsImageSelection(channel *Channel, model string, requirement *kitdto.ImageSelectionRequirement) bool {
	if requirement == nil {
		return true
	}
	common.OptionRuntimeRWMutex.RLock()
	defer common.OptionRuntimeRWMutex.RUnlock()
	normalized, err := normalizeImageSelectionRequirement(requirement)
	if err != nil {
		return false
	}
	state := imageRoutingConfigFromChannel(channel)
	if !imageRoutingConfigSupports(state, model, normalized) {
		return false
	}
	if !state.configured || state.config == nil {
		return true
	}
	profile, _ := state.config.ProfileForModel(model)
	resolved, err := profile.ApplyDefaults(*normalized)
	return err == nil && imageRoutingProfileHasResolutionPrice(model, profile, resolved)
}

// ChannelImageRoutingProfile resolves the explicit protocol profile for relay
// conversion. configured distinguishes legacy channels from invalid or
// unmatched explicit configurations.
func ChannelImageRoutingProfile(channel *Channel, model string) (*kitdto.ImageRoutingProfile, bool) {
	state := imageRoutingConfigFromChannel(channel)
	if !state.configured || state.config == nil {
		return nil, state.configured
	}
	profile, ok := state.config.ProfileForModel(model)
	if !ok {
		return nil, true
	}
	return profile, true
}

// Caller must hold channelSyncLock when using this helper.
func filterChannelsByImageRequirement(channels []int, model string, requirement *kitdto.ImageSelectionRequirement, forceExplicitModelRouting bool) ([]int, error) {
	if requirement == nil || len(channels) == 0 {
		return channels, nil
	}
	explicitModelRouting := forceExplicitModelRouting || imageRoutingConfiguredForChannelIDsLocked(channels, model)
	filtered := make([]int, 0, len(channels))
	resolvedRequirements := make([]kitdto.ImageSelectionRequirement, 0, len(channels))
	for _, channelID := range channels {
		state, configured := channel2ImageRoutingConfig[channelID]
		if configured && imageRoutingConfigSupports(state, model, requirement) {
			filtered = append(filtered, channelID)
			profile, _ := state.config.ProfileForModel(model)
			resolved, err := profile.ApplyDefaults(*requirement)
			if err != nil {
				return nil, err
			}
			if !imageRoutingProfileHasResolutionPrice(model, profile, resolved) {
				filtered = filtered[:len(filtered)-1]
				continue
			}
			resolvedRequirements = append(resolvedRequirements, resolved)
			continue
		}
		if !configured && !explicitModelRouting {
			filtered = append(filtered, channelID)
		}
	}
	if err := validateImageRoutingDefaultConsistency(*requirement, resolvedRequirements); err != nil {
		return nil, err
	}
	return filtered, nil
}

// Caller must hold channelSyncLock when using these helpers.
func imageRoutingAuthorityConfiguredForGroupsLocked(groups []string, model string, requestPath string) bool {
	if len(groups) == 0 {
		return false
	}
	models := []string{model}
	if normalizedModel := ratio_setting.FormatMatchingModelName(model); normalizedModel != model {
		models = append(models, normalizedModel)
	}
	for _, group := range groups {
		for _, candidateModel := range models {
			channels := filterChannelsByRequestPathAndModel(group2model2channels[group][candidateModel], requestPath, model)
			if imageRoutingConfiguredForChannelIDsLocked(channels, model) {
				return true
			}
		}
	}
	return false
}

// Caller must hold channelSyncLock when using this helper.
func imageRoutingConfiguredForChannelIDsLocked(channelIDs []int, model string) bool {
	for _, channelID := range channelIDs {
		state, configured := channel2ImageRoutingConfig[channelID]
		if !configured {
			continue
		}
		if state.config == nil {
			return true
		}
		if _, ok := state.config.ProfileForModel(model); ok {
			return true
		}
	}
	return false
}

func imageRoutingProfileHasResolutionPrice(model string, profile *kitdto.ImageRoutingProfile, requirement kitdto.ImageSelectionRequirement) bool {
	if profile == nil || len(profile.Resolutions) == 0 || requirement.Resolution == "" {
		return true
	}
	if billing_setting.GetBillingMode(model) == billing_setting.BillingModeTieredExpr {
		return false
	}
	_, ok := ratio_setting.GetImageResolutionPrice(model, requirement.Resolution)
	return ok
}

func validateImageRoutingDefaultConsistency(requested kitdto.ImageSelectionRequirement, resolved []kitdto.ImageSelectionRequirement) error {
	if len(resolved) < 2 {
		return nil
	}
	fields := []struct {
		name      string
		requested string
		value     func(kitdto.ImageSelectionRequirement) string
	}{
		{name: "quality", requested: requested.Quality, value: func(requirement kitdto.ImageSelectionRequirement) string { return requirement.Quality }},
		{name: "output_format", requested: requested.OutputFormat, value: func(requirement kitdto.ImageSelectionRequirement) string { return requirement.OutputFormat }},
	}
	for _, field := range fields {
		if field.requested != "" {
			continue
		}
		baseline := field.value(resolved[0])
		for _, requirement := range resolved[1:] {
			if field.value(requirement) != baseline {
				return fmt.Errorf("image request must specify %s because eligible channels have different defaults", field.name)
			}
		}
	}
	parameterNames := make(map[string]struct{})
	for _, requirement := range resolved {
		for name := range requirement.OptionalValues {
			parameterNames[name] = struct{}{}
		}
	}
	sortedParameterNames := make([]string, 0, len(parameterNames))
	for name := range parameterNames {
		if _, explicitlyRequested := requested.OptionalValues[name]; !explicitlyRequested {
			sortedParameterNames = append(sortedParameterNames, name)
		}
	}
	sort.Strings(sortedParameterNames)
	for _, name := range sortedParameterNames {
		baseline, baselineExists := resolved[0].OptionalValues[name]
		for _, requirement := range resolved[1:] {
			candidate, candidateExists := requirement.OptionalValues[name]
			if candidateExists != baselineExists || candidateExists && !sameImageRoutingJSONValue(baseline, candidate) {
				return fmt.Errorf("image request must specify %s because eligible channels have different defaults", name)
			}
		}
	}
	return nil
}

func sameImageRoutingJSONValue(left, right []byte) bool {
	var leftValue any
	var rightValue any
	if err := common.Unmarshal(left, &leftValue); err != nil {
		return false
	}
	if err := common.Unmarshal(right, &rightValue); err != nil {
		return false
	}
	return reflect.DeepEqual(leftValue, rightValue)
}

func imageRoutingConfigFromChannel(channel *Channel) cachedImageRoutingConfig {
	if channel == nil || strings.TrimSpace(channel.OtherSettings) == "" {
		return cachedImageRoutingConfig{}
	}
	var otherSettings kitdto.ChannelOtherSettings
	if err := common.Unmarshal([]byte(channel.OtherSettings), &otherSettings); err != nil {
		return cachedImageRoutingConfig{configured: true}
	}
	if otherSettings.ImageRouting == nil {
		return cachedImageRoutingConfig{}
	}
	if err := otherSettings.ImageRouting.Validate(); err != nil {
		return cachedImageRoutingConfig{configured: true}
	}
	return cachedImageRoutingConfig{configured: true, config: otherSettings.ImageRouting}
}

func imageRoutingConfigSupports(state cachedImageRoutingConfig, model string, requirement *kitdto.ImageSelectionRequirement) bool {
	if requirement == nil || !state.configured {
		return true
	}
	return state.config != nil && state.config.Supports(model, *requirement)
}

func normalizeImageSelectionRequirement(requirement *kitdto.ImageSelectionRequirement) (*kitdto.ImageSelectionRequirement, error) {
	if requirement == nil {
		return nil, nil
	}
	normalized, err := requirement.Normalize()
	if err != nil {
		return nil, fmt.Errorf("invalid image selection requirement: %w", err)
	}
	return &normalized, nil
}

// filterChannelsByRequestPathAndModel restricts candidates by request path and
// model. Supported AutoDL workflow pairs are exclusive to AutoDL; AutoDL is
// excluded from every other pair. Advanced Custom channels are kept only when
// one of their configured routes matches requestPath and model.
// Caller must hold channelSyncLock (read lock). The cached slice is never mutated.
func filterChannelsByRequestPathAndModel(channels []int, requestPath string, model string) []int {
	if requestPath == "" || len(channels) == 0 {
		return channels
	}
	autoDLRequest := constant.AutoDLSupportsRequest(requestPath, model)
	if requestPath == "/v2/video_generation" && !autoDLRequest {
		return nil
	}
	filtered := make([]int, 0, len(channels))
	for _, channelId := range channels {
		channel, ok := channelsIDM[channelId]
		if !ok {
			if autoDLRequest {
				continue
			}
			// keep it so the downstream consistency error is raised as before
			filtered = append(filtered, channelId)
			continue
		}
		if autoDLRequest {
			if channel.Type == constant.ChannelTypeAutoDL {
				filtered = append(filtered, channelId)
			}
			continue
		}
		if channel.Type == constant.ChannelTypeAutoDL {
			continue
		}
		if !common.SeedanceRequestPathSupported(channel.GetBaseURL(), model, requestPath) {
			continue
		}
		if channel.Type != constant.ChannelTypeAdvancedCustom {
			filtered = append(filtered, channelId)
			continue
		}
		if config := channel2advancedCustomConfig[channelId]; config != nil && config.SupportsPathForModel(requestPath, model) {
			filtered = append(filtered, channelId)
		}
	}
	return filtered
}

func CacheGetChannel(id int) (*Channel, error) {
	if !common.MemoryCacheEnabled {
		return GetChannelById(id, true)
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	c, ok := channelsIDM[id]
	if !ok {
		return nil, fmt.Errorf("channel #%d no longer exists", id)
	}
	return c, nil
}

func CacheGetChannelInfo(id int) (*ChannelInfo, error) {
	if !common.MemoryCacheEnabled {
		channel, err := GetChannelById(id, true)
		if err != nil {
			return nil, err
		}
		return &channel.ChannelInfo, nil
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	c, ok := channelsIDM[id]
	if !ok {
		return nil, fmt.Errorf("channel #%d no longer exists", id)
	}
	return &c.ChannelInfo, nil
}

func CacheUpdateChannelStatus(id int, status int) {
	if !common.MemoryCacheEnabled {
		return
	}
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	if channel, ok := channelsIDM[id]; ok {
		channel.Status = status
	}
	if status != common.ChannelStatusEnabled {
		// delete the channel from group2model2channels
		for group, model2channels := range group2model2channels {
			for model, channels := range model2channels {
				for i, channelId := range channels {
					if channelId == id {
						// remove the channel from the slice
						group2model2channels[group][model] = append(channels[:i], channels[i+1:]...)
						break
					}
				}
			}
		}
	}
}

func CacheUpdateChannel(channel *Channel) {
	if !common.MemoryCacheEnabled {
		return
	}
	channelSyncLock.Lock()
	if channel == nil {
		channelSyncLock.Unlock()
		return
	}

	if channelsIDM == nil {
		channelsIDM = make(map[int]*Channel)
	}
	if oldChannel, ok := channelsIDM[channel.Id]; ok {
		logger.LogDebug(nil, "CacheUpdateChannel before: id=%d, name=%s, status=%d, polling_index=%d", channel.Id, channel.Name, channel.Status, oldChannel.ChannelInfo.MultiKeyPollingIndex)
	}
	channelsIDM[channel.Id] = channel
	if channel2advancedCustomConfig == nil {
		channel2advancedCustomConfig = make(map[int]*kitdto.AdvancedCustomConfig)
	}
	delete(channel2advancedCustomConfig, channel.Id)
	if channel.Type == constant.ChannelTypeAdvancedCustom {
		if config := channel.GetOtherSettings().AdvancedCustom; config != nil {
			channel2advancedCustomConfig[channel.Id] = config
		}
	}
	if channel2ImageRoutingConfig == nil {
		channel2ImageRoutingConfig = make(map[int]cachedImageRoutingConfig)
	}
	delete(channel2ImageRoutingConfig, channel.Id)
	if state := imageRoutingConfigFromChannel(channel); state.configured {
		channel2ImageRoutingConfig[channel.Id] = state
	}
	logger.LogDebug(nil, "CacheUpdateChannel after: id=%d, name=%s, status=%d, polling_index=%d", channel.Id, channel.Name, channel.Status, channel.ChannelInfo.MultiKeyPollingIndex)
	// Lock ordering: do NOT hold channelSyncLock while calling
	// InvalidatePricingCache. GetPricing acquires updatePricingLock first and then
	// channelSyncLock.RLock (via loadPricingAdvancedCustomConfigs); acquiring
	// updatePricingLock while holding channelSyncLock would be an AB-BA deadlock.
	channelSyncLock.Unlock()
	InvalidatePricingCache()
}
