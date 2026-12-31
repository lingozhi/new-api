package controller

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/thanhpk/randstr"
)

type WaffoPancakePayRequest struct {
	Amount int64 `json:"amount"`
}

func RequestWaffoPancakeAmount(c *gin.Context) {
	var req WaffoPancakePayRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		paymentError(c, common.NewMessage("Invalid parameters"))
		return
	}

	if operation_setting.UseCNYTopUpAmounts() {
		if err := validateWaffoPancakeTopUpAmount(req.Amount); err != nil {
			c.JSON(http.StatusOK, gin.H{"message": "error", "data": err.Error()})
			return
		}
	}

	id := c.GetInt("id")
	quantity, ok := checkedTopUpQuantity(c, id, req.Amount, int64(setting.WaffoPancakeMinTopUp))
	if !ok {
		return
	}

	group, err := model.GetUserGroup(id, true)
	if err != nil {
		paymentError(c, common.NewMessage("Failed to get the user group"))
		return
	}

	var payMoney float64
	if operation_setting.UseCNYTopUpAmounts() {
		payMoney = getWaffoPancakePayMoney(req.Amount, group)
	} else {
		payMoney = getWaffoPancakeCheckoutAmount(quantity.payMoney(setting.WaffoPancakeUnitPrice, group))
	}
	if payMoney < 0.01 {
		paymentError(c, common.NewMessage("Payment amount is too low"))
		return
	}

	amount, _ := formatWaffoPancakeAmount(payMoney)
	c.JSON(http.StatusOK, gin.H{"message": "success", "data": amount})
}

func validateWaffoPancakeTopUpAmount(amount int64) error {
	return validateTopUpAmount(amount, int64(setting.WaffoPancakeMinTopUp))
}

func getWaffoPancakePayMoney(amount int64, group string) float64 {
	dAmount := decimal.NewFromInt(amount)
	if operation_setting.GetQuotaDisplayType() == operation_setting.QuotaDisplayTypeTokens {
		dAmount = dAmount.Div(decimal.NewFromFloat(common.QuotaPerUnit))
	}

	topupGroupRatio := common.GetTopupGroupRatio(group)
	if topupGroupRatio == 0 {
		topupGroupRatio = 1
	}

	discount := 1.0
	if ds, ok := operation_setting.GetPaymentSetting().AmountDiscount[int(amount)]; ok && ds > 0 {
		discount = ds
	}
	if math.IsNaN(topupGroupRatio) || math.IsInf(topupGroupRatio, 0) ||
		math.IsNaN(discount) || math.IsInf(discount, 0) ||
		math.IsNaN(setting.WaffoPancakeUnitPrice) || math.IsInf(setting.WaffoPancakeUnitPrice, 0) {
		return 0
	}

	payMoney := dAmount.
		Mul(decimal.NewFromFloat(setting.WaffoPancakeUnitPrice)).
		Mul(decimal.NewFromFloat(topupGroupRatio)).
		Mul(decimal.NewFromFloat(discount))
	if operation_setting.UseCNYTopUpAmounts() {
		return payMoney.Round(2).InexactFloat64()
	}

	return getWaffoPancakeCheckoutAmount(payMoney.InexactFloat64())
}

func getWaffoPancakeCheckoutAmount(usdAmount float64) float64 {
	if math.IsNaN(usdAmount) || math.IsInf(usdAmount, 0) ||
		math.IsNaN(operation_setting.USDExchangeRate) ||
		math.IsInf(operation_setting.USDExchangeRate, 0) {
		return 0
	}
	amount := decimal.NewFromFloat(usdAmount)
	if getWaffoPancakeCheckoutCurrency() != "CNY" {
		return amount.Round(2).InexactFloat64()
	}
	return amount.
		Mul(decimal.NewFromFloat(operation_setting.USDExchangeRate)).
		Round(2).
		InexactFloat64()
}

func getWaffoPancakeCheckoutCurrency() string {
	if operation_setting.GetQuotaDisplayType() == operation_setting.QuotaDisplayTypeCNY {
		return "CNY"
	}
	return "USD"
}

// Use the same rounded cents for the checkout string and the recorded payment.
func formatWaffoPancakeAmount(payMoney float64) (string, float64) {
	amount := decimal.NewFromFloat(payMoney).Round(2)
	return amount.StringFixed(2), amount.InexactFloat64()
}

func getWaffoPancakeBuyerEmail(user *model.User) string {
	if user != nil && strings.TrimSpace(user.Email) != "" {
		return user.Email
	}
	return ""
}

// The admin config endpoints below accept typed-but-not-yet-saved creds in
// the body and fall back to persisted creds when the body is blank (see
// resolveWaffoPancakeAdminCreds). Only SaveWaffoPancake writes to OptionMap.

type saveWaffoPancakeRequest struct {
	MerchantID  string `json:"merchant_id"`
	PrivateKey  string `json:"private_key"`
	ReturnURL   string `json:"return_url"`
	StoreID     string `json:"store_id"`
	ProductID   string `json:"product_id"`
	Environment string `json:"environment"`
}

type createWaffoPancakePairRequest struct {
	MerchantID  string `json:"merchant_id"`
	PrivateKey  string `json:"private_key"`
	ReturnURL   string `json:"return_url"`
	Environment string `json:"environment"`
}

// SaveWaffoPancake atomically persists all operator-controlled fields.
// Catalog / pair endpoints are transient — only this one writes the OptionMap.
func SaveWaffoPancake(c *gin.Context) {
	var req saveWaffoPancakeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		paymentError(c, common.NewMessage("Invalid parameters"))
		return
	}
	if err := service.SaveWaffoPancakeConfig(
		c.Request.Context(),
		req.MerchantID,
		req.PrivateKey,
		req.ReturnURL,
		req.StoreID,
		req.ProductID,
		req.Environment,
	); err != nil {
		logger.LogError(c.Request.Context(), common.LogText(
			"Waffo Pancake failed to save config store_id=%q product_id=%q error=%q",
			req.StoreID, req.ProductID, err.Error(),
		))
		paymentError(c, common.NewMessage("Failed to save configuration"))
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"message": "success",
		"data": gin.H{
			"product_id":  setting.WaffoPancakeProductID,
			"store_id":    setting.WaffoPancakeStoreID,
			"environment": setting.WaffoPancakeEnvironment,
		},
	})
}

// resolveWaffoPancakeAdminCreds prefers body creds (typed-but-not-yet-saved
// values, for verification) and falls back per field to persisted creds when
// blank (so returning admins don't have to re-paste the private key,
// which is stripped from GET /api/option/).
func resolveWaffoPancakeAdminCreds(bodyMerchantID, bodyPrivateKey string) (string, string) {
	m := strings.TrimSpace(bodyMerchantID)
	k := strings.TrimSpace(bodyPrivateKey)
	if m == "" {
		m = strings.TrimSpace(setting.WaffoPancakeMerchantID)
	}
	if k == "" {
		k = strings.TrimSpace(setting.WaffoPancakePrivateKey)
	}
	return m, k
}

func requireWaffoPancakeEnvironmentMatch(expected, actual string) error {
	expected = strings.TrimSpace(expected)
	actual = strings.TrimSpace(actual)
	if !setting.IsValidWaffoPancakeEnvironment(actual) {
		return fmt.Errorf("invalid detected Waffo Pancake environment: %q", actual)
	}
	if expected != "" && expected != actual {
		return fmt.Errorf("Waffo Pancake environment mismatch: expected=%q actual=%q", expected, actual)
	}
	return nil
}

// CreateWaffoPancakePair mints a Store + OnetimeProduct pair in one round-
// trip. Surfaces an orphan-store flag when the product half fails so the
// frontend can preselect / retry without losing context.
func CreateWaffoPancakePair(c *gin.Context) {
	var req createWaffoPancakePairRequest
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			paymentError(c, common.NewMessage("Invalid parameters"))
			return
		}
	}
	merchantID, privateKey := resolveWaffoPancakeAdminCreds(req.MerchantID, req.PrivateKey)
	if merchantID == "" || privateKey == "" {
		paymentError(c, common.NewMessage("Waffo Pancake credentials are not configured"))
		return
	}
	catalog, err := service.ListWaffoPancakeCatalog(c.Request.Context(), merchantID, privateKey)
	if err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Waffo Pancake 创建前凭证校验失败 error=%q", err.Error()))
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "Waffo Pancake 凭证校验失败"})
		return
	}
	if err := requireWaffoPancakeEnvironmentMatch(req.Environment, catalog.Environment); err != nil {
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "Waffo Pancake 密钥环境不匹配"})
		return
	}
	result, err := service.CreateWaffoPancakePrimaryPair(
		c.Request.Context(), merchantID, privateKey, req.ReturnURL, catalog.Environment,
	)
	if err != nil {
		orphan := result != nil && result.OrphanStore
		logger.LogError(c.Request.Context(), common.LogText(
			"Waffo Pancake failed to create store and product orphan_store=%t store_id=%q error=%q",
			orphan, func() string {
				if result == nil {
					return ""
				}
				return result.StoreID
			}(), err.Error(),
		))
		data := gin.H{"error": common.PublicError(err).Error()}
		if orphan {
			data["store_id"] = result.StoreID
			data["store_name"] = result.StoreName
			data["orphan_store"] = true
		}
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": data})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"message": "success",
		"data": gin.H{
			"store_id":     result.StoreID,
			"store_name":   result.StoreName,
			"product_id":   result.ProductID,
			"product_name": result.ProductName,
			"environment":  catalog.Environment,
		},
	})
}

// ListWaffoPancakeCatalog returns the merchant's Stores + OnetimeProducts.
// Doubles as a credential probe (a successful 200 proves the resolved creds
// authenticate). See resolveWaffoPancakeAdminCreds for credential resolution.
func ListWaffoPancakeCatalog(c *gin.Context) {
	var req createWaffoPancakePairRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "参数错误"})
		return
	}

	// Missing body creds mean "use persisted creds". Credentials must never be
	// accepted from the query string because URLs can be retained in access logs.
	merchantID, privateKey := resolveWaffoPancakeAdminCreds(req.MerchantID, req.PrivateKey)
	if merchantID == "" || privateKey == "" {
		paymentError(c, common.NewMessage("Waffo Pancake credentials are not configured"))
		return
	}
	catalog, err := service.ListWaffoPancakeCatalog(c.Request.Context(), merchantID, privateKey)
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText(
			"Waffo Pancake failed to fetch store and product catalog error=%q", err.Error(),
		))
		paymentError(c, common.NewMessage("Failed to fetch the catalog"))
		return
	}
	if err := requireWaffoPancakeEnvironmentMatch(req.Environment, catalog.Environment); err != nil {
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "Waffo Pancake 密钥环境不匹配"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "success", "data": catalog})
}

func RejectLegacyWaffoPancakeCatalog(c *gin.Context) {
	c.JSON(http.StatusGone, gin.H{
		"message": "error",
		"data":    "Waffo Pancake 目录接口已改用 POST",
	})
}

type createWaffoPancakeSubscriptionProductRequest struct {
	Name   string `json:"name"`
	Amount string `json:"amount"`
}

// CreateWaffoPancakeSubscriptionProduct mints an OnetimeProduct (not
// SubscriptionProduct — see service.CreateWaffoPancakeProductForPlan)
// sized to a plan's `name` + `amount`, using persisted Pancake credentials
// + StoreID. Reads from the form, not the plan row, so newly-typed unsaved
// plans can mint a product too.
func CreateWaffoPancakeSubscriptionProduct(c *gin.Context) {
	var req createWaffoPancakeSubscriptionProductRequest
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			paymentError(c, common.NewMessage("Invalid parameters"))
			return
		}
	}
	if strings.TrimSpace(req.Name) == "" {
		paymentError(c, common.NewMessage("Plan name cannot be empty"))
		return
	}
	if strings.TrimSpace(req.Amount) == "" {
		paymentError(c, common.NewMessage("Plan price cannot be empty"))
		return
	}
	merchantID, privateKey := resolveWaffoPancakeAdminCreds("", "")
	storeID := strings.TrimSpace(setting.WaffoPancakeStoreID)
	if merchantID == "" || privateKey == "" || storeID == "" {
		paymentError(c, common.NewMessage("Waffo Pancake is not fully configured. Complete the gateway binding in payment settings first."))
		return
	}
	catalog, err := service.ListWaffoPancakeCatalog(c.Request.Context(), merchantID, privateKey)
	if err != nil || requireWaffoPancakeEnvironmentMatch(setting.WaffoPancakeEnvironment, catalog.Environment) != nil {
		if err != nil {
			logger.LogError(c.Request.Context(), fmt.Sprintf("Waffo Pancake 创建套餐产品前凭证校验失败 error=%q", err.Error()))
		}
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "Waffo Pancake 配置环境无效"})
		return
	}
	if err := catalog.ValidateStore(storeID); err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Waffo Pancake 创建套餐产品前店铺校验失败 store_id=%q error=%q", storeID, err.Error()))
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "Waffo Pancake 店铺不可用"})
		return
	}
	productID, err := service.CreateWaffoPancakeProductForPlan(
		c.Request.Context(),
		merchantID,
		privateKey,
		storeID,
		req.Name,
		req.Amount,
		setting.WaffoPancakeReturnURL,
		catalog.Environment,
	)
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText(
			"Waffo Pancake failed to create plan product store_id=%q name=%q amount=%q error=%q",
			storeID, req.Name, req.Amount, err.Error(),
		))
		paymentError(c, common.NewMessage("Failed to create the plan product"))
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"message": "success",
		"data": gin.H{
			"product_id":   productID,
			"product_name": req.Name,
			"store_id":     storeID,
		},
	})
}

// ListWaffoPancakeSubscriptionProductOptions returns the OnetimeProducts
// in the saved Pancake store, for the subscription-plan dropdown. The name
// reflects new-api's plan concept; under the hood it's still OnetimeProducts.
func ListWaffoPancakeSubscriptionProductOptions(c *gin.Context) {
	merchantID, privateKey := resolveWaffoPancakeAdminCreds("", "")
	storeID := strings.TrimSpace(setting.WaffoPancakeStoreID)
	if merchantID == "" || privateKey == "" || storeID == "" {
		paymentError(c, common.NewMessage("Waffo Pancake is not fully configured. Complete the gateway binding in payment settings first."))
		return
	}
	catalog, err := service.ListWaffoPancakeCatalog(c.Request.Context(), merchantID, privateKey)
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText(
			"Waffo Pancake failed to fetch subscription product list store_id=%q error=%q", storeID, err.Error(),
		))
		paymentError(c, common.NewMessage("Failed to fetch the product list"))
		return
	}
	if err := requireWaffoPancakeEnvironmentMatch(setting.WaffoPancakeEnvironment, catalog.Environment); err != nil {
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "Waffo Pancake 配置环境无效"})
		return
	}
	if err := catalog.ValidateStore(storeID); err != nil {
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "Waffo Pancake 店铺不可用"})
		return
	}
	products := []service.WaffoPancakeCatalogProduct{}
	for _, store := range catalog.Stores {
		if store.ID == storeID {
			products = store.OnetimeProducts
			break
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"message": "success",
		"data": gin.H{
			"store_id":    storeID,
			"environment": catalog.Environment,
			"products":    products,
		},
	})
}

func getWaffoPancakeBuyerIdentity(user *model.User) string {
	if user == nil {
		return ""
	}
	return service.WaffoPancakeBuyerIdentityFromUserID(user.Id)
}

func RequestWaffoPancakePay(c *gin.Context) {
	if !isWaffoPancakeTopUpEnabled() {
		paymentError(c, common.NewMessage("Waffo Pancake configuration is incomplete"))
		return
	}

	var req WaffoPancakePayRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		paymentError(c, common.NewMessage("Invalid parameters"))
		return
	}
	if operation_setting.UseCNYTopUpAmounts() {
		if err := validateWaffoPancakeTopUpAmount(req.Amount); err != nil {
			c.JSON(http.StatusOK, gin.H{"message": "error", "data": err.Error()})
			return
		}
	}
	id := c.GetInt("id")
	quantity, ok := checkedTopUpQuantity(c, id, req.Amount, int64(setting.WaffoPancakeMinTopUp))
	if !ok {
		return
	}

	user, err := model.GetUserById(id, false)
	if err != nil || user == nil {
		paymentError(c, common.NewMessage("User does not exist"))
		return
	}

	var payMoney float64
	if operation_setting.UseCNYTopUpAmounts() {
		payMoney = getWaffoPancakePayMoney(req.Amount, user.Group)
	} else {
		payMoney = getWaffoPancakeCheckoutAmount(quantity.payMoney(setting.WaffoPancakeUnitPrice, user.Group))
	}
	if payMoney < 0.01 {
		paymentError(c, common.NewMessage("Payment amount is too low"))
		return
	}
	quotaAmount, err := calculateTopUpQuotaAmount(req.Amount)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "充值配置无效"})
		return
	}

	storeID := strings.TrimSpace(setting.WaffoPancakeStoreID)
	productID := strings.TrimSpace(setting.WaffoPancakeProductID)
	catalog, err := service.ListWaffoPancakeCatalog(
		c.Request.Context(),
		setting.WaffoPancakeMerchantID,
		setting.WaffoPancakePrivateKey,
	)
	if err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Waffo Pancake 充值前凭证校验失败 user_id=%d error=%q", id, err.Error()))
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "支付配置校验失败"})
		return
	}
	if err := requireWaffoPancakeEnvironmentMatch(setting.WaffoPancakeEnvironment, catalog.Environment); err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Waffo Pancake 充值前环境校验失败 user_id=%d error=%q", id, err.Error()))
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "支付配置环境无效"})
		return
	}
	if err := catalog.ValidateBinding(storeID, productID); err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Waffo Pancake 充值前商品校验失败 user_id=%d store_id=%q product_id=%q error=%q", id, storeID, productID, err.Error()))
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "支付商品不可用"})
		return
	}

	amount, payMoney := formatWaffoPancakeAmount(payMoney)
	tradeNo := fmt.Sprintf("WAFFO_PANCAKE-%d-%d-%s", id, time.Now().UnixMilli(), randstr.String(6))
	currency := getWaffoPancakeCheckoutCurrency()
	topUp := quantity.pendingOrder(id, tradeNo, model.PaymentProviderWaffoPancake, model.PaymentMethodWaffoPancake, payMoney)
	topUp.AmountCurrency = operation_setting.GetTopUpAmountCurrency()
	topUp.ProviderStoreId = storeID
	topUp.ProviderEnvironment = catalog.Environment
	topUp.ProviderCurrency = currency
	if operation_setting.UseCNYTopUpAmounts() {
		topUp.QuotaAmount = int64(quotaAmount)
		topUp.CreditQuota = &quotaAmount
	}
	if err := topUp.Insert(); err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Waffo Pancake failed to create top-up order user_id=%d trade_no=%s amount=%d error=%q", id, tradeNo, req.Amount, err.Error()))
		paymentError(c, common.NewMessage("Failed to create order"))
		return
	}

	expiresInSeconds := 45 * 60
	session, err := service.CreateWaffoPancakeCheckoutSession(c.Request.Context(), &service.WaffoPancakeCreateSessionParams{
		ProductID:     productID,
		Currency:      currency,
		BuyerIdentity: getWaffoPancakeBuyerIdentity(user),
		PriceSnapshot: &service.WaffoPancakePriceSnapshot{
			Amount:      amount,
			TaxCategory: "saas",
		},
		BuyerEmail:              getWaffoPancakeBuyerEmail(user),
		ExpiresInSeconds:        &expiresInSeconds,
		OrderMerchantExternalID: tradeNo,
	})
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Waffo Pancake failed to create checkout session user_id=%d trade_no=%s error=%q", id, tradeNo, err.Error()))
		if service.IsWaffoPancakeActionOutcomeAmbiguous(err) {
			logger.LogWarn(c.Request.Context(), common.LogText("Waffo Pancake checkout session outcome ambiguous, keeping order pending user_id=%d trade_no=%s", id, tradeNo))
		} else if updateErr := model.UpdatePendingTopUpStatus(tradeNo, model.PaymentProviderWaffoPancake, common.TopUpStatusFailed); updateErr != nil {
			logger.LogError(c.Request.Context(), common.LogText("Waffo Pancake failed to mark top-up order failed user_id=%d trade_no=%s checkout_error=%q update_error=%q", id, tradeNo, err.Error(), updateErr.Error()))
		}
		paymentError(c, common.NewMessage("Failed to start payment"))
		return
	}
	logger.LogInfo(c.Request.Context(), common.LogText("Waffo Pancake top-up order created user_id=%d trade_no=%s session_id=%s amount=%d money=%.2f", id, tradeNo, session.SessionID, req.Amount, payMoney))

	c.JSON(http.StatusOK, gin.H{
		"message": "success",
		"data": gin.H{
			"checkout_url":     session.CheckoutURL,
			"session_id":       session.SessionID,
			"expires_at":       session.ExpiresAt,
			"order_id":         tradeNo,
			"token":            session.Token,
			"token_expires_at": session.TokenExpiresAt,
		},
	})
}

func WaffoPancakeWebhook(c *gin.Context) {
	requestPath := c.Request.URL.Path
	// :env splits test vs prod traffic at the routing layer — operator
	// registers each URL in the matching webhook slot in Pancake's dashboard.
	// Signature verification also enforces event.mode == expectedEnv.
	expectedEnv := strings.TrimSpace(c.Param("env"))
	if expectedEnv != "test" && expectedEnv != "prod" {
		logger.LogWarn(c.Request.Context(), common.LogText(
			"Waffo Pancake webhook invalid env path segment env=%q path=%q client_ip=%s",
			expectedEnv, requestPath, c.ClientIP(),
		))
		c.String(http.StatusNotFound, "unknown env")
		return
	}
	bodyBytes, err := io.ReadAll(c.Request.Body)
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Waffo Pancake webhook failed to read request body path=%q client_ip=%s error=%q", requestPath, c.ClientIP(), err.Error()))
		c.String(http.StatusBadRequest, "bad request")
		return
	}

	signature := c.GetHeader("X-Waffo-Signature")
	event, err := service.VerifyWaffoPancakeWebhookForEnvironment(string(bodyBytes), signature, expectedEnv)
	if err != nil {
		logger.LogWarn(c.Request.Context(), common.LogText("Waffo Pancake webhook signature verification failed path=%q client_ip=%s error=%q", requestPath, c.ClientIP(), err.Error()))
		c.String(http.StatusUnauthorized, "invalid signature")
		return
	}

	logger.LogInfo(c.Request.Context(), common.LogText("Waffo Pancake webhook signature verified event_type=%s event_id=%s order_id=%s client_ip=%s", event.NormalizedEventType(), event.ID, event.Data.OrderID, c.ClientIP()))
	if event.NormalizedEventType() != "order.completed" {
		c.String(http.StatusOK, "OK")
		return
	}

	handleWaffoPancakeOrderCompleted(c, event, bodyBytes)
}

func handleWaffoPancakeOrderCompleted(c *gin.Context, event *service.WaffoPancakeWebhookEvent, bodyBytes []byte) {
	// Dispatch by trade_no prefix. OrderMerchantExternalID = our trade_no;
	// OrderID is Pancake's internal ORD_* (logs only).
	rawTradeNo := strings.TrimSpace(event.Data.OrderMerchantExternalID)
	isSubscription := strings.HasPrefix(rawTradeNo, "WAFFO_PANCAKE_SUB-")

	resolve := service.ResolveWaffoPancakeTradeNo
	if isSubscription {
		resolve = service.ResolveWaffoPancakeSubscriptionTradeNo
	}
	tradeNo, err := resolve(event)
	if err != nil {
		// LogError (not LogWarn): covers order-not-found and buyer-identity
		// mismatch — both warrant human attention.
		logger.LogError(c.Request.Context(), common.LogText(
			"Waffo Pancake webhook failed to resolve order event_id=%s order_id=%s client_ip=%s error=%q",
			event.ID, event.Data.OrderID, c.ClientIP(), err.Error(),
		))
		if errors.Is(err, service.ErrWaffoPancakeOrderLookup) {
			c.String(http.StatusServiceUnavailable, "retry")
			return
		}
		// Redelivery cannot fix a missing order or a provider / buyer mismatch.
		c.String(http.StatusOK, "OK")
		return
	}
	LockOrder(tradeNo)
	defer UnlockOrder(tradeNo)

	if isSubscription {
		if err := model.CompleteSubscriptionOrder(tradeNo, string(bodyBytes), model.PaymentProviderWaffoPancake, ""); err != nil {
			logger.LogError(c.Request.Context(), common.LogText("Waffo Pancake subscription completion failed trade_no=%s event_id=%s order_id=%s client_ip=%s error=%q", tradeNo, event.ID, event.Data.OrderID, c.ClientIP(), err.Error()))
			c.String(http.StatusInternalServerError, "retry")
			return
		}
		logger.LogInfo(c.Request.Context(), common.LogText("Waffo Pancake subscription completed trade_no=%s event_id=%s order_id=%s client_ip=%s", tradeNo, event.ID, event.Data.OrderID, c.ClientIP()))
		c.String(http.StatusOK, "OK")
		return
	}

	if err := model.RechargeWaffoPancake(tradeNo); err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Waffo Pancake top-up processing failed trade_no=%s event_id=%s order_id=%s client_ip=%s error=%q", tradeNo, event.ID, event.Data.OrderID, c.ClientIP(), err.Error()))
		c.String(http.StatusInternalServerError, "retry")
		return
	}

	logger.LogInfo(c.Request.Context(), common.LogText("Waffo Pancake top-up succeeded trade_no=%s event_id=%s order_id=%s client_ip=%s", tradeNo, event.ID, event.Data.OrderID, c.ClientIP()))
	c.String(http.StatusOK, "OK")
}
