package controller

import (
	"bytes"
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestListWaffoPancakeCatalog_UsesOnlyJSONBodyCredentials(t *testing.T) {
	gin.SetMode(gin.TestMode)
	originalMerchantID := setting.WaffoPancakeMerchantID
	originalPrivateKey := setting.WaffoPancakePrivateKey
	originalEnvironment := setting.WaffoPancakeEnvironment
	t.Cleanup(func() {
		setting.WaffoPancakeMerchantID = originalMerchantID
		setting.WaffoPancakePrivateKey = originalPrivateKey
		setting.WaffoPancakeEnvironment = originalEnvironment
	})
	setting.WaffoPancakeMerchantID = ""
	setting.WaffoPancakePrivateKey = ""
	setting.WaffoPancakeEnvironment = setting.WaffoPancakeEnvironmentTest

	testCases := []struct {
		name          string
		target        string
		body          string
		unknownLength bool
		expectedData  string
	}{
		{
			name:         "JSON body credentials are accepted",
			target:       "/api/option/waffo-pancake/catalog",
			body:         `{"merchant_id":"MER_1234567890123456789012","private_key":"not-a-private-key"}`,
			expectedData: "Failed to fetch the catalog",
		},
		{
			name:         "query credentials are ignored",
			target:       "/api/option/waffo-pancake/catalog?merchant_id=MER_1234567890123456789012&private_key=not-a-private-key",
			body:         `{}`,
			expectedData: "Waffo Pancake credentials are not configured",
		},
		{
			name:          "chunked JSON body credentials are accepted",
			target:        "/api/option/waffo-pancake/catalog",
			body:          `{"merchant_id":"MER_1234567890123456789012","private_key":"not-a-private-key"}`,
			unknownLength: true,
			expectedData:  "Failed to fetch the catalog",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPost, tc.target, bytes.NewBufferString(tc.body))
			ctx.Request.Header.Set("Content-Type", "application/json")
			if tc.unknownLength {
				ctx.Request.ContentLength = -1
			}

			ListWaffoPancakeCatalog(ctx)

			require.Equal(t, http.StatusOK, recorder.Code)
			var response struct {
				Message string `json:"message"`
				Data    string `json:"data"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			assert.Equal(t, "error", response.Message)
			assert.Equal(t, tc.expectedData, response.Data)
		})
	}
}

func TestResolveWaffoPancakeAdminCredsFallsBackPerField(t *testing.T) {
	originalMerchantID := setting.WaffoPancakeMerchantID
	originalPrivateKey := setting.WaffoPancakePrivateKey
	setting.WaffoPancakeMerchantID = "MER_saved"
	setting.WaffoPancakePrivateKey = "saved-private-key"
	t.Cleanup(func() {
		setting.WaffoPancakeMerchantID = originalMerchantID
		setting.WaffoPancakePrivateKey = originalPrivateKey
	})

	merchantID, privateKey := resolveWaffoPancakeAdminCreds("MER_typed", "")
	assert.Equal(t, "MER_typed", merchantID)
	assert.Equal(t, "saved-private-key", privateKey)

	merchantID, privateKey = resolveWaffoPancakeAdminCreds("", "typed-private-key")
	assert.Equal(t, "MER_saved", merchantID)
	assert.Equal(t, "typed-private-key", privateKey)
}

func TestWaffoPancakeWebhookLogsOnlyRequestPath(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var logs bytes.Buffer
	common.LogWriterMu.Lock()
	previousErrorWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logs
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = previousErrorWriter
		common.LogWriterMu.Unlock()
	})

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(
		http.MethodPost,
		"/api/waffo-pancake/webhook/test?private_key=webhook-secret",
		nil,
	)
	ctx.Params = gin.Params{{Key: "env", Value: setting.WaffoPancakeEnvironmentTest}}

	WaffoPancakeWebhook(ctx)

	require.Equal(t, http.StatusUnauthorized, recorder.Code)
	assert.Contains(t, logs.String(), `path="/api/waffo-pancake/webhook/test"`)
	assert.NotContains(t, logs.String(), "webhook-secret")
}

func TestRejectLegacyWaffoPancakeCatalog(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/option/waffo-pancake/catalog?private_key=must-not-redirect", nil)

	RejectLegacyWaffoPancakeCatalog(ctx)

	require.Equal(t, http.StatusGone, recorder.Code)
	var response struct {
		Message string `json:"message"`
		Data    string `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "error", response.Message)
	assert.Equal(t, "Waffo Pancake 目录接口已改用 POST", response.Data)
}

func TestFormatWaffoPancakeAmount_UsesDisplayPriceString(t *testing.T) {
	testCases := []struct {
		name     string
		amount   float64
		expected string
	}{
		{name: "whole amount", amount: 29, expected: "29.00"},
		{name: "decimal amount", amount: 29.9, expected: "29.90"},
		{name: "round half up to cents", amount: 29.999, expected: "30.00"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			amount, _ := formatWaffoPancakeAmount(tc.amount)
			require.Equal(t, tc.expected, amount)
		})
	}
}

func TestValidateWaffoPancakeTopUpAmount(t *testing.T) {
	originalMinTopUp := setting.WaffoPancakeMinTopUp
	setting.WaffoPancakeMinTopUp = 10
	t.Cleanup(func() {
		setting.WaffoPancakeMinTopUp = originalMinTopUp
	})

	testCases := []struct {
		name        string
		amount      int64
		expectedErr string
	}{
		{name: "below minimum", amount: 9, expectedErr: "充值数量不能小于 10"},
		{name: "minimum", amount: 10},
		{name: "maximum", amount: maxOnlineTopUpAmount},
		{name: "above maximum", amount: maxOnlineTopUpAmount + 1, expectedErr: "充值数量不能大于 10000"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateWaffoPancakeTopUpAmount(tc.amount)
			if tc.expectedErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.expectedErr)
		})
	}
}

func TestGetWaffoPancakePayMoney(t *testing.T) {
	originalUnitPrice := setting.WaffoPancakeUnitPrice
	originalQuotaDisplayType := operation_setting.GetGeneralSetting().QuotaDisplayType
	originalUSDExchangeRate := operation_setting.USDExchangeRate
	originalDiscounts := make(map[int]float64, len(operation_setting.GetPaymentSetting().AmountDiscount))
	maps.Copy(originalDiscounts, operation_setting.GetPaymentSetting().AmountDiscount)
	originalTopupGroupRatio := common.TopupGroupRatio2JSONString()

	t.Cleanup(func() {
		setting.WaffoPancakeUnitPrice = originalUnitPrice
		operation_setting.GetGeneralSetting().QuotaDisplayType = originalQuotaDisplayType
		operation_setting.USDExchangeRate = originalUSDExchangeRate
		operation_setting.GetPaymentSetting().AmountDiscount = originalDiscounts
		require.NoError(t, common.UpdateTopupGroupRatioByJSONString(originalTopupGroupRatio))
	})

	setting.WaffoPancakeUnitPrice = 2.5
	operation_setting.USDExchangeRate = 7.3
	operation_setting.GetPaymentSetting().AmountDiscount = map[int]float64{
		10:                           0.8,
		int(common.QuotaPerUnit * 3): 0.5,
		20:                           0,
	}
	require.NoError(t, common.UpdateTopupGroupRatioByJSONString(`{"default":1,"vip":1.2}`))

	testCases := []struct {
		name             string
		amount           int64
		group            string
		quotaDisplayType string
		expected         float64
	}{
		{
			name:             "currency display applies unit price group ratio and discount",
			amount:           10,
			group:            "vip",
			quotaDisplayType: operation_setting.QuotaDisplayTypeUSD,
			expected:         24,
		},
		{
			name:             "CNY display converts the USD charge with the configured exchange rate",
			amount:           10,
			group:            "vip",
			quotaDisplayType: operation_setting.QuotaDisplayTypeCNY,
			expected:         175.2,
		},
		{
			name:             "tokens display converts quota to display units before pricing",
			amount:           int64(common.QuotaPerUnit * 3),
			group:            "vip",
			quotaDisplayType: operation_setting.QuotaDisplayTypeTokens,
			expected:         4.5,
		},
		{
			name:             "non-positive discount falls back to no discount",
			amount:           20,
			group:            "default",
			quotaDisplayType: operation_setting.QuotaDisplayTypeUSD,
			expected:         50,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			operation_setting.GetGeneralSetting().QuotaDisplayType = tc.quotaDisplayType
			actual := getWaffoPancakePayMoney(tc.amount, tc.group)
			require.InDelta(t, tc.expected, actual, 0.000001)
		})
	}
}

func TestGetWaffoPancakeCheckoutAmount(t *testing.T) {
	originalQuotaDisplayType := operation_setting.GetGeneralSetting().QuotaDisplayType
	originalUSDExchangeRate := operation_setting.USDExchangeRate
	t.Cleanup(func() {
		operation_setting.GetGeneralSetting().QuotaDisplayType = originalQuotaDisplayType
		operation_setting.USDExchangeRate = originalUSDExchangeRate
	})

	operation_setting.USDExchangeRate = 7.3

	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeCNY
	require.InDelta(t, 73, getWaffoPancakeCheckoutAmount(10), 0.000001)

	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeUSD
	require.InDelta(t, 10, getWaffoPancakeCheckoutAmount(10), 0.000001)
	require.InDelta(t, 10.01, getWaffoPancakeCheckoutAmount(10.005), 0.000001)
}

func TestGetWaffoPancakeCheckoutCurrency(t *testing.T) {
	originalQuotaDisplayType := operation_setting.GetGeneralSetting().QuotaDisplayType
	t.Cleanup(func() {
		operation_setting.GetGeneralSetting().QuotaDisplayType = originalQuotaDisplayType
	})

	testCases := []struct {
		name             string
		quotaDisplayType string
		expected         string
	}{
		{name: "CNY display", quotaDisplayType: operation_setting.QuotaDisplayTypeCNY, expected: "CNY"},
		{name: "USD display", quotaDisplayType: operation_setting.QuotaDisplayTypeUSD, expected: "USD"},
		{name: "token display", quotaDisplayType: operation_setting.QuotaDisplayTypeTokens, expected: "USD"},
		{name: "unknown display", quotaDisplayType: "UNKNOWN", expected: "USD"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			operation_setting.GetGeneralSetting().QuotaDisplayType = tc.quotaDisplayType
			require.Equal(t, tc.expected, getWaffoPancakeCheckoutCurrency())
		})
	}
}

func TestPancakeOrderLookupRetry(t *testing.T) {
	oldDB, oldLog, oldRedis := model.DB, model.LOG_DB, common.RedisEnabled
	oldMain, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	oldStoreID, oldEnv := setting.WaffoPancakeStoreID, setting.WaffoPancakeEnvironment
	t.Cleanup(func() {
		model.DB, model.LOG_DB, common.RedisEnabled = oldDB, oldLog, oldRedis
		common.SetDatabaseTypes(oldMain, oldLogType)
		setting.WaffoPancakeStoreID, setting.WaffoPancakeEnvironment = oldStoreID, oldEnv
		_ = model.PurgeSubscriptionPlanCache()
	})
	setting.WaffoPancakeStoreID = "STO_pancake_retry"
	setting.WaffoPancakeEnvironment = setting.WaffoPancakeEnvironmentTest
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.TopUp{}, &model.Log{}, &model.SubscriptionPlan{}, &model.SubscriptionOrder{}, &model.UserSubscription{}, &model.BillingAdjustmentOutbox{}, &model.ImageBillingReservation{}, &model.Task{}))
	user := model.User{Username: "pancake-retry", Quota: 7}
	require.NoError(t, db.Create(&user).Error)
	plan := model.SubscriptionPlan{Title: "Pancake", PriceAmount: 2, Enabled: true, DurationUnit: "day", DurationValue: 1, TotalAmount: 5000}
	require.NoError(t, db.Create(&plan).Error)
	_ = model.PurgeSubscriptionPlanCache()
	const topup = "WAFFO_PANCAKE-retry"
	const subscription = "WAFFO_PANCAKE_SUB-retry"
	walletOrder := model.TopUp{
		UserId: user.Id, TradeNo: topup, Money: 2, CreditQuota: common.GetPointer(10000),
		PaymentProvider: model.PaymentProviderWaffoPancake, PaymentMethod: model.PaymentMethodWaffoPancake, Status: common.TopUpStatusPending,
		ProviderStoreId: setting.WaffoPancakeStoreID, ProviderEnvironment: setting.WaffoPancakeEnvironment, ProviderCurrency: operation_setting.TopUpAmountCurrencyUSD,
	}
	planOrder := model.SubscriptionOrder{
		UserId: user.Id, PlanId: plan.Id, TradeNo: subscription, Money: 2,
		PaymentProvider: model.PaymentProviderWaffoPancake, PaymentMethod: model.PaymentMethodWaffoPancake, Status: common.TopUpStatusPending,
		ProviderStoreId: setting.WaffoPancakeStoreID, ProviderEnvironment: setting.WaffoPancakeEnvironment, ProviderCurrency: operation_setting.TopUpAmountCurrencyUSD,
	}
	require.NoError(t, walletOrder.Insert())
	require.NoError(t, planOrder.Insert())

	buyer := service.WaffoPancakeBuyerIdentityFromUserID(user.Id)
	deliver := func(tradeNo, identity string) int {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		event := &service.WaffoPancakeWebhookEvent{
			EventType: "order.completed",
			StoreID:   setting.WaffoPancakeStoreID,
			Mode:      setting.WaffoPancakeEnvironment,
			Data: service.WaffoPancakeWebhookData{
				OrderMerchantExternalID:       tradeNo,
				MerchantProvidedBuyerIdentity: identity,
				Currency:                      operation_setting.TopUpAmountCurrencyUSD,
				Amount:                        "2.00",
			},
		}
		handleWaffoPancakeOrderCompleted(c, event, []byte("{}"))
		return w.Code
	}
	for _, order := range []struct {
		tradeNo string
		table   any
	}{{topup, &model.TopUp{}}, {subscription, &model.SubscriptionOrder{}}} {
		assert.Equal(t, http.StatusOK, deliver(order.tradeNo+"-missing", buyer))
		assert.Equal(t, http.StatusOK, deliver(order.tradeNo, "wrong-buyer"))
		const hook = "pancake:lookup_timeout"
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) { tx.AddError(context.DeadlineExceeded) }))
		status := deliver(order.tradeNo, buyer)
		require.NoError(t, db.Callback().Query().Remove(hook))
		assert.Equal(t, http.StatusServiceUnavailable, status, order.tradeNo)
		var state string
		require.NoError(t, db.Model(order.table).Where("trade_no = ?", order.tradeNo).Select("status").Scan(&state).Error)
		require.Equal(t, common.TopUpStatusPending, state)
		for range 2 {
			require.Equal(t, http.StatusOK, deliver(order.tradeNo, buyer))
		}
	}
	require.NoError(t, db.First(&user, user.Id).Error)
	assert.Equal(t, 10007, user.Quota)
	var count int64
	require.NoError(t, db.Model(&model.UserSubscription{}).Where("user_id = ? AND plan_id = ?", user.Id, plan.Id).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}
