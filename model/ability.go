package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/samber/lo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Ability struct {
	Group     string  `json:"group" gorm:"type:varchar(64);primaryKey;autoIncrement:false"`
	Model     string  `json:"model" gorm:"type:varchar(255);primaryKey;autoIncrement:false"`
	ChannelId int     `json:"channel_id" gorm:"primaryKey;autoIncrement:false;index"`
	Enabled   bool    `json:"enabled"`
	Priority  *int64  `json:"priority" gorm:"bigint;default:0;index"`
	Weight    uint    `json:"weight" gorm:"default:0;index"`
	Tag       *string `json:"tag" gorm:"index"`
}

type AbilityWithChannel struct {
	Ability
	ChannelType              int     `json:"channel_type"`
	ChannelModelMapping      *string `json:"-"`
	ChannelOtherSettingsJSON string  `json:"-"`
	ChannelBaseURL           string  `json:"-"`
	TaskSetting              *string `json:"-"`
	PluginSettings           *string `json:"-"`
}

func GetAllEnableAbilityWithChannels() ([]AbilityWithChannel, error) {
	return enabledPricingAbilities(nil, nil)
}

func enabledPricingAbilities(models, groups []string) ([]AbilityWithChannel, error) {
	var abilities []AbilityWithChannel
	query := DB.Table("abilities")
	if len(models) > 0 && len(models) <= 1000 {
		query = query.Where("abilities.model IN ?", models)
	}
	if len(groups) > 0 {
		query = query.Where("abilities."+commonGroupCol+" IN ?", groups)
	}
	err := query.
		// Read bindings in the same snapshot as enabled groups. A later
		// channel-cache lookup can miss a just-enabled provider.
		Select("abilities.*, channels.type as channel_type, channels.model_mapping as channel_model_mapping, channels.settings as channel_other_settings_json, channels.base_url as channel_base_url, "+
			"CASE WHEN channels.type IN (?, ?) THEN channels.setting END as task_setting, "+
			"CASE WHEN channels.type = ? THEN channels.settings END as plugin_settings",
			constant.ChannelTypeTaskPlugin, constant.ChannelTypeNewAPI, constant.ChannelTypeTaskPlugin).
		Joins("left join channels on abilities.channel_id = channels.id").
		Where("abilities.enabled = ?", true).
		Scan(&abilities).Error
	return abilities, err
}

func GetGroupEnabledModels(group string) []string {
	var models []string
	// Find distinct models
	DB.Table("abilities").Where(commonGroupCol+" = ? and enabled = ?", group, true).Distinct("model").Pluck("model", &models)
	return models
}

// PluginReadChannels retains the channel and group behind each visible
// model. A model name alone cannot establish which plugin or project owns it.
func PluginReadChannels(ctx context.Context, groups []string, pinnedID int) ([]Channel, map[int][]Ability, error) {
	if len(groups) == 0 {
		return nil, nil, nil
	}
	db := DB.WithContext(ctx)
	channels := db.Model(&Channel{}).Where("type = ? AND status = ?", constant.ChannelTypeTaskPlugin, common.ChannelStatusEnabled)
	if pinnedID != 0 {
		channels = channels.Where("id = ?", pinnedID)
	}
	var abilities []Ability
	err := db.Select("group", "model", "channel_id").
		Where(map[string]any{"group": groups, "enabled": true}).
		Where("channel_id IN (?)", channels.Select("id")).Find(&abilities).Error
	if err != nil {
		return nil, nil, err
	}
	byChannel := make(map[int][]Ability)
	var ids []int
	for _, ability := range abilities {
		// Some database collations compare group names case-insensitively.
		if !slices.Contains(groups, ability.Group) {
			continue
		}
		if _, seen := byChannel[ability.ChannelId]; !seen {
			ids = append(ids, ability.ChannelId)
		}
		byChannel[ability.ChannelId] = append(byChannel[ability.ChannelId], ability)
	}
	if len(ids) == 0 {
		return nil, nil, nil
	}
	// Load credentials only for a selected upstream, never for discovery.
	var result []Channel
	err = channels.Select("id", "type", "base_url", "setting", "settings", "group", "models", "priority", "weight").
		Where("id IN ?", ids).Find(&result).Error
	return result, byChannel, err
}

// IsModelConfiguredForGroups checks enabled and disabled channel abilities for
// the requested model and its routing name.
func IsModelConfiguredForGroups(groups []string, modelName string) (bool, error) {
	names := []string{modelName}
	if normalized := ratio_setting.RoutingMatchModelName(modelName); normalized != "" && normalized != modelName {
		names = append(names, normalized)
	}
	var ability Ability
	result := DB.Select("channel_id").Where(map[string]any{"group": groups, "model": names}).Limit(1).Find(&ability)
	return result.RowsAffected > 0, result.Error
}

func GetEnabledModels() []string {
	var models []string
	// Find distinct models
	DB.Table("abilities").Where("enabled = ?", true).Distinct("model").Pluck("model", &models)
	return models
}

func GetAllEnableAbilities() []Ability {
	var abilities []Ability
	DB.Find(&abilities, "enabled = ?", true)
	return abilities
}

func getPriority(group string, model string, retry int) (int, error) {

	var priorities []int
	err := DB.Model(&Ability{}).
		Select("DISTINCT(priority)").
		Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, model, true).
		Order("priority DESC").              // 按优先级降序排序
		Pluck("priority", &priorities).Error // Pluck用于将查询的结果直接扫描到一个切片中

	if err != nil {
		// 处理错误
		return 0, err
	}

	if len(priorities) == 0 {
		// 如果没有查询到优先级，则返回错误
		return 0, errors.New("database consistency is broken")
	}

	// 确定要使用的优先级
	var priorityToUse int
	if retry >= len(priorities) {
		// 如果重试次数大于优先级数，则使用最小的优先级
		priorityToUse = priorities[len(priorities)-1]
	} else {
		priorityToUse = priorities[retry]
	}
	return priorityToUse, nil
}

func getChannelQuery(group string, model string, retry int) (*gorm.DB, error) {
	maxPrioritySubQuery := DB.Model(&Ability{}).Select("MAX(priority)").Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, model, true)
	channelQuery := DB.Where(commonGroupCol+" = ? and model = ? and enabled = ? and priority = (?)", group, model, true, maxPrioritySubQuery)
	if retry != 0 {
		priority, err := getPriority(group, model, retry)
		if err != nil {
			return nil, err
		} else {
			channelQuery = DB.Where(commonGroupCol+" = ? and model = ? and enabled = ? and priority = ?", group, model, true, priority)
		}
	}

	return channelQuery, nil
}

func GetChannel(
	group string,
	model string,
	retry int,
	filters []dto.ChannelFilter,
) (*Channel, error) {
	requestPath := requestPathFromChannelFilters(filters)
	return GetChannelWithOptions(group, model, max(retry, 0), ChannelSelectionOptions{
		AllowCoolingFallback: true,
		RequestPath:          requestPath,
		Path:                 requestPath,
		Filters:              filters,
	})
}

func GetChannelWithOptions(group string, model string, retry int, options ChannelSelectionOptions) (*Channel, error) {
	retry = max(retry, 0)
	if options.PreferDifferentHost && len(options.AvoidChannelHosts) > 0 {
		differentHostOptions := options
		differentHostOptions.PreferDifferentHost = false
		differentHostOptions.DeferAvoidedHostFallback = false
		differentHostOptions.AllowCoolingFallback = false
		differentHostOptions.requireDifferentHost = true
		channel, err := getChannelWithOptions(group, model, 0, differentHostOptions)
		if err != nil || channel != nil || options.DeferAvoidedHostFallback {
			return channel, err
		}
	}
	fallbackOptions := options
	fallbackOptions.PreferDifferentHost = false
	fallbackOptions.DeferAvoidedHostFallback = false
	fallbackOptions.requireDifferentHost = false
	return getChannelWithOptions(group, model, retry, fallbackOptions)
}

func getChannelWithOptions(group string, model string, retry int, options ChannelSelectionOptions) (*Channel, error) {
	requestPath := options.RequestPath
	if requestPath == "" {
		requestPath = requestPathFromChannelFilters(options.Filters)
	}
	normalizedRequirement, err := normalizeImageSelectionRequirement(options.ImageRequirement)
	if err != nil {
		return nil, err
	}
	options.ImageRequirement = normalizedRequirement
	forceExplicitModelRouting := false
	if options.ImageRequirement != nil {
		forceExplicitModelRouting, err = imageRoutingAuthorityConfiguredForGroupsDB(
			options.ImageRoutingAuthorityGroups,
			model,
			requestPath,
		)
		if err != nil {
			return nil, err
		}
	}

	loadAbilities := func(targetModel string) ([]Ability, error) {
		var rows []Ability
		if err := DB.Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, targetModel, true).
			Order("priority DESC").
			Order("weight DESC").
			Find(&rows).Error; err != nil {
			return nil, err
		}
		if len(options.Filters) > 0 {
			rows = filterAbilitiesByConstraints(rows, model, options.Filters)
		}
		// Advanced Custom (type 58) channels only serve the request paths their
		// configured routes match; drop the rest before health/priority selection.
		rows = filterAbilitiesByRequestPathAndModel(rows, requestPath, model)
		return filterAbilitiesByImageRequirement(rows, model, options.ImageRequirement, forceExplicitModelRouting)
	}

	abilities, err := loadAbilities(model)
	if err != nil {
		return nil, err
	}
	// Like the memory cache, retry with the routing name (for example without
	// @ modifiers) when no channel serves the exact name.
	if normalized := ratio_setting.RoutingMatchModelName(model); len(abilities) == 0 && normalized != "" && normalized != model {
		abilities, err = loadAbilities(normalized)
		if err != nil {
			return nil, err
		}
	}

	channelHosts := make(map[int]string)
	if len(options.AvoidChannelHosts) > 0 || common.UpstreamHostCircuitMode == common.UpstreamHostCircuitModeEnforce {
		channelHosts = abilityChannelHosts(abilities, requestPath, model)
	}
	avoidedChannelIDs := make(map[int]struct{})
	for channelID, host := range channelHosts {
		if _, avoided := options.AvoidChannelHosts[host]; avoided && host != "" {
			avoidedChannelIDs[channelID] = struct{}{}
		}
	}
	availableAbilities := make([]Ability, 0, len(abilities))
	coolingAbilities := make([]Ability, 0, len(abilities))
	for _, ability := range abilities {
		if _, excluded := options.ExcludedChannelIDs[ability.ChannelId]; excluded {
			continue
		}
		if options.requireDifferentHost {
			if _, avoided := avoidedChannelIDs[ability.ChannelId]; avoided {
				continue
			}
		}
		cooldown := getChannelCooldownState(ability.ChannelId)
		if cooldown.active {
			if cooldown.allowFallback {
				coolingAbilities = append(coolingAbilities, ability)
			}
			continue
		}
		key := ChannelHealthKey{ChannelID: ability.ChannelId, Model: model, Path: options.Path}
		if !IsChannelHealthAvailable(key) {
			continue
		}
		availableAbilities = append(availableAbilities, ability)
	}
	if len(availableAbilities) == 0 && options.AllowCoolingFallback {
		availableAbilities = coolingAbilities
	}
	if len(availableAbilities) == 0 {
		return nil, nil
	}
	priorityCandidates := make([]channelPriorityCandidate, 0, len(availableAbilities))
	for _, ability := range availableAbilities {
		priority := 0
		if ability.Priority != nil {
			priority = int(*ability.Priority)
		}
		priorityCandidates = append(priorityCandidates, channelPriorityCandidate{
			channelID: ability.ChannelId,
			priority:  priority,
		})
	}
	sortedUniquePriorities, effectivePriorityRanks, priorityProbeCandidates := buildChannelPriorityRanks(priorityCandidates, model, options.Path)
	if len(sortedUniquePriorities) == 0 {
		return nil, nil
	}

	if retry >= len(sortedUniquePriorities) {
		retry = len(sortedUniquePriorities) - 1
	}
	var hostFallbackPreferred []Ability
	var hostFallbackAvoided []Ability
	channelId := 0
	for priorityIndex := retry; priorityIndex < len(sortedUniquePriorities); priorityIndex++ {
		var preferredAbilities []Ability
		var avoidedAbilities []Ability
		var blockedPreferred []Ability
		var blockedAvoided []Ability
		for _, ability := range availableAbilities {
			if effectivePriorityRanks[ability.ChannelId] != priorityIndex {
				continue
			}
			_, avoided := avoidedChannelIDs[ability.ChannelId]
			if shouldEnforceChannelHostCircuit(ability.ChannelId, channelHosts[ability.ChannelId], model, options.Path) {
				if avoided {
					blockedAvoided = append(blockedAvoided, ability)
				} else {
					blockedPreferred = append(blockedPreferred, ability)
				}
				continue
			}
			if avoided {
				avoidedAbilities = append(avoidedAbilities, ability)
			} else {
				preferredAbilities = append(preferredAbilities, ability)
			}
		}
		if len(hostFallbackPreferred) == 0 && len(hostFallbackAvoided) == 0 &&
			(len(blockedPreferred) > 0 || len(blockedAvoided) > 0) {
			hostFallbackPreferred = blockedPreferred
			hostFallbackAvoided = blockedAvoided
		}
		if len(preferredAbilities) == 0 && len(avoidedAbilities) == 0 {
			continue
		}
		selectedChannelId := selectAcquirableAbilityChannelIdWithFallback(
			preferredAbilities,
			effectiveAbilitySelectionWeights(preferredAbilities, model, options.Path),
			avoidedAbilities,
			effectiveAbilitySelectionWeights(avoidedAbilities, model, options.Path),
			model,
			options.Path,
			priorityProbeCandidates,
		)
		if selectedChannelId != 0 {
			channelId = selectedChannelId
			break
		}
	}
	if channelId == 0 && options.AllowCoolingFallback && (len(hostFallbackPreferred) > 0 || len(hostFallbackAvoided) > 0) {
		channelId = selectAcquirableAbilityChannelIdWithFallback(
			hostFallbackPreferred,
			effectiveAbilitySelectionWeights(hostFallbackPreferred, model, options.Path),
			hostFallbackAvoided,
			effectiveAbilitySelectionWeights(hostFallbackAvoided, model, options.Path),
			model,
			options.Path,
			priorityProbeCandidates,
		)
	}
	if channelId == 0 {
		return nil, nil
	}

	channel := Channel{}
	err = DB.First(&channel, "id = ?", channelId).Error
	return &channel, err
}

func filterAbilitiesByImageRequirement(abilities []Ability, model string, requirement *kitdto.ImageSelectionRequirement, forceExplicitModelRouting bool) ([]Ability, error) {
	if requirement == nil || len(abilities) == 0 {
		return abilities, nil
	}
	common.OptionRuntimeRWMutex.RLock()
	defer common.OptionRuntimeRWMutex.RUnlock()
	channelIDs := make([]int, 0, len(abilities))
	seen := make(map[int]struct{}, len(abilities))
	for _, ability := range abilities {
		if _, exists := seen[ability.ChannelId]; exists {
			continue
		}
		seen[ability.ChannelId] = struct{}{}
		channelIDs = append(channelIDs, ability.ChannelId)
	}

	var channels []Channel
	if err := DB.Select("id", "settings").Where("id IN ?", channelIDs).Find(&channels).Error; err != nil {
		return nil, err
	}
	channelByID := make(map[int]*Channel, len(channels))
	explicitModelRouting := forceExplicitModelRouting
	for i := range channels {
		channelByID[channels[i].Id] = &channels[i]
		if explicitModelRouting {
			continue
		}
		state := imageRoutingConfigFromChannel(&channels[i])
		if state.configured && state.config == nil {
			explicitModelRouting = true
		} else if state.config != nil {
			if _, ok := state.config.ProfileForModel(model); ok {
				explicitModelRouting = true
			}
		}
	}
	filtered := make([]Ability, 0, len(abilities))
	resolvedRequirements := make([]kitdto.ImageSelectionRequirement, 0, len(abilities))
	for _, ability := range abilities {
		channel, exists := channelByID[ability.ChannelId]
		if !exists {
			continue
		}
		state := imageRoutingConfigFromChannel(channel)
		if state.configured && imageRoutingConfigSupports(state, model, requirement) {
			profile, _ := state.config.ProfileForModel(model)
			resolved, err := profile.ApplyDefaults(*requirement)
			if err != nil {
				return nil, err
			}
			if !imageRoutingProfileHasResolutionPrice(model, profile, resolved) {
				continue
			}
			filtered = append(filtered, ability)
			resolvedRequirements = append(resolvedRequirements, resolved)
			continue
		}
		if !state.configured && !explicitModelRouting {
			filtered = append(filtered, ability)
		}
	}
	if err := validateImageRoutingDefaultConsistency(*requirement, resolvedRequirements); err != nil {
		return nil, err
	}
	return filtered, nil
}

func imageRoutingAuthorityConfiguredForGroupsDB(groups []string, model string, requestPath string) (bool, error) {
	if len(groups) == 0 {
		return false, nil
	}
	models := []string{model}
	if normalizedModel := ratio_setting.RoutingMatchModelName(model); normalizedModel != "" && normalizedModel != model {
		models = append(models, normalizedModel)
	}
	var abilities []Ability
	if err := DB.Where(commonGroupCol+" IN ? AND model IN ? AND enabled = ?", groups, models, true).
		Find(&abilities).Error; err != nil {
		return false, err
	}
	abilities = filterAbilitiesByRequestPathAndModel(abilities, requestPath, model)
	if len(abilities) == 0 {
		return false, nil
	}
	channelIDs := make([]int, 0, len(abilities))
	seen := make(map[int]struct{}, len(abilities))
	for _, ability := range abilities {
		if _, ok := seen[ability.ChannelId]; ok {
			continue
		}
		seen[ability.ChannelId] = struct{}{}
		channelIDs = append(channelIDs, ability.ChannelId)
	}
	var channels []Channel
	if err := DB.Select("id", "settings").Where("id IN ?", channelIDs).Find(&channels).Error; err != nil {
		return false, err
	}
	for i := range channels {
		state := imageRoutingConfigFromChannel(&channels[i])
		if !state.configured {
			continue
		}
		if state.config == nil {
			return true, nil
		}
		if _, ok := state.config.ProfileForModel(model); ok {
			return true, nil
		}
	}
	return false, nil
}

func effectiveAbilitySelectionWeights(abilities []Ability, model string, path string) []int {
	weights := make([]int, len(abilities))
	for i, ability := range abilities {
		baseWeight := int(ability.Weight) + 10
		weights[i] = EffectiveSelectionWeight(baseWeight, ChannelHealthKey{ChannelID: ability.ChannelId, Model: model, Path: path})
	}
	return weights
}

func selectAcquirableAbilityChannelIdWithFallback(preferred []Ability, preferredWeights []int, fallback []Ability, fallbackWeights []int, model string, path string, priorityProbeCandidates map[int]bool) int {
	if len(preferred) > 0 {
		if channelID := selectAcquirableAbilityChannelId(preferred, preferredWeights, model, path, priorityProbeCandidates); channelID != 0 {
			return channelID
		}
	}
	return selectAcquirableAbilityChannelId(fallback, fallbackWeights, model, path, priorityProbeCandidates)
}

func abilityChannelHosts(abilities []Ability, requestPath string, model string) map[int]string {
	if len(abilities) == 0 {
		return nil
	}
	channelIDs := make([]int, 0, len(abilities))
	seen := make(map[int]struct{}, len(abilities))
	for _, ability := range abilities {
		if _, ok := seen[ability.ChannelId]; ok {
			continue
		}
		seen[ability.ChannelId] = struct{}{}
		channelIDs = append(channelIDs, ability.ChannelId)
	}

	var channels []Channel
	if err := DB.Select("id", "type", "base_url", "settings").Where("id IN ?", channelIDs).Find(&channels).Error; err != nil {
		common.SysError(fmt.Sprintf("failed to resolve channel hosts for routing: %v", err))
		return nil
	}
	hosts := make(map[int]string, len(channels))
	for i := range channels {
		var config *kitdto.AdvancedCustomConfig
		if channels[i].Type == constant.ChannelTypeAdvancedCustom {
			settings, err := channels[i].parseOtherSettings()
			if err != nil {
				common.SysLog(fmt.Sprintf("failed to parse retry host settings: channel_id=%d, error=%v", channels[i].Id, err))
			} else {
				config = settings.AdvancedCustom
			}
		}
		host := channelRetryHost(&channels[i], config, requestPath, model)
		if host != "" {
			hosts[channels[i].Id] = host
		}
	}
	return hosts
}

func avoidedHostChannelIDs(abilities []Ability, avoidHosts map[string]struct{}, requestPath string, model string) map[int]struct{} {
	if len(avoidHosts) == 0 {
		return nil
	}
	avoided := make(map[int]struct{})
	for channelID, host := range abilityChannelHosts(abilities, requestPath, model) {
		if _, ok := avoidHosts[host]; ok && host != "" {
			avoided[channelID] = struct{}{}
		}
	}
	return avoided
}

// selectAcquirableAbilityChannelId picks a weighted-random starting
// candidate, then tries every candidate exactly once, wrapping around from
// that start point, until one successfully acquires its health lease. This
// ensures a lost half-open probe race on the initial pick still falls back
// to other available candidates instead of failing outright. Returns 0 if
// none can be acquired.
func selectAcquirableAbilityChannelId(candidates []Ability, weights []int, model string, path string, priorityProbeCandidates map[int]bool) int {
	totalWeight := 0
	for _, w := range weights {
		totalWeight += w
	}
	if totalWeight <= 0 {
		return 0
	}

	startIdx := 0
	cumulative := 0
	randomWeight := common.GetRandomInt(totalWeight)
	for i, w := range weights {
		cumulative += w
		if randomWeight < cumulative {
			startIdx = i
			break
		}
	}

	for offset := 0; offset < len(candidates); offset++ {
		idx := (startIdx + offset) % len(candidates)
		ability := candidates[idx]
		key := ChannelHealthKey{ChannelID: ability.ChannelId, Model: model, Path: path}
		if priorityProbeCandidates[ability.ChannelId] {
			if AcquireChannelPriorityProbe(key) {
				return ability.ChannelId
			}
			continue
		}
		if AcquireChannelHealth(key) {
			return ability.ChannelId
		}
	}
	return 0
}

// filterAbilitiesByConstraints applies the same ChannelSatisfiesFilters
// predicate used by the memory-cache path. A failed channel lookup fails
// closed when a task-plugin identity is required and fails open otherwise.
func filterAbilitiesByConstraints(abilities []Ability, modelName string, filters []dto.ChannelFilter) []Ability {
	if len(abilities) == 0 {
		return nil
	}

	channelIds := make([]int, 0, len(abilities))
	seen := make(map[int]struct{}, len(abilities))
	for _, ability := range abilities {
		if _, ok := seen[ability.ChannelId]; ok {
			continue
		}
		seen[ability.ChannelId] = struct{}{}
		channelIds = append(channelIds, ability.ChannelId)
	}

	var channels []*Channel
	if err := DB.Where("id IN ?", channelIds).Find(&channels).Error; err != nil {
		if identityFilterRequiresKey(filters) {
			return nil
		}
		return abilities
	}

	channelsByID := make(map[int]*Channel, len(channels))
	for _, channel := range channels {
		channelsByID[channel.Id] = channel
	}

	filtered := make([]Ability, 0, len(abilities))
	for _, ability := range abilities {
		channel := channelsByID[ability.ChannelId]
		if ok, _ := ChannelSatisfiesFilters(channel, modelName, filters); ok {
			filtered = append(filtered, ability)
		}
	}
	return filtered
}

// filterAbilitiesByRequestPathAndModel restricts candidates by request path and
// model for the DB (non-memory-cache) selection path. Supported AutoDL workflow
// pairs are exclusive to AutoDL; AutoDL is excluded from every other pair.
// Advanced Custom channels are kept only when one of their routes matches.
func filterAbilitiesByRequestPathAndModel(abilities []Ability, requestPath string, model string) []Ability {
	if requestPath == "" || len(abilities) == 0 {
		return abilities
	}

	channelIds := make([]int, 0, len(abilities))
	seen := make(map[int]struct{}, len(abilities))
	for _, ability := range abilities {
		if _, ok := seen[ability.ChannelId]; ok {
			continue
		}
		seen[ability.ChannelId] = struct{}{}
		channelIds = append(channelIds, ability.ChannelId)
	}

	var channels []*Channel
	autoDLRequest := constant.AutoDLSupportsRequest(requestPath, model)
	if requestPath == "/v2/video_generation" && !autoDLRequest {
		return nil
	}
	if err := DB.Where("id IN ?", channelIds).Find(&channels).Error; err != nil {
		if autoDLRequest {
			common.SysError(fmt.Sprintf("failed to resolve AutoDL channel types for workflow routing: %v", err))
			return nil
		}
		// Existing routes retain their historical availability-first fallback.
		return abilities
	}

	channelsByID := make(map[int]*Channel, len(channels))
	for _, channel := range channels {
		channelsByID[channel.Id] = channel
	}

	filtered := make([]Ability, 0, len(abilities))
	for _, ability := range abilities {
		channel, ok := channelsByID[ability.ChannelId]
		if !ok {
			if autoDLRequest {
				continue
			}
			// Preserve the candidate so the downstream consistency check reports it.
			filtered = append(filtered, ability)
			continue
		}
		if autoDLRequest {
			if channel.Type == constant.ChannelTypeAutoDL {
				filtered = append(filtered, ability)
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
			filtered = append(filtered, ability)
			continue
		}
		if config := channel.GetOtherSettings().AdvancedCustom; config != nil && config.SupportsPathForModel(requestPath, model) {
			filtered = append(filtered, ability)
		}
	}
	return filtered
}

func identityFilterRequiresKey(filters []dto.ChannelFilter) bool {
	for _, filter := range filters {
		if filter.Kind == dto.FilterTaskPluginIdentity && filter.TaskPluginKey != "" {
			return true
		}
	}
	return false
}

func (channel *Channel) AddAbilities(tx *gorm.DB) error {
	models_ := strings.Split(channel.Models, ",")
	groups_ := strings.Split(channel.Group, ",")
	abilitySet := make(map[string]struct{})
	abilities := make([]Ability, 0, len(models_))
	for _, model := range models_ {
		for _, group := range groups_ {
			key := group + "|" + model
			if _, exists := abilitySet[key]; exists {
				continue
			}
			abilitySet[key] = struct{}{}
			ability := Ability{
				Group:     group,
				Model:     model,
				ChannelId: channel.Id,
				Enabled:   channel.Status == common.ChannelStatusEnabled,
				Priority:  channel.Priority,
				Weight:    uint(channel.GetWeight()),
				Tag:       channel.Tag,
			}
			abilities = append(abilities, ability)
		}
	}
	if len(abilities) == 0 {
		return nil
	}
	// choose DB or provided tx
	useDB := DB
	if tx != nil {
		useDB = tx
	}
	for _, chunk := range lo.Chunk(abilities, 50) {
		err := useDB.Clauses(clause.OnConflict{DoNothing: true}).Create(&chunk).Error
		if err != nil {
			return err
		}
	}
	return nil
}

func (channel *Channel) DeleteAbilities() error {
	return DB.Where("channel_id = ?", channel.Id).Delete(&Ability{}).Error
}

// UpdateAbilities updates abilities of this channel.
// Make sure the channel is completed before calling this function.
func (channel *Channel) UpdateAbilities(tx *gorm.DB) error {
	isNewTx := false
	// 如果没有传入事务，创建新的事务
	if tx == nil {
		tx = DB.Begin()
		if tx.Error != nil {
			return tx.Error
		}
		isNewTx = true
		defer func() {
			if r := recover(); r != nil {
				tx.Rollback()
			}
		}()
	}

	// First delete all abilities of this channel
	err := tx.Where("channel_id = ?", channel.Id).Delete(&Ability{}).Error
	if err != nil {
		if isNewTx {
			tx.Rollback()
		}
		return err
	}

	// Then add new abilities
	models_ := channel.GetModels()
	groups_ := strings.Split(channel.Group, ",")
	abilitySet := make(map[string]struct{})
	abilities := make([]Ability, 0, len(models_))
	for _, model := range models_ {
		for _, group := range groups_ {
			key := group + "|" + model
			if _, exists := abilitySet[key]; exists {
				continue
			}
			abilitySet[key] = struct{}{}
			ability := Ability{
				Group:     group,
				Model:     model,
				ChannelId: channel.Id,
				Enabled:   channel.Status == common.ChannelStatusEnabled,
				Priority:  channel.Priority,
				Weight:    uint(channel.GetWeight()),
				Tag:       channel.Tag,
			}
			abilities = append(abilities, ability)
		}
	}

	if len(abilities) > 0 {
		for _, chunk := range lo.Chunk(abilities, 50) {
			err = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&chunk).Error
			if err != nil {
				if isNewTx {
					tx.Rollback()
				}
				return err
			}
		}
	}

	// 如果是新创建的事务，需要提交
	if isNewTx {
		return tx.Commit().Error
	}

	return nil
}

func UpdateAbilityStatus(channelId int, status bool) error {
	return DB.Model(&Ability{}).Where("channel_id = ?", channelId).Select("enabled").Update("enabled", status).Error
}

func UpdateAbilityStatusByTag(tag string, status bool) error {
	return DB.Model(&Ability{}).Where("tag = ?", tag).Select("enabled").Update("enabled", status).Error
}

func UpdateAbilityByTag(tag string, newTag *string, priority *int64, weight *uint) error {
	ability := Ability{}
	if newTag != nil {
		ability.Tag = newTag
	}
	if priority != nil {
		ability.Priority = priority
	}
	if weight != nil {
		ability.Weight = *weight
	}
	return DB.Model(&Ability{}).Where("tag = ?", tag).Updates(ability).Error
}

var fixLock = sync.Mutex{}

func FixAbility() (int, int, error) {
	lock := fixLock.TryLock()
	if !lock {
		return 0, 0, common.NewMessage("A repair task is already running. Please try again later")
	}
	defer fixLock.Unlock()

	// truncate abilities table
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		err := DB.Exec("DELETE FROM abilities").Error
		if err != nil {
			common.SysLog(common.LogText("Delete abilities failed: %s", err.Error()))
			return 0, 0, err
		}
	} else {
		err := DB.Exec("TRUNCATE TABLE abilities").Error
		if err != nil {
			common.SysLog(common.LogText("Truncate abilities failed: %s", err.Error()))
			return 0, 0, err
		}
	}
	var channels []*Channel
	// Find all channels
	err := DB.Model(&Channel{}).Find(&channels).Error
	if err != nil {
		return 0, 0, err
	}
	if len(channels) == 0 {
		return 0, 0, nil
	}
	successCount := 0
	failCount := 0
	for _, chunk := range lo.Chunk(channels, 50) {
		ids := lo.Map(chunk, func(c *Channel, _ int) int { return c.Id })
		// Delete all abilities of this channel
		err = DB.Where("channel_id IN ?", ids).Delete(&Ability{}).Error
		if err != nil {
			common.SysLog(common.LogText("Delete abilities failed: %s", err.Error()))
			failCount += len(chunk)
			continue
		}
		// Then add new abilities
		for _, channel := range chunk {
			err = channel.AddAbilities(nil)
			if err != nil {
				common.SysLog(common.LogText("Add abilities for channel %d failed: %s", channel.Id, err.Error()))
				failCount++
			} else {
				successCount++
			}
		}
	}
	InitChannelCache()
	BumpSyncTopic(SyncTopicChannels)
	return successCount, failCount, nil
}
