package controller

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/console_setting"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/request_plugin_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"

	"github.com/gin-gonic/gin"
)

var completionRatioMetaOptionKeys = []string{
	"ModelPrice",
	"ImageResolutionPrice",
	"ModelRatio",
	"CompletionRatio",
	"CacheRatio",
	"CreateCacheRatio",
	"ImageRatio",
	"AudioRatio",
	"AudioCompletionRatio",
}

func isPaymentComplianceOptionKey(key string) bool {
	return strings.HasPrefix(key, "payment_setting.compliance_")
}

func isPositiveOptionValue(value string) bool {
	intValue, err := strconv.Atoi(strings.TrimSpace(value))
	if err == nil {
		return intValue > 0
	}
	floatValue, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	return err == nil && floatValue > 0
}

func collectModelNamesFromOptionValue(raw string, modelNames map[string]struct{}) {
	if strings.TrimSpace(raw) == "" {
		return
	}

	var parsed map[string]any
	if err := common.UnmarshalJsonStr(raw, &parsed); err != nil {
		return
	}

	for modelName := range parsed {
		modelNames[modelName] = struct{}{}
	}
}

func buildCompletionRatioMetaValue(optionValues map[string]string) string {
	modelNames := make(map[string]struct{})
	for _, key := range completionRatioMetaOptionKeys {
		collectModelNamesFromOptionValue(optionValues[key], modelNames)
	}

	meta := make(map[string]ratio_setting.CompletionRatioInfo, len(modelNames))
	for modelName := range modelNames {
		meta[modelName] = ratio_setting.GetCompletionRatioInfo(modelName)
	}

	jsonBytes, err := common.Marshal(meta)
	if err != nil {
		return "{}"
	}
	return string(jsonBytes)
}

func GetOptions(c *gin.Context) {
	var options []*model.Option
	optionValues := make(map[string]string)
	common.OptionRuntimeRWMutex.RLock()
	defer common.OptionRuntimeRWMutex.RUnlock()
	common.OptionMapRWMutex.Lock()
	for k, v := range common.OptionMap {
		if k == "theme.frontend" || k == "billing_setting.billing_mode" || k == "billing_setting.billing_expr" || k == "ResendKeyConfigured" {
			continue
		}
		value := common.Interface2String(v)
		isSensitiveKey := strings.HasSuffix(k, "Token") ||
			strings.HasSuffix(k, "Secret") ||
			strings.HasSuffix(k, "Key") ||
			strings.HasSuffix(k, "secret") ||
			strings.HasSuffix(k, "api_key") ||
			strings.HasSuffix(k, "private_key")
		if isSensitiveKey {
			continue
		}
		options = append(options, &model.Option{
			Key:   k,
			Value: value,
		})
		if slices.Contains(completionRatioMetaOptionKeys, k) {
			optionValues[k] = value
		}
	}
	options = append(options, &model.Option{
		Key: "ResendKeyConfigured", Value: strconv.FormatBool(strings.TrimSpace(common.OptionMap["ResendApiKey"]) != ""),
	})
	common.OptionMapRWMutex.Unlock()
	// Display the same effective expressions used by pricing and settlement,
	// including built-in defaults absent from persisted administrator options.
	for key, values := range map[string]map[string]string{
		"billing_setting.billing_mode": billing_setting.GetBillingModeCopy(),
		"billing_setting.billing_expr": billing_setting.GetBillingExprCopy(),
	} {
		encoded, err := common.Marshal(values)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": err.Error()})
			return
		}
		options = append(options, &model.Option{Key: key, Value: string(encoded)})
	}
	options = append(options, &model.Option{
		Key:   "CompletionRatioMeta",
		Value: buildCompletionRatioMetaValue(optionValues),
	})
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    options,
	})
}

type OptionUpdateRequest struct {
	Key           string  `json:"key"`
	Value         any     `json:"value"`
	ExpectedValue *string `json:"expected_value,omitempty"`
}

type OptionBatchUpdateRequest struct {
	Updates []OptionUpdateRequest `json:"updates"`
}

var atomicOptionUpdateKeys = map[string]struct{}{
	"ModelPrice":                   {},
	"ImageResolutionPrice":         {},
	"ModelRatio":                   {},
	"CacheRatio":                   {},
	"CreateCacheRatio":             {},
	"CompletionRatio":              {},
	"ImageRatio":                   {},
	"AudioRatio":                   {},
	"AudioCompletionRatio":         {},
	"ExposeRatioEnabled":           {},
	"billing_setting.billing_mode": {},
	"billing_setting.billing_expr": {},
	"GroupRatio":                   {},
	"TopupGroupRatio":              {},
	"UserUsableGroups":             {},
	"GroupGroupRatio":              {},
	"AutoGroups":                   {},
	"DefaultUseAutoGroup":          {},
	"group_ratio_setting.group_special_usable_group": {},
}

func optionValueString(value any) string {
	switch typed := value.(type) {
	case bool:
		return common.Interface2String(typed)
	case float64:
		return common.Interface2String(typed)
	case int:
		return common.Interface2String(typed)
	default:
		return fmt.Sprintf("%v", value)
	}
}

func validateFloatMapJSONString(value string) error {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parsed := make(map[string]float64)
	return common.UnmarshalJsonStr(value, &parsed)
}

func validateAtomicOptionUpdates(values map[string]string) error {
	for key, value := range values {
		if _, ok := atomicOptionUpdateKeys[key]; !ok {
			return fmt.Errorf("option %q does not support atomic batch updates", key)
		}
		switch key {
		case "ImageResolutionPrice":
			if err := ratio_setting.ValidateImageResolutionPriceJSONString(value); err != nil {
				return fmt.Errorf("invalid ImageResolutionPrice: %w", err)
			}
		case "GroupRatio":
			if err := ratio_setting.CheckGroupRatio(value); err != nil {
				return fmt.Errorf("invalid GroupRatio: %w", err)
			}
		case "ModelPrice", "ModelRatio", "CacheRatio", "CreateCacheRatio", "CompletionRatio",
			"ImageRatio", "AudioRatio", "AudioCompletionRatio", "TopupGroupRatio":
			parsed := make(map[string]float64)
			if err := common.UnmarshalJsonStr(value, &parsed); err != nil {
				return fmt.Errorf("invalid %s: %w", key, err)
			}
		case "GroupGroupRatio":
			parsed := make(map[string]map[string]float64)
			if err := common.UnmarshalJsonStr(value, &parsed); err != nil {
				return fmt.Errorf("invalid GroupGroupRatio: %w", err)
			}
		case "UserUsableGroups":
			parsed := make(map[string]string)
			if err := common.UnmarshalJsonStr(value, &parsed); err != nil {
				return fmt.Errorf("invalid UserUsableGroups: %w", err)
			}
		case "group_ratio_setting.group_special_usable_group":
			parsed := make(map[string]map[string]string)
			if err := common.UnmarshalJsonStr(value, &parsed); err != nil {
				return fmt.Errorf("invalid group special usable group: %w", err)
			}
		case "AutoGroups":
			var parsed []string
			if err := common.UnmarshalJsonStr(value, &parsed); err != nil {
				return fmt.Errorf("invalid AutoGroups: %w", err)
			}
		case "ExposeRatioEnabled", "DefaultUseAutoGroup":
			if value != "true" && value != "false" {
				return fmt.Errorf("invalid %s: expected true or false", key)
			}
		case "billing_setting.billing_mode":
			modes := make(map[string]string)
			if err := common.UnmarshalJsonStr(value, &modes); err != nil {
				return fmt.Errorf("invalid billing mode: %w", err)
			}
			for modelName, mode := range modes {
				if mode != billing_setting.BillingModeRatio && mode != billing_setting.BillingModeTieredExpr {
					return fmt.Errorf("invalid billing mode %q for model %q", mode, modelName)
				}
			}
		case "billing_setting.billing_expr":
			expressions := make(map[string]string)
			if err := common.UnmarshalJsonStr(value, &expressions); err != nil {
				return fmt.Errorf("invalid billing expression map: %w", err)
			}
			for modelName, expression := range expressions {
				if strings.TrimSpace(expression) == "" {
					return fmt.Errorf("billing expression for model %q is empty", modelName)
				}
				if err := billing_setting.SmokeTestExpr(expression); err != nil {
					return fmt.Errorf("invalid billing expression for model %q: %w", modelName, err)
				}
			}
		}
	}

	modeValue, hasModes := values["billing_setting.billing_mode"]
	expressionValue, hasExpressions := values["billing_setting.billing_expr"]
	if !hasModes && !hasExpressions {
		return nil
	}
	if hasModes != hasExpressions {
		return fmt.Errorf("billing mode and billing expression must be updated together")
	}
	common.OptionRuntimeRWMutex.RLock()
	defer common.OptionRuntimeRWMutex.RUnlock()
	modes := billing_setting.GetBillingModeCopy()
	if hasModes {
		modes = make(map[string]string)
		if err := common.UnmarshalJsonStr(modeValue, &modes); err != nil {
			return err
		}
	}
	expressions := billing_setting.GetBillingExprCopy()
	if hasExpressions {
		expressions = make(map[string]string)
		if err := common.UnmarshalJsonStr(expressionValue, &expressions); err != nil {
			return err
		}
	}
	for modelName, mode := range modes {
		if mode == billing_setting.BillingModeTieredExpr && strings.TrimSpace(expressions[modelName]) == "" {
			return fmt.Errorf("tiered_expr billing for model %q requires an expression", modelName)
		}
	}
	return nil
}

func parseAtomicOptionUpdates(updates []OptionUpdateRequest, requireUpdates bool) (map[string]string, map[string]string, []string, error) {
	if len(updates) == 0 {
		if requireUpdates {
			return nil, nil, nil, fmt.Errorf("无效的批量参数")
		}
		return map[string]string{}, map[string]string{}, nil, nil
	}
	if len(updates) > 64 {
		return nil, nil, nil, fmt.Errorf("无效的批量参数")
	}

	values := make(map[string]string, len(updates))
	expectedValues := make(map[string]string, len(updates))
	keys := make([]string, 0, len(updates))
	for _, update := range updates {
		key := strings.TrimSpace(update.Key)
		if key == "" || key != update.Key {
			return nil, nil, nil, fmt.Errorf("无效的配置项名称")
		}
		if _, exists := values[key]; exists {
			return nil, nil, nil, fmt.Errorf("批量配置项不能重复")
		}
		values[key] = optionValueString(update.Value)
		if update.ExpectedValue != nil {
			expectedValues[key] = *update.ExpectedValue
		}
		keys = append(keys, key)
	}
	if err := validateAtomicOptionUpdates(values); err != nil {
		return nil, nil, nil, err
	}
	return values, expectedValues, keys, nil
}

func UpdateOptionsBatch(c *gin.Context) {
	var request OptionBatchUpdateRequest
	if err := common.DecodeJson(c.Request.Body, &request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "无效的批量参数"})
		return
	}
	values, expectedValues, keys, err := parseAtomicOptionUpdates(request.Updates, true)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": err.Error()})
		return
	}
	if err := model.UpdateAtomicOptionsBulk(values, expectedValues); err != nil {
		if errors.Is(err, model.ErrOptionUpdateConflict) {
			c.JSON(http.StatusConflict, gin.H{"success": false, "message": "配置已被其他管理员修改，请刷新后重试"})
			return
		}
		common.ApiError(c, err)
		return
	}
	recordManageAudit(c, "option.update_batch", map[string]interface{}{"keys": strings.Join(keys, ", ")})
	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
}

func UpdatePasskeyDomains(c *gin.Context) {
	var request struct {
		RPID                *string `json:"rp_id"`
		LegacyRPIDs         *string `json:"legacy_rp_ids"`
		Origins             *string `json:"origins"`
		Preview             bool    `json:"preview"`
		RemovalConfirmation string  `json:"removal_confirmation"`
	}
	if err := common.DecodeJson(c.Request.Body, &request); err != nil || request.RPID == nil || request.LegacyRPIDs == nil || request.Origins == nil {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	change, err := model.UpdatePasskeyDomainOptions(map[string]string{
		"passkey.rp_id": *request.RPID, "passkey.legacy_rp_ids": *request.LegacyRPIDs, "passkey.origins": *request.Origins,
	}, request.Preview, request.RemovalConfirmation)
	if err != nil {
		writePasskeyDomainSettingsError(c, err)
		if !request.Preview {
			recordPasskeyDomainAudit(c, change, request.RemovalConfirmation != "", err)
		}
		return
	}
	if !request.Preview {
		recordPasskeyDomainAudit(c, change, request.RemovalConfirmation != "", nil)
	}
	common.ApiSuccess(c, change)
}

func writePasskeyDomainSettingsError(c *gin.Context, err error) {
	var removal *model.PasskeyDomainRemovalError
	if errors.As(err, &removal) {
		common.ApiErrorStatus(c, http.StatusConflict, common.NewMessage("Review the affected Passkeys and confirm the domain removal. If the settings or impact have changed, confirmation is required again."), gin.H{
			"code": "PASSKEY_RP_ID_REMOVAL_CONFIRMATION_REQUIRED",
			"data": removal.Change,
		})
		return
	}
	if errors.Is(err, system_setting.ErrPasskeyRPIDInvalid) {
		writeSecurityOperationError(c, err)
		return
	}
	common.ApiError(c, err)
}

func UpdateOption(c *gin.Context) {
	var option OptionUpdateRequest
	err := common.DecodeJson(c.Request.Body, &option)
	if err != nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Invalid parameters"))
		return
	}
	option.Value = optionValueString(option.Value)
	switch option.Key {
	case "QuotaForInviter", "QuotaForInvitee":
		if isPositiveOptionValue(option.Value.(string)) && !operation_setting.IsPaymentComplianceConfirmed() {
			common.ApiErrorT(c, "Payment, redemption, subscription, and invitation reward features are disabled. The administrator must confirm compliance terms before enabling them.")
			return
		}
	default:
		if isPaymentComplianceOptionKey(option.Key) {
			common.ApiErrorT(c, "Compliance confirmation fields cannot be changed through the general settings API")
			return
		}
		// The request plugin API validates each instance config.
		if option.Key == request_plugin_setting.InstancesOption {
			common.ApiErrorT(c, "Request plugin instances cannot be changed through the general settings API")
			return
		}
	}
	if option.Key == "TaskPublicAddress" && option.Value.(string) != "" {
		if err := service.ValidateTaskArtifactBaseURL(option.Value.(string)); err != nil {
			common.ApiError(c, err)
			return
		}
	}
	switch option.Key {
	case "GitHubOAuthEnabled":
		if option.Value == "true" && common.GitHubClientId == "" {
			common.ApiErrorT(c, "Cannot enable {{provider}}. Enter the {{provider}} Client ID and Client Secret first.", map[string]any{"provider": "GitHub OAuth"})
			return
		}
	case "discord.enabled":
		if option.Value == "true" && system_setting.GetDiscordSettings().ClientId == "" {
			common.ApiErrorT(c, "Cannot enable {{provider}}. Enter the {{provider}} Client ID and Client Secret first.", map[string]any{"provider": "Discord OAuth"})
			return
		}
	case "oidc.enabled":
		if option.Value == "true" && system_setting.GetOIDCSettings().ClientId == "" {
			common.ApiErrorT(c, "Cannot enable {{provider}}. Enter the {{provider}} Client ID and Client Secret first.", map[string]any{"provider": "OIDC"})
			return
		}
	case "LinuxDOOAuthEnabled":
		if option.Value == "true" && common.LinuxDOClientId == "" {
			common.ApiErrorT(c, "Cannot enable {{provider}}. Enter the {{provider}} Client ID and Client Secret first.", map[string]any{"provider": "LinuxDO OAuth"})
			return
		}
	case "EmailDomainRestrictionEnabled":
		if option.Value == "true" && len(common.EmailDomainWhitelist) == 0 {
			common.ApiErrorT(c, "Cannot enable the email domain restriction. Enter the allowed email domains first.")
			return
		}
	case "WeChatAuthEnabled":
		if option.Value == "true" && common.WeChatServerAddress == "" {
			common.ApiErrorT(c, "Cannot enable WeChat login. Enter the WeChat login settings first.")
			return
		}
	case "TurnstileCheckEnabled":
		if option.Value == "true" && common.TurnstileSiteKey == "" {
			common.ApiErrorT(c, "Cannot enable Turnstile verification. Enter the Turnstile settings first.")
			return
		}
	case "TelegramOAuthEnabled":
		if option.Value == "true" && !system_setting.GetTelegramSettings().IsConfigured() {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"code":    "TELEGRAM_OAUTH_NOT_CONFIGURED",
				"message": "Telegram OAuth is not configured or enabled. Please contact your administrator.",
			})
			return
		}
	case "theme.frontend":
		if option.Value != "default" {
			common.ApiErrorT(c, "The Classic frontend has been removed. The theme can only be set to default")
			return
		}
	case "GroupRatio":
		err = ratio_setting.CheckGroupRatio(option.Value.(string))
		if err != nil {
			common.ApiError(c, err)
			return
		}
	case "gemini.safety_settings":
		err = model_setting.ValidateGeminiSafetySettings(option.Value.(string))
		if err != nil {
			common.ApiError(c, err)
			return
		}
	case "claude.default_max_tokens":
		err = model_setting.ValidateClaudeDefaultMaxTokens(option.Value.(string))
		if err != nil {
			common.ApiError(c, err)
			return
		}
	case operation_setting.ToolPriceOptionKey:
		err = operation_setting.ValidateToolPricesJSON(option.Value.(string))
		if err != nil {
			common.ApiError(c, err)
			return
		}
	case "ImageRatio":
		err = validateFloatMapJSONString(option.Value.(string))
		if err != nil {
			common.ApiErrorT(c, "Failed to set the image ratio: {{error}}", map[string]any{"error": err.Error()})
			return
		}
	case "ImageResolutionPrice":
		err = ratio_setting.ValidateImageResolutionPriceJSONString(option.Value.(string))
		if err != nil {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": "图片分辨率价格设置失败: " + err.Error(),
			})
			return
		}
	case "AudioRatio":
		err = validateFloatMapJSONString(option.Value.(string))
		if err != nil {
			common.ApiErrorT(c, "Failed to set the audio ratio: {{error}}", map[string]any{"error": err.Error()})
			return
		}
	case "AudioCompletionRatio":
		err = validateFloatMapJSONString(option.Value.(string))
		if err != nil {
			common.ApiErrorT(c, "Failed to set the audio completion ratio: {{error}}", map[string]any{"error": err.Error()})
			return
		}
	case "CreateCacheRatio":
		err = validateFloatMapJSONString(option.Value.(string))
		if err != nil {
			common.ApiErrorT(c, "Failed to set the cache creation ratio: {{error}}", map[string]any{"error": err.Error()})
			return
		}
	case "ModelRequestRateLimitGroup":
		err = setting.CheckModelRequestRateLimitGroup(option.Value.(string))
		if err != nil {
			common.ApiError(c, err)
			return
		}
	case "AutomaticDisableStatusCodes":
		_, err = operation_setting.ParseHTTPStatusCodeRanges(option.Value.(string))
		if err != nil {
			common.ApiError(c, err)
			return
		}
	case "AutomaticRetryStatusCodes":
		_, err = operation_setting.ParseHTTPStatusCodeRanges(option.Value.(string))
		if err != nil {
			common.ApiError(c, err)
			return
		}
	case "billing_setting.billing_expr":
		expressions := make(map[string]string)
		if err = common.UnmarshalJsonStr(option.Value.(string), &expressions); err != nil {
			common.ApiErrorT(c, "Billing expressions must be a JSON object mapping models to expressions: {{error}}", map[string]any{"error": err.Error()})
			return
		}
		models := make([]string, 0, len(expressions))
		for modelName := range expressions {
			models = append(models, modelName)
		}
		sort.Strings(models)
		storedVariants := billing_setting.GetPluginBillingExprCopy()
		for _, modelName := range models {
			variants := make(map[string]any)
			for key, expression := range storedVariants {
				if plugin, name, ok := billing_setting.SplitPluginBillingExprKey(key); ok && name == modelName {
					variants[plugin] = expression
				}
			}
			err = model.ValidateModelPricing(modelName, model.PricingValues{
				"billing_setting.billing_expr":          expressions[modelName],
				billing_setting.PluginBillingExprOption: variants,
			})
			if err != nil {
				common.ApiErrorT(c, "Invalid billing expression for model {{model}}: {{error}}", map[string]any{"model": modelName, "error": err.Error()})
				return
			}
		}
	case billing_setting.PluginBillingExprOption:
		var expressions map[string]string
		if err = common.UnmarshalJsonStr(option.Value.(string), &expressions); err != nil || expressions == nil {
			common.ApiErrorMsg(c, "plugin billing expressions must be a JSON object")
			return
		}
		for key, expression := range expressions {
			plugin, name, valid := billing_setting.SplitPluginBillingExprKey(key)
			if !valid {
				common.ApiErrorMsg(c, "invalid plugin billing expression key: "+key)
				return
			}
			if err = model.ValidateModelPricing(name, model.PricingValues{
				billing_setting.PluginBillingExprOption: map[string]any{plugin: expression},
			}); err != nil {
				common.ApiError(c, err)
				return
			}
		}
	case "console_setting.api_info":
		err = console_setting.ValidateConsoleSettings(option.Value.(string), "ApiInfo")
		if err != nil {
			common.ApiError(c, err)
			return
		}
	case "console_setting.announcements":
		err = console_setting.ValidateConsoleSettings(option.Value.(string), "Announcements")
		if err != nil {
			common.ApiError(c, err)
			return
		}
	case "console_setting.faq":
		err = console_setting.ValidateConsoleSettings(option.Value.(string), "FAQ")
		if err != nil {
			common.ApiError(c, err)
			return
		}
	case "console_setting.uptime_kuma_groups":
		err = console_setting.ValidateConsoleSettings(option.Value.(string), "UptimeKumaGroups")
		if err != nil {
			common.ApiError(c, err)
			return
		}
	}
	if model.IsPasskeyDomainOption(option.Key) {
		change, updateErr := model.UpdatePasskeyDomainOptions(map[string]string{option.Key: option.Value.(string)}, false, "")
		if updateErr != nil {
			writePasskeyDomainSettingsError(c, updateErr)
			recordPasskeyDomainAudit(c, change, false, updateErr)
			return
		}
		recordPasskeyDomainAudit(c, change, false, nil)
		common.ApiSuccess(c, change)
		return
	}
	err = model.UpdateOption(option.Key, option.Value.(string))
	if err != nil {
		if errors.Is(err, system_setting.ErrPasskeyRPIDInvalid) {
			writeSecurityOperationError(c, err)
		} else {
			common.ApiError(c, err)
		}
		return
	}
	// 出于安全考虑只记录被修改的配置项名称，不记录配置值（可能含密钥等敏感信息）。
	recordManageAudit(c, "option.update", map[string]any{
		"key": option.Key,
	})
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
}
