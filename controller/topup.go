package controller

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"

	"github.com/Calcium-Ion/go-epay/epay"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

func GetTopUpInfo(c *gin.Context) {
	common.OptionMapRWMutex.RLock()
	complianceConfirmed := operation_setting.IsPaymentComplianceConfirmed()
	enableEpay, enableStripe := isEpayTopUpEnabled(), isStripeTopUpEnabled()
	enableWaffo, enableWaffoPancake := isWaffoTopUpEnabled(), isWaffoPancakeTopUpEnabled()
	creemProducts, enableCreem := setting.CreemProducts, isCreemTopUpEnabled()
	minTopup, stripeMinTopup := operation_setting.MinTopUp, setting.StripeMinTopUp
	waffoMinTopup, pancakeMinTopup := setting.WaffoMinTopUp, setting.WaffoPancakeMinTopUp
	topupLink := common.TopUpLink
	payMethods := slices.Clone(operation_setting.PayMethods)
	amountOptions := slices.Clone(operation_setting.GetPaymentSetting().AmountOptions)
	amountDiscount := maps.Clone(operation_setting.GetPaymentSetting().AmountDiscount)
	common.OptionMapRWMutex.RUnlock()

	// 获取支付方式
	if !complianceConfirmed {
		payMethods = []map[string]string{}
	}

	// 如果启用了 Stripe 支付，添加到支付方法列表
	if enableStripe {
		// 检查是否已经包含 Stripe
		hasStripe := false
		for _, method := range payMethods {
			if method["type"] == "stripe" {
				hasStripe = true
				break
			}
		}

		if !hasStripe {
			stripeMethod := map[string]string{
				"name":      "Stripe",
				"type":      "stripe",
				"color":     "#635BFF",
				"min_topup": strconv.Itoa(stripeMinTopup),
			}
			payMethods = append(payMethods, stripeMethod)
		}
	}

	// Waffo Pancake is displayed above the standard Waffo gateway.
	if enableWaffoPancake {
		hasWaffoPancake := false
		for _, method := range payMethods {
			if method["type"] == model.PaymentMethodWaffoPancake {
				hasWaffoPancake = true
				break
			}
		}

		if !hasWaffoPancake {
			payMethods = append(payMethods, map[string]string{
				"name":      "Waffo Pancake",
				"type":      model.PaymentMethodWaffoPancake,
				"color":     "#F97316",
				"min_topup": strconv.Itoa(pancakeMinTopup),
			})
		}
	}

	// 如果启用了 Waffo 支付，添加到支付方法列表
	if enableWaffo {
		hasWaffo := false
		for _, method := range payMethods {
			if method["type"] == model.PaymentMethodWaffo {
				hasWaffo = true
				break
			}
		}

		if !hasWaffo {
			waffoMethod := map[string]string{
				"name":      "Waffo (Global Payment)",
				"type":      model.PaymentMethodWaffo,
				"color":     "#3B82F6",
				"min_topup": strconv.Itoa(waffoMinTopup),
			}
			payMethods = append(payMethods, waffoMethod)
		}
	}

	data := gin.H{
		"enable_online_topup":              enableEpay,
		"enable_stripe_topup":              enableStripe,
		"enable_creem_topup":               enableCreem,
		"enable_waffo_topup":               enableWaffo,
		"enable_waffo_pancake_topup":       enableWaffoPancake,
		"enable_redemption":                complianceConfirmed,
		"payment_compliance_confirmed":     complianceConfirmed,
		"payment_compliance_terms_version": operation_setting.CurrentComplianceTermsVersion,
		"waffo_pay_methods": func() any {
			if enableWaffo {
				return setting.GetWaffoPayMethods()
			}
			return nil
		}(),
		"creem_products":          creemProducts,
		"pay_methods":             payMethods,
		"min_topup":               minTopup,
		"stripe_min_topup":        stripeMinTopup,
		"waffo_min_topup":         waffoMinTopup,
		"waffo_pancake_min_topup": pancakeMinTopup,
		"amount_options":          amountOptions,
		"discount":                amountDiscount,
		"topup_link":              topupLink,
	}
	common.ApiSuccess(c, data)
}

type EpayRequest struct {
	Amount        int64  `json:"amount"`
	PaymentMethod string `json:"payment_method"`
}

type AmountRequest struct {
	Amount int64 `json:"amount"`
}

// Caller holds OptionMapRWMutex while capturing the complete payment configuration.
func epayConfigLocked() *epay.Config {
	paymentSetting := operation_setting.GetPaymentSetting()
	return &epay.Config{
		PartnerID: operation_setting.EpayId, Key: operation_setting.EpayKey,
		SignType:           paymentSetting.EpaySignType,
		MerchantPrivateKey: paymentSetting.EpayMerchantPrivateKey,
		PlatformPublicKey:  paymentSetting.EpayPlatformPublicKey,
	}
}

func GetEpayClient() *epay.Client {
	common.OptionMapRWMutex.RLock()
	address, config := operation_setting.PayAddress, epayConfigLocked()
	common.OptionMapRWMutex.RUnlock()
	return newEpayClient(config, address)
}

func newEpayClient(config *epay.Config, address string) *epay.Client {
	if strings.TrimSpace(address) == "" || strings.TrimSpace(config.PartnerID) == "" {
		return nil
	}
	switch config.SignType {
	case "", operation_setting.EpaySignTypeMD5:
		if strings.TrimSpace(config.Key) == "" {
			return nil
		}
	case operation_setting.EpaySignTypeRSA:
	default:
		return nil
	}
	client, err := epay.NewClient(config, address)
	if err != nil {
		return nil
	}
	return client
}

func epayCallbackPartnerMatches(client *epay.Client, params map[string]string) bool {
	if client == nil || client.Config == nil {
		return false
	}
	// Epay signs pid but the SDK does not bind it to this client. Require
	// the configured merchant in both MD5 and RSA callbacks, including replays.
	expectedPID := client.Config.PartnerID
	if strings.TrimSpace(expectedPID) == "" {
		return false
	}
	return params["pid"] == expectedPID
}

// walletTopUpPricing freezes conversion and pricing together, before any user
// lookup or capacity check can overlap publication of another configuration.
type walletTopUpPricing struct {
	displayType  string
	quotaPerUnit float64
	minTopUp     int64
	unitPrice    float64
	discounts    map[int]float64
	groupRatios  map[string]float64
}

func walletTopUpPricingLocked(price float64, minimum int) walletTopUpPricing {
	return walletTopUpPricing{
		displayType: operation_setting.GetQuotaDisplayType(), quotaPerUnit: common.QuotaPerUnit,
		minTopUp: int64(minimum), unitPrice: price,
		discounts:   maps.Clone(operation_setting.GetPaymentSetting().AmountDiscount),
		groupRatios: common.GetTopupGroupRatios(),
	}
}

func (pricing walletTopUpPricing) groupRatio(group string) float64 {
	ratio := pricing.groupRatios[group]
	if ratio == 0 {
		return 1
	}
	return ratio
}

func (pricing walletTopUpPricing) payMoney(amount int64, group string) float64 {
	quantity := decimal.NewFromInt(amount)
	if pricing.displayType == operation_setting.QuotaDisplayTypeTokens {
		quantity = quantity.Div(decimal.NewFromFloat(pricing.quotaPerUnit))
	}
	discount := pricing.discounts[int(amount)]
	if discount <= 0 {
		discount = 1
	}
	return quantity.Mul(decimal.NewFromFloat(pricing.unitPrice)).
		Mul(decimal.NewFromFloat(pricing.groupRatio(group))).Mul(decimal.NewFromFloat(discount)).InexactFloat64()
}

func (pricing walletTopUpPricing) epayMinimum() (int64, error) {
	if pricing.displayType != operation_setting.QuotaDisplayTypeTokens {
		return pricing.minTopUp, nil
	}
	quota, err := common.WalletQuotaFromDecimalStrict(decimal.NewFromInt(pricing.minTopUp).Mul(decimal.NewFromFloat(pricing.quotaPerUnit)))
	if err != nil {
		return 0, common.NewMessage("Invalid top-up amount")
	}
	return int64(quota), nil
}

// walletTopUpUnits freezes the amount unit and conversion rate before validation.
// Release the option lock before any database or payment-provider operation.
func walletTopUpUnits() (string, float64) {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return operation_setting.GetQuotaDisplayType(), common.QuotaPerUnit
}

func getPayMoney(amount int64, group, displayType string, quotaPerUnit float64) float64 {
	common.OptionMapRWMutex.RLock()
	pricing := walletTopUpPricingLocked(operation_setting.Price, operation_setting.MinTopUp)
	common.OptionMapRWMutex.RUnlock()
	pricing.displayType, pricing.quotaPerUnit = displayType, quotaPerUnit
	return pricing.payMoney(amount, group)
}

func getMinTopup(displayType string, quotaPerUnit float64) (int64, error) {
	common.OptionMapRWMutex.RLock()
	pricing := walletTopUpPricingLocked(operation_setting.Price, operation_setting.MinTopUp)
	common.OptionMapRWMutex.RUnlock()
	pricing.displayType, pricing.quotaPerUnit = displayType, quotaPerUnit
	return pricing.epayMinimum()
}

func getTopUpQuota(amount int64, displayType string, quotaPerUnit float64) (int, error) {
	if quotaPerUnit <= 0 {
		return 0, common.NewMessage("Invalid top-up amount")
	}
	quota := decimal.NewFromInt(amount)
	if displayType == operation_setting.QuotaDisplayTypeTokens {
		dQuotaPerUnit := decimal.NewFromFloat(quotaPerUnit)
		normalizedAmount := quota.Div(dQuotaPerUnit).Truncate(0)
		// Checkout stores this normalized amount as int64. Check before that
		// conversion can wrap, but freeze the full requested token quantity.
		if normalizedAmount.GreaterThan(decimal.NewFromInt(math.MaxInt64)) {
			return 0, common.NewMessage("Invalid top-up amount")
		}
	} else {
		quota = quota.Mul(decimal.NewFromFloat(quotaPerUnit))
	}
	return common.WalletQuotaFromDecimalStrict(quota)
}

func getMaxTopUpAmount(displayType string, quotaPerUnit float64) int64 {
	if quotaPerUnit <= 0 {
		return 0
	}
	dQuotaPerUnit := decimal.NewFromFloat(quotaPerUnit)
	maxStoredAmount := decimal.Min(decimal.NewFromInt(common.MaxWalletQuota).
		Div(dQuotaPerUnit).
		Floor(), decimal.NewFromInt(math.MaxInt64))
	if displayType == operation_setting.QuotaDisplayTypeTokens {
		maxAmount := maxStoredAmount.Add(decimal.NewFromInt(1)).
			Mul(dQuotaPerUnit).
			Ceil().
			Sub(decimal.NewFromInt(1))
		return decimal.Min(maxAmount, decimal.NewFromInt(common.MaxWalletQuota)).IntPart()
	}
	return maxStoredAmount.IntPart()
}

func validateCreditedQuota(quota decimal.Decimal) (int, error) {
	value, err := common.WalletQuotaFromDecimalStrict(quota)
	if err != nil {
		return 0, common.NewMessage("Top-up quota exceeds the range the system can represent")
	}
	if value <= 0 {
		return 0, common.NewMessage("Top-up quota must be greater than 0")
	}
	return value, nil
}

func validateTopUpQuota(amount int64, displayType string, quotaPerUnit float64) (int, error) {
	quota, err := getTopUpQuota(amount, displayType, quotaPerUnit)
	if err == nil && quota > 0 {
		return quota, nil
	}
	maxAmount := getMaxTopUpAmount(displayType, quotaPerUnit)
	if maxAmount > 0 && amount > maxAmount {
		return 0, common.NewMessage("Top-up amount cannot exceed {{max}}", map[string]any{"max": maxAmount})
	}
	return 0, common.NewMessage("Invalid top-up amount")
}

// validateTopUpPaymentAmount also rejects multiplication overflow from finite
// price inputs before a quote, local order or provider request is created.
func validateTopUpPaymentAmount(amount float64) error {
	if math.IsNaN(amount) || math.IsInf(amount, 0) {
		return common.NewMessage("Invalid top-up amount")
	}
	if amount < 0.01 {
		return common.NewMessage("Payment amount is too low")
	}
	return nil
}

// paymentError answers payment endpoints in their {"message": "error",
// "data": text} shape. When err is or wraps a *common.Message, the response
// also carries message_key and message_params for the web console.
func paymentError(c *gin.Context, err error) {
	err = common.PublicError(err)
	// Request audits must not infer business success from the legacy HTTP 200.
	body := gin.H{"success": false, "message": "error", "data": err.Error()}
	var message *common.Message
	if errors.As(err, &message) {
		maps.Copy(body, message.Fields())
	}
	c.JSON(http.StatusOK, body)
}

// A lost or incomplete checkout response cannot establish that no payment
// session exists. Keep the original order available to history and callbacks.
func paymentCheckoutUnknown(c *gin.Context, tradeNo string) {
	message := common.NewMessage("Payment request result is unknown. Check Order History before trying again.")
	// Failure to complete the request does not mean the remote checkout or
	// local order was rolled back. Keep its original identity for recovery.
	body := gin.H{"success": false, "message": "error", "data": message.Error(), "trade_no": tradeNo}
	maps.Copy(body, message.Fields())
	c.JSON(http.StatusOK, body)
}

func paymentOrderCreateError(c *gin.Context, tradeNo string, err error) {
	if errors.Is(err, model.ErrTopUpStatusInvalid) {
		paymentError(c, unstartedPaymentReview(tradeNo))
		return
	}
	paymentError(c, common.NewMessage("Failed to start payment"))
}

func unstartedPaymentReview(tradeNo string) *common.Message {
	return common.NewMessage("Payment was not started. Check order {{trade_no}} in Order History.", map[string]any{"trade_no": tradeNo})
}

// No request reached the provider. If the local order cannot be closed, its
// owner still needs the original reference to check its persisted outcome.
func rejectUnstartedTopUp(c *gin.Context, topUp *model.TopUp, reason *common.Message) {
	if err := model.UpdatePendingTopUpStatus(topUp.TradeNo, topUp.PaymentProvider, common.TopUpStatusFailed); err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Failed to close unstarted top-up provider=%s trade_no=%s error=%q", topUp.PaymentProvider, topUp.TradeNo, err.Error()))
		reason = unstartedPaymentReview(topUp.TradeNo)
	}
	paymentError(c, reason)
}

func rejectInvalidCreditedQuota(c *gin.Context, userId int, quota decimal.Decimal) bool {
	creditedQuota, err := validateCreditedQuota(quota)
	if err == nil {
		err = model.ValidateTopUpQuotaCapacity(userId, creditedQuota)
	}
	if err != nil {
		paymentError(c, err)
		return true
	}
	return false
}

func rejectInvalidTopUpQuota(c *gin.Context, userId int, amount int64, displayType string, quotaPerUnit float64) (int, bool) {
	creditedQuota, err := validateTopUpQuota(amount, displayType, quotaPerUnit)
	if err == nil {
		err = model.ValidateTopUpQuotaCapacity(userId, creditedQuota)
	}
	if err != nil {
		paymentError(c, err)
		return 0, true
	}
	return creditedQuota, false
}

// Appending a route to a query or fragment would send the provider to a
// different path. Keep valid site prefixes and their existing escaping.
func walletCheckoutURL(base, route string) (*url.URL, error) {
	u, err := common.ParseHTTPEndpoint(strings.TrimRight(base, "/") + route)
	if err != nil || u.User != nil || strings.ContainsAny(base, "?#") {
		return nil, common.NewMessage("Payment configuration error")
	}
	return u, nil
}

func RequestEpay(c *gin.Context) {
	if !requirePaymentCompliance(c) {
		return
	}

	var req EpayRequest
	err := c.ShouldBindJSON(&req)
	if err != nil {
		paymentError(c, common.NewMessage("Invalid parameters"))
		return
	}
	common.OptionMapRWMutex.RLock()
	pricing := walletTopUpPricingLocked(operation_setting.Price, operation_setting.MinTopUp)
	method, allowedPayMethod := lo.Find(operation_setting.PayMethods, func(method map[string]string) bool {
		return method["type"] == req.PaymentMethod
	})
	methodMinimum := strings.TrimSpace(method["min_topup"])
	address, config := operation_setting.PayAddress, epayConfigLocked()
	callbackAddress, serverAddress := operation_setting.CustomCallbackAddress, system_setting.ServerAddress
	common.OptionMapRWMutex.RUnlock()
	displayType, quotaPerUnit := pricing.displayType, pricing.quotaPerUnit
	if minTopup, err := pricing.epayMinimum(); err != nil {
		paymentError(c, err)
		return
	} else if req.Amount < minTopup {
		paymentError(c, common.NewMessage("Top-up amount cannot be less than {{min}}", map[string]any{"min": minTopup}))
		return
	}
	id := c.GetInt("id")
	creditedQuota, rejected := rejectInvalidTopUpQuota(c, id, req.Amount, displayType, quotaPerUnit)
	if rejected {
		return
	}

	group, err := model.GetUserGroup(id, true)
	if err != nil {
		paymentError(c, common.NewMessage("Failed to get the user group"))
		return
	}
	payMoney := pricing.payMoney(req.Amount, group)
	if err := validateTopUpPaymentAmount(payMoney); err != nil {
		paymentError(c, err)
		return
	}

	if !allowedPayMethod {
		paymentError(c, common.NewMessage("Payment method does not exist"))
		return
	}

	if methodMinimum != "" {
		minimum, err := decimal.NewFromString(methodMinimum)
		if err != nil {
			paymentError(c, common.NewMessage("Payment configuration error"))
			return
		}
		// Method minima apply to the selected input quantity, as in the wallet.
		// Positive integer requests need no decimal rescaling outside 1..MaxInt64.
		integerDigits := int64(minimum.NumDigits()) + int64(minimum.Exponent())
		if minimum.IsPositive() && (integerDigits > 19 || integerDigits > 0 && decimal.NewFromInt(req.Amount).LessThan(minimum)) {
			paymentError(c, common.NewMessage("Top-up amount cannot be less than {{min}}", map[string]any{"min": methodMinimum}))
			return
		}
	}

	if callbackAddress == "" {
		callbackAddress = serverAddress
	}
	returnUrl, err := walletCheckoutURL(serverAddress, "/usage-logs")
	if err != nil {
		paymentError(c, err)
		return
	}
	notifyUrl, err := walletCheckoutURL(callbackAddress, "/api/user/epay/notify")
	if err != nil {
		paymentError(c, err)
		return
	}
	tradeNo := fmt.Sprintf("%s%d", common.GetRandomString(6), time.Now().Unix())
	tradeNo = fmt.Sprintf("USR%dNO%s", id, tradeNo)
	client := newEpayClient(config, address)
	if client == nil {
		paymentError(c, common.NewMessage("Payment information has not been configured by administrator"))
		return
	}
	// The SDK also accepts relative and opaque base URLs. They cannot deliver
	// this checkout form; this is a new-sale check, not a callback prerequisite.
	if common.ValidateHTTPEndpoint(client.BaseUrl) != nil {
		paymentError(c, common.NewMessage("Payment configuration error"))
		return
	}
	// Purchase only validates/signs local parameters; it makes no network call.
	uri, params, err := client.Purchase(&epay.PurchaseArgs{
		Type:           req.PaymentMethod,
		ServiceTradeNo: tradeNo,
		Name:           fmt.Sprintf("TUC%d", req.Amount),
		Money:          strconv.FormatFloat(payMoney, 'f', 2, 64),
		Device:         epay.PC,
		NotifyUrl:      notifyUrl,
		ReturnUrl:      returnUrl,
	})
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Epay failed to start payment user_id=%d trade_no=%s payment_method=%s amount=%d error=%q", id, tradeNo, req.PaymentMethod, req.Amount, err.Error()))
		paymentError(c, common.NewMessage("Failed to start payment"))
		return
	}
	// go-epay v0.0.6 joins the decoded Path. Preserve escaped tenant paths
	// in the form action while retaining the SDK's signed parameters.
	if client.BaseUrl.RawPath != "" {
		submitPath := epay.PurchaseUrl
		if config.SignType == epay.SignTypeRSA {
			submitPath = epay.PurchaseRSAUrl
		}
		uri = client.BaseUrl.JoinPath(submitPath).String()
	}
	amount := req.Amount
	if displayType == operation_setting.QuotaDisplayTypeTokens {
		dAmount := decimal.NewFromInt(int64(amount))
		dQuotaPerUnit := decimal.NewFromFloat(quotaPerUnit)
		amount = dAmount.Div(dQuotaPerUnit).IntPart()
	}
	topUp := &model.TopUp{
		UserId:          id,
		CreditedQuota:   &creditedQuota,
		Amount:          amount,
		Money:           payMoney,
		TradeNo:         tradeNo,
		PaymentMethod:   req.PaymentMethod,
		PaymentProvider: model.PaymentProviderEpay,
		CreateTime:      time.Now().Unix(),
		Status:          common.TopUpStatusPending,
	}
	err = topUp.Insert()
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Epay failed to create top-up order user_id=%d trade_no=%s payment_method=%s amount=%d error=%q", id, tradeNo, req.PaymentMethod, req.Amount, err.Error()))
		paymentOrderCreateError(c, tradeNo, err)
		return
	}
	logger.LogInfo(c.Request.Context(), common.LogText("Epay top-up order created user_id=%d trade_no=%s payment_method=%s amount=%d money=%.2f", id, tradeNo, req.PaymentMethod, req.Amount, payMoney))
	c.JSON(http.StatusOK, gin.H{"message": "success", "data": params, "url": uri})
}

// tradeNo lock
var orderLocks sync.Map
var createLock sync.Mutex

// refCountedMutex 带引用计数的互斥锁，确保最后一个使用者才从 map 中删除
type refCountedMutex struct {
	mu       sync.Mutex
	refCount int
}

// LockOrder 尝试对给定订单号加锁
func LockOrder(tradeNo string) {
	createLock.Lock()
	var rcm *refCountedMutex
	if v, ok := orderLocks.Load(tradeNo); ok {
		rcm = v.(*refCountedMutex)
	} else {
		rcm = &refCountedMutex{}
		orderLocks.Store(tradeNo, rcm)
	}
	rcm.refCount++
	createLock.Unlock()
	rcm.mu.Lock()
}

// UnlockOrder 释放给定订单号的锁
func UnlockOrder(tradeNo string) {
	v, ok := orderLocks.Load(tradeNo)
	if !ok {
		return
	}
	rcm := v.(*refCountedMutex)
	rcm.mu.Unlock()

	createLock.Lock()
	rcm.refCount--
	if rcm.refCount == 0 {
		orderLocks.Delete(tradeNo)
	}
	createLock.Unlock()
}

func EpayNotify(c *gin.Context) {
	common.OptionMapRWMutex.RLock()
	enabled := isEpayWebhookEnabled()
	common.OptionMapRWMutex.RUnlock()
	if !enabled {
		logger.LogWarn(c.Request.Context(), common.LogText("Epay webhook rejected reason=webhook_disabled path=%q client_ip=%s", c.Request.URL.Path, c.ClientIP()))
		_, _ = c.Writer.Write([]byte("fail"))
		return
	}

	var params map[string]string

	if c.Request.Method == "POST" {
		// POST 请求：从 POST body 解析参数
		if err := c.Request.ParseForm(); err != nil {
			logger.LogError(c.Request.Context(), common.LogText("Epay webhook failed to parse POST form path=%q client_ip=%s error=%q", c.Request.URL.Path, c.ClientIP(), err.Error()))
			_, _ = c.Writer.Write([]byte("fail"))
			return
		}
		params = lo.Reduce(lo.Keys(c.Request.PostForm), func(r map[string]string, t string, i int) map[string]string {
			r[t] = c.Request.PostForm.Get(t)
			return r
		}, map[string]string{})
	} else {
		// GET 请求：从 URL Query 解析参数
		params = lo.Reduce(lo.Keys(c.Request.URL.Query()), func(r map[string]string, t string, i int) map[string]string {
			r[t] = c.Request.URL.Query().Get(t)
			return r
		}, map[string]string{})
	}
	logger.LogInfo(c.Request.Context(), common.LogText("Epay webhook received request path=%q client_ip=%s method=%s param_count=%d", c.Request.URL.Path, c.ClientIP(), c.Request.Method, len(params)))

	if len(params) == 0 {
		logger.LogWarn(c.Request.Context(), common.LogText("Epay webhook params are empty path=%q client_ip=%s", c.Request.URL.Path, c.ClientIP()))
		_, _ = c.Writer.Write([]byte("fail"))
		return
	}
	client := GetEpayClient()
	if client == nil {
		logger.LogError(c.Request.Context(), common.LogText("Epay client is not initialized path=%q client_ip=%s", c.Request.URL.Path, c.ClientIP()))
		_, err := c.Writer.Write([]byte("fail"))
		if err != nil {
			logger.LogError(c.Request.Context(), common.LogText("Epay webhook failed to write response path=%q client_ip=%s error=%q", c.Request.URL.Path, c.ClientIP(), err.Error()))
		}
		return
	}
	verifyInfo, err := client.Verify(params)
	if err != nil || !verifyInfo.VerifyStatus {
		if _, writeErr := c.Writer.Write([]byte("fail")); writeErr != nil {
			logger.LogError(c.Request.Context(), common.LogText("Epay webhook failed to write response path=%q client_ip=%s error=%q", c.Request.URL.Path, c.ClientIP(), writeErr.Error()))
		}
		if err != nil {
			logger.LogWarn(c.Request.Context(), common.LogText("Epay webhook signature verification failed path=%q client_ip=%s verify_error=%q", c.Request.URL.Path, c.ClientIP(), err.Error()))
		} else {
			logger.LogWarn(c.Request.Context(), common.LogText("Epay webhook signature verification failed path=%q client_ip=%s verify_status=false", c.Request.URL.Path, c.ClientIP()))
		}
		return
	}
	if !epayCallbackPartnerMatches(client, params) {
		logger.LogWarn(c.Request.Context(), common.LogText("Epay webhook merchant mismatch trade_no=%s client_ip=%s", verifyInfo.ServiceTradeNo, c.ClientIP()))
		_, _ = c.Writer.Write([]byte("fail"))
		return
	}
	logger.LogInfo(c.Request.Context(), common.LogText("Epay webhook signature verified trade_no=%s callback_type=%s trade_status=%s client_ip=%s", verifyInfo.ServiceTradeNo, verifyInfo.Type, verifyInfo.TradeStatus, c.ClientIP()))

	if verifyInfo.TradeStatus == epay.StatusTradeSuccess {
		paid, amountErr := decimal.NewFromString(verifyInfo.Money)
		if amountErr != nil || paid.IsNegative() {
			_, _ = c.Writer.Write([]byte("fail"))
			return
		}
		// 进程内锁只是优化；重复/并发回调的正确性由 RechargeEpay 的
		// 数据库行锁 + 事务内状态校验保证（多实例部署下同样安全）。
		LockOrder(verifyInfo.ServiceTradeNo)
		defer UnlockOrder(verifyInfo.ServiceTradeNo)
		// In Epay v1, money is the submitted product amount, not a separate
		// post-discount paid amount. Local discounts are already included in
		// Money. Match the same two-decimal value Purchase signed, including
		// legacy orders whose stored float predates the quota snapshot.
		topUp, lookupErr := model.GetTopUpByTradeNoWithError(verifyInfo.ServiceTradeNo)
		if lookupErr != nil || math.IsNaN(topUp.Money) || math.IsInf(topUp.Money, 0) {
			_, _ = c.Writer.Write([]byte("fail"))
			return
		}
		quoted, quoteErr := decimal.NewFromString(strconv.FormatFloat(topUp.Money, 'f', 2, 64))
		if quoteErr != nil || !paid.Equal(quoted) {
			logger.LogWarn(c.Request.Context(), common.LogText("Epay webhook amount mismatch trade_no=%s client_ip=%s", verifyInfo.ServiceTradeNo, c.ClientIP()))
			_, _ = c.Writer.Write([]byte("fail"))
			return
		}
		alreadyDone, err := model.RechargeEpay(verifyInfo.ServiceTradeNo, verifyInfo.Type, c.ClientIP())
		if err != nil {
			switch {
			case errors.Is(err, model.ErrTopUpNotFound):
				logger.LogWarn(c.Request.Context(), common.LogText("Epay callback order not found trade_no=%s callback_type=%s client_ip=%s", verifyInfo.ServiceTradeNo, verifyInfo.Type, c.ClientIP()))
			case errors.Is(err, model.ErrPaymentMethodMismatch):
				logger.LogWarn(c.Request.Context(), common.LogText("Epay order payment gateway mismatch trade_no=%s callback_type=%s client_ip=%s", verifyInfo.ServiceTradeNo, verifyInfo.Type, c.ClientIP()))
			case errors.Is(err, model.ErrTopUpStatusInvalid):
				logger.LogWarn(c.Request.Context(), common.LogText("Epay order status invalid trade_no=%s callback_type=%s client_ip=%s", verifyInfo.ServiceTradeNo, verifyInfo.Type, c.ClientIP()))
			default:
				logger.LogError(c.Request.Context(), common.LogText("Epay top-up processing failed trade_no=%s client_ip=%s error=%q", verifyInfo.ServiceTradeNo, c.ClientIP(), err.Error()))
			}
			if _, writeErr := c.Writer.Write([]byte("fail")); writeErr != nil {
				logger.LogError(c.Request.Context(), common.LogText("Epay webhook failed to write response trade_no=%s client_ip=%s error=%q", verifyInfo.ServiceTradeNo, c.ClientIP(), writeErr.Error()))
			}
			return
		}
		if alreadyDone {
			logger.LogInfo(c.Request.Context(), common.LogText("Epay duplicate callback ignored trade_no=%s callback_type=%s client_ip=%s", verifyInfo.ServiceTradeNo, verifyInfo.Type, c.ClientIP()))
		} else {
			logger.LogInfo(c.Request.Context(), common.LogText("Epay top-up succeeded trade_no=%s callback_type=%s client_ip=%s", verifyInfo.ServiceTradeNo, verifyInfo.Type, c.ClientIP()))
		}
	} else {
		logger.LogInfo(c.Request.Context(), common.LogText("Epay webhook ignored event trade_no=%s callback_type=%s trade_status=%s client_ip=%s", verifyInfo.ServiceTradeNo, verifyInfo.Type, verifyInfo.TradeStatus, c.ClientIP()))
	}
	if _, writeErr := c.Writer.Write([]byte("success")); writeErr != nil {
		logger.LogError(c.Request.Context(), common.LogText("Epay webhook failed to write response trade_no=%s client_ip=%s error=%q", verifyInfo.ServiceTradeNo, c.ClientIP(), writeErr.Error()))
	}
}

func RequestAmount(c *gin.Context) {
	var req AmountRequest
	err := c.ShouldBindJSON(&req)
	if err != nil {
		paymentError(c, common.NewMessage("Invalid parameters"))
		return
	}

	common.OptionMapRWMutex.RLock()
	pricing := walletTopUpPricingLocked(operation_setting.Price, operation_setting.MinTopUp)
	common.OptionMapRWMutex.RUnlock()
	displayType, quotaPerUnit := pricing.displayType, pricing.quotaPerUnit
	if minTopup, err := pricing.epayMinimum(); err != nil {
		paymentError(c, err)
		return
	} else if req.Amount < minTopup {
		paymentError(c, common.NewMessage("Top-up amount cannot be less than {{min}}", map[string]any{"min": minTopup}))
		return
	}
	id := c.GetInt("id")
	if _, rejected := rejectInvalidTopUpQuota(c, id, req.Amount, displayType, quotaPerUnit); rejected {
		return
	}
	group, err := model.GetUserGroup(id, true)
	if err != nil {
		paymentError(c, common.NewMessage("Failed to get the user group"))
		return
	}
	payMoney := pricing.payMoney(req.Amount, group)
	if err := validateTopUpPaymentAmount(payMoney); err != nil {
		paymentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "success", "data": strconv.FormatFloat(payMoney, 'f', 2, 64)})
}

func GetUserTopUps(c *gin.Context) {
	userId := c.GetInt("id")
	pageInfo := common.GetPageQuery(c)
	keyword := c.Query("keyword")

	var (
		topups []*model.TopUp
		total  int64
		err    error
	)
	if keyword != "" {
		topups, total, err = model.SearchUserTopUps(c.Request.Context(), userId, keyword, pageInfo)
	} else {
		topups, total, err = model.GetUserTopUps(c.Request.Context(), userId, pageInfo)
	}
	if err != nil {
		common.ApiError(c, err)
		return
	}

	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(topups)
	common.ApiSuccess(c, pageInfo)
}

// GetAllTopUps 管理员获取全平台充值记录
func GetAllTopUps(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)
	keyword := c.Query("keyword")

	var (
		topups []*model.TopUp
		total  int64
		err    error
	)
	if keyword != "" {
		topups, total, err = model.SearchAllTopUps(c.Request.Context(), keyword, pageInfo)
	} else {
		topups, total, err = model.GetAllTopUps(c.Request.Context(), pageInfo)
	}
	if err != nil {
		common.ApiError(c, err)
		return
	}

	// Billing history exposes the settlement source. Operator details follow the
	// audit permission and token scope, including frozen root-actor visibility.
	viewerRole := c.GetInt("role")
	canReadOperator := authz.Can(c.GetInt("id"), viewerRole, authz.AuditRead)
	if c.GetBool("use_access_token") && !c.GetBool("access_token_legacy") {
		canReadOperator = canReadOperator && service.AccessTokenScopeGranted(c.GetStringSlice("access_token_scopes"), service.AccessTokenScopeOf(authz.AuditRead))
	}
	type settlementView struct {
		Source           string                         `json:"source"`
		Operator         *model.TopUpSettlementOperator `json:"operator,omitempty"`
		OperatorRedacted bool                           `json:"operator_redacted,omitempty"`
	}
	type adminTopUp struct {
		*model.TopUp
		Settlement *settlementView `json:"settlement"`
	}
	items := make([]adminTopUp, 0, len(topups))
	for _, topUp := range topups {
		settlement, err := topUp.GetSettlementAudit()
		if err != nil {
			common.ApiErrorT(c, "Database error, please contact the administrator")
			return
		}
		var view *settlementView
		if settlement != nil {
			view = &settlementView{Source: settlement.Source, Operator: settlement.Operator}
			if view.Operator != nil && (!canReadOperator || (viewerRole != common.RoleRootUser && view.Operator.Role == common.RoleRootUser)) {
				view.Operator = nil
				view.OperatorRedacted = true
			}
		}
		items = append(items, adminTopUp{TopUp: topUp, Settlement: view})
	}
	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(items)
	common.ApiSuccess(c, pageInfo)
}

type AdminCompleteTopupRequest struct {
	TradeNo string `json:"trade_no"`
}

// AdminCompleteTopUp 管理员补单接口
func AdminCompleteTopUp(c *gin.Context) {
	var req AdminCompleteTopupRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.TradeNo == "" {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	requestID := c.GetString(common.RequestIdKey)
	if requestID == "" {
		requestID = common.NewRequestId()
		c.Set(common.RequestIdKey, requestID)
		c.Header(common.RequestIdKey, requestID)
	}
	operator := model.TopUpSettlementOperator{
		ID: c.GetInt("id"), Username: c.GetString("username"), Role: c.GetInt("role"),
		AuthMethod: auditAuthMethod(c), RequestID: requestID,
	}
	requestSucceeded := false
	defer func() {
		if failure := recover(); failure != nil {
			// Preserve the original panic for the API recovery/logging boundary.
			// Audit the status it can still send, without replacing a response
			// already written or inventing one for a disconnected client.
			defer func() { panic(failure) }()
			requestSucceeded = false
			if !c.Writer.Written() && !middleware.IsClientDisconnectPanic(failure) {
				c.Status(http.StatusInternalServerError)
			}
		}
		// A failed response can follow a committed credit whose cache still needs
		// repair. Record the request result and original order, not a rollback.
		auditInfo := &model.AuditRequestInfo{
			Method: c.Request.Method, Route: c.FullPath(), Path: c.FullPath(),
			Status: c.Writer.Status(), Success: requestSucceeded,
		}
		model.RecordOperationAuditLog(c.GetInt("id"), c.GetInt("role"), c.Request.Method+" "+c.FullPath(), c.ClientIP(),
			"user.topup_complete", map[string]any{"trade_no": req.TradeNo}, auditOperatorInfo(c), auditInfo, c)
		markAuditLogged(c)
	}()

	// 订单级互斥，防止并发补单
	LockOrder(req.TradeNo)
	defer UnlockOrder(req.TradeNo)

	if err := model.ManualCompleteTopUp(req.TradeNo, c.ClientIP(), operator); err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, nil)
	requestSucceeded = true
}
