package controller

import (
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Calcium-Ion/go-epay/epay"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stripe/stripe-go/v81"
	"github.com/stripe/stripe-go/v81/webhook"
	waffo "github.com/waffo-com/waffo-go"
	"github.com/waffo-com/waffo-go/core"
	waffonet "github.com/waffo-com/waffo-go/net"
	"github.com/waffo-com/waffo-go/types/order"
	waffoutils "github.com/waffo-com/waffo-go/utils"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func confirmPaymentComplianceForTest(t *testing.T) {
	t.Helper()
	paymentSetting := operation_setting.GetPaymentSetting()
	originalConfirmed := paymentSetting.ComplianceConfirmed
	originalTermsVersion := paymentSetting.ComplianceTermsVersion
	t.Cleanup(func() {
		paymentSetting.ComplianceConfirmed = originalConfirmed
		paymentSetting.ComplianceTermsVersion = originalTermsVersion
	})
	paymentSetting.ComplianceConfirmed = true
	paymentSetting.ComplianceTermsVersion = operation_setting.CurrentComplianceTermsVersion
}

// The callback gate already requires compliance. New checkouts must obey the
// same condition so a hidden method cannot sell an order whose callback the
// server rejects. Authentication is covered separately by router tests.
func TestWalletCheckoutRequiresPaymentComplianceBeforeCreatingOrder(t *testing.T) {
	for _, provider := range []string{model.PaymentProviderEpay, model.PaymentProviderStripe, model.PaymentProviderCreem, model.PaymentProviderWaffo} {
		t.Run(provider, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			existing := walletWebhookOrder(t, provider, "existing-before-compliance-pause")
			operation_setting.GetPaymentSetting().ComplianceConfirmed = false
			oldBackend := stripe.GetBackend(stripe.APIBackend)
			oldTransport := http.DefaultTransport
			oldWaffoPrice, oldWaffoMin := setting.WaffoUnitPrice, setting.WaffoMinTopUp
			t.Cleanup(func() {
				stripe.SetBackend(stripe.APIBackend, oldBackend)
				http.DefaultTransport = oldTransport
				setting.WaffoUnitPrice, setting.WaffoMinTopUp = oldWaffoPrice, oldWaffoMin
			})
			setting.WaffoUnitPrice, setting.WaffoMinTopUp = 1, 1
			var externalRequests atomic.Int32
			transport := walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
				externalRequests.Add(1)
				body := "{\"id\":\"checkout_fixture\",\"url\":\"https://checkout.example.invalid/fixture\",\"checkout_url\":\"https://checkout.example.invalid/fixture\"}"
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			http.DefaultTransport = transport
			stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{HTTPClient: &http.Client{Transport: transport}, MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false)}))
			handler, body := RequestEpay, "{\"amount\":100,\"payment_method\":\"alipay\"}"
			switch provider {
			case model.PaymentProviderStripe:
				handler, body = RequestStripePay, "{\"amount\":100,\"payment_method\":\"stripe\"}"
			case model.PaymentProviderCreem:
				handler, body = RequestCreemPay, "{\"product_id\":\"fixture\",\"payment_method\":\"creem\"}"
				setting.CreemProducts = "[{\"productId\":\"fixture\",\"price\":100,\"currency\":\"USD\",\"quota\":1000}]"
			case model.PaymentProviderWaffo:
				handler, body = RequestWaffoPay, "{\"amount\":100}"
				// Waffo constructs its own HTTP transport. Keep this precondition
				// test offline even before the fix; local validation occurs only
				// after the old path has persisted an unwanted failed order.
				setting.WaffoPrivateKey = "invalid-local-fixture-key"
			}
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, handler)
			request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			assert.Contains(t, recorder.Body.String(), "Payment, redemption, subscription, and invitation reward features are disabled.")
			assert.NotContains(t, recorder.Body.String(), "https://checkout.example.invalid/fixture")
			assert.Zero(t, externalRequests.Load())
			var orders []model.TopUp
			require.NoError(t, model.DB.Find(&orders).Error)
			assert.Len(t, orders, 1, "disabled checkout must not create an order or make it manually completable")
			callback := httptest.NewRecorder()
			paidAmount := "90"
			if provider == model.PaymentProviderEpay {
				paidAmount = "100"
			}
			router.ServeHTTP(callback, walletWebhookRequest(t, keys, provider, existing.TradeNo, paidAmount, true))
			if provider == model.PaymentProviderEpay {
				assert.Equal(t, "fail", callback.Body.String())
			} else {
				assert.Equal(t, http.StatusForbidden, callback.Code)
			}
			var invitee, inviter model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, -10, invitee.Quota)
			assert.Equal(t, 7, inviter.AffQuota)
			require.NoError(t, model.DB.First(existing, existing.Id).Error)
			assert.Equal(t, common.TopUpStatusPending, existing.Status, "the gate must not alter an existing order")
			var facts int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			assert.Zero(t, facts)
		})
	}
}

func TestWalletWaffoCheckoutRejectsFailedPricingGroupLookup(t *testing.T) {
	router, _ := walletCheckoutFixture(t)
	oldPrice, oldMin := setting.WaffoUnitPrice, setting.WaffoMinTopUp
	t.Cleanup(func() { setting.WaffoUnitPrice, setting.WaffoMinTopUp = oldPrice, oldMin })
	setting.WaffoUnitPrice, setting.WaffoMinTopUp = 1, 1
	setting.WaffoPrivateKey = "invalid-local-fixture-key"
	require.NoError(t, common.UpdateTopupGroupRatioByJSONString("{\"default\":1,\"premium\":2}"))
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 902).Update("group", "premium").Error)
	var groupLookupFailures atomic.Int32
	require.NoError(t, model.DB.Callback().Query().Before("gorm:query").Register("fixture:waffo_pricing_group_failure", func(tx *gorm.DB) {
		if tx.Statement.Table == "users" && len(tx.Statement.Selects) == 1 && strings.Contains(tx.Statement.Selects[0], "group") {
			groupLookupFailures.Add(1)
			tx.AddError(errors.New("isolated pricing group lookup failure"))
		}
	}))
	t.Cleanup(func() { _ = model.DB.Callback().Query().Remove("fixture:waffo_pricing_group_failure") })
	router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestWaffoPay)
	request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader("{\"amount\":100}"))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	assert.EqualValues(t, 1, groupLookupFailures.Load())
	assert.Contains(t, recorder.Body.String(), "Failed to get the user group")
	var orders []model.TopUp
	require.NoError(t, model.DB.Find(&orders).Error)
	assert.Empty(t, orders, "a pricing read failure must not persist an order priced using the default group")
	if len(orders) > 0 {
		t.Logf("unexpected stored payment amount=%v; the user's premium group requires %v", orders[0].Money, getWaffoPayMoney(100, "premium", operation_setting.GetQuotaDisplayType(), common.QuotaPerUnit))
	}
	var invitee model.User
	require.NoError(t, model.DB.First(&invitee, 902).Error)
	assert.Equal(t, -10, invitee.Quota)
	var facts int64
	require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
	assert.Zero(t, facts)
}

func TestWalletWaffoCheckoutBindsSelectedMethodIdentity(t *testing.T) {
	for _, scenario := range []struct {
		name, fields string
		automatic    bool
		rejected     bool
	}{
		{name: "selected_method_matches", fields: `"pay_method_index":0,"pay_method_type":"CARD","pay_method_name":"Card"`},
		{name: "reordered_method", fields: `"pay_method_index":0,"pay_method_type":"BANK_TRANSFER","pay_method_name":"Bank"`, rejected: true},
		{name: "changed_method_name", fields: `"pay_method_index":0,"pay_method_type":"CARD","pay_method_name":"Different card"`, rejected: true},
		{name: "automatic_method_matches", fields: `"pay_method_index":0,"pay_method_type":"","pay_method_name":""`, automatic: true},
		{name: "automatic_replaced_by_card", fields: `"pay_method_index":0,"pay_method_type":"","pay_method_name":""`, rejected: true},
		{name: "partial_identity", fields: `"pay_method_index":0,"pay_method_type":"CARD"`, rejected: true},
		{name: "partial_null_identity", fields: `"pay_method_index":0,"pay_method_type":"CARD","pay_method_name":null`, rejected: true},
		{name: "legacy_index_only", fields: `"pay_method_index":0`},
		{name: "null_identity_is_legacy_index_only", fields: `"pay_method_index":0,"pay_method_type":null,"pay_method_name":null`},
		{name: "legacy_type_and_name", fields: `"pay_method_type":"BANK_TRANSFER","pay_method_name":"Bank"`},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			router, _ := walletCheckoutFixture(t)
			oldPrice, oldMin, oldOptions := setting.WaffoUnitPrice, setting.WaffoMinTopUp, common.OptionMap
			t.Cleanup(func() {
				setting.WaffoUnitPrice, setting.WaffoMinTopUp, common.OptionMap = oldPrice, oldMin, oldOptions
			})
			setting.WaffoUnitPrice, setting.WaffoMinTopUp = 1, 1
			common.OptionMap = make(map[string]string)
			methods := []constant.WaffoPayMethod{{PayMethodType: "CARD", PayMethodName: "Card"}, {PayMethodType: "BANK_TRANSFER", PayMethodName: "Bank"}}
			if scenario.automatic {
				methods[0] = constant.WaffoPayMethod{}
			}
			require.NoError(t, setting.SetWaffoPayMethods(methods))
			// An accepted selection reaches order creation. Deliberately fail the
			// SDK's local key validation immediately after that to keep this
			// selection-contract test offline, without replacing the entry point.
			setting.WaffoPrivateKey = "invalid-local-fixture-key"
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestWaffoPay)
			request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":100,`+scenario.fields+`}`))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			var orders []model.TopUp
			require.NoError(t, model.DB.Find(&orders).Error)
			if scenario.rejected {
				assert.Contains(t, response.Body.String(), "Unsupported payment method")
				assert.Empty(t, orders, "a changed selection must not create an order")
			} else {
				assert.Contains(t, response.Body.String(), "Payment configuration error")
				require.Len(t, orders, 1, "matching and legacy selections retain the existing checkout path")
				assert.Equal(t, common.TopUpStatusFailed, orders[0].Status)
				require.NotNil(t, orders[0].CreditedQuota)
				assert.Equal(t, 1000, *orders[0].CreditedQuota)
			}
			var invitee, inviter model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, -10, invitee.Quota)
			assert.Equal(t, 7, inviter.AffQuota)
			var facts int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			assert.Zero(t, facts)
		})
	}
}

func TestWalletDelistingRejectsNewOrdersButSettlesIssuedOrders(t *testing.T) {
	for _, provider := range []string{model.PaymentProviderStripe, model.PaymentProviderCreem, model.PaymentProviderWaffo, model.PaymentProviderWaffoPancake} {
		t.Run(provider, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			original := walletWebhookOrder(t, provider, "issued_wallet_order")
			var handler gin.HandlerFunc
			var body string
			switch provider {
			case model.PaymentProviderStripe:
				setting.StripePriceId = ""
				for _, event := range []struct {
					typeName string
					status   int
				}{
					{"customer.created", http.StatusOK},
					{"checkout.session.completed", http.StatusBadRequest},
				} {
					ack := httptest.NewRecorder()
					router.ServeHTTP(ack, signedWalletWebhookRequest(t, keys, provider, map[string]any{"object": "event", "type": event.typeName}))
					assert.Equal(t, event.status, ack.Code)
				}
				old := stripe.GetBackend(stripe.APIBackend)
				t.Cleanup(func() { stripe.SetBackend(stripe.APIBackend, old) })
				transport := walletCheckoutTransport(func(*http.Request) (*http.Response, error) {
					t.Error("delisted Price reached Stripe")
					return nil, errors.New("unexpected checkout")
				})
				stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{HTTPClient: &http.Client{Transport: transport}, MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false)}))
				handler, body = RequestStripePay, `{"amount":100,"payment_method":"stripe"}`
			case model.PaymentProviderCreem:
				setting.CreemProducts = "[]"
				handler, body = RequestCreemPay, `{"product_id":"fixture","payment_method":"creem"}`
			case model.PaymentProviderWaffo:
				setting.WaffoEnabled = false
				handler, body = RequestWaffoPay, `{"amount":100}`
			case model.PaymentProviderWaffoPancake:
				setting.WaffoPancakeProductID = ""
				handler, body = RequestWaffoPancakePay, `{"amount":100}`
			}
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, handler)
			req := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			denied := httptest.NewRecorder()
			router.ServeHTTP(denied, req)
			assert.NotContains(t, denied.Body.String(), `"message":"success"`)
			var count int64
			require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&count).Error)
			assert.EqualValues(t, 1, count)
			if provider != model.PaymentProviderWaffo {
				subRef := "sub_ref_issued"
				if provider == model.PaymentProviderWaffoPancake {
					subRef = "WAFFO_PANCAKE_SUB-issued"
				}
				// Even a subscription history row in top_ups is not a wallet sale.
				walletWebhookOrder(t, provider, subRef)
				sub := &model.SubscriptionOrder{TradeNo: subRef, UserId: 902, PaymentProvider: provider, Status: common.TopUpStatusPending}
				require.NoError(t, sub.Insert())
				ack := httptest.NewRecorder()
				router.ServeHTTP(ack, walletWebhookRequest(t, keys, provider, subRef, "90", true))
				assert.Equal(t, http.StatusForbidden, ack.Code)
				require.NoError(t, model.DB.First(sub, sub.Id).Error)
				assert.Equal(t, common.TopUpStatusPending, sub.Status)
			}
			for range 2 {
				ack := httptest.NewRecorder()
				router.ServeHTTP(ack, walletWebhookRequest(t, keys, provider, original.TradeNo, "90", true))
				require.Equal(t, http.StatusOK, ack.Code)
				if provider == model.PaymentProviderWaffo {
					assert.JSONEq(t, `{"message":"success"}`, ack.Body.String())
					assert.True(t, waffoutils.Verify(ack.Body.String(), ack.Header().Get("X-SIGNATURE"), keys.PublicKey))
				}
			}
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			require.NoError(t, model.DB.First(original, original.Id).Error)
			assert.Equal(t, common.TopUpStatusSuccess, original.Status)
			assert.Equal(t, 990, buyer.Quota)
			assert.Equal(t, 107, inviter.AffQuota)
			assert.Equal(t, 111, inviter.AffHistoryQuota)
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Where("top_up_id = ?", original.Id).Count(&count).Error)
			assert.EqualValues(t, 1, count)
		})
	}
}

func TestStripeWebhookRequiresCredentialsButNotNewSales(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalAPISecret := setting.StripeApiSecret
	originalWebhookSecret := setting.StripeWebhookSecret
	originalPriceID := setting.StripePriceId
	t.Cleanup(func() {
		setting.StripeApiSecret = originalAPISecret
		setting.StripeWebhookSecret = originalWebhookSecret
		setting.StripePriceId = originalPriceID
	})

	setting.StripeWebhookSecret = ""
	setting.StripeApiSecret = "sk_test_123"
	setting.StripePriceId = "price_123"
	require.False(t, isStripeWebhookEnabled())

	setting.StripeWebhookSecret = "whsec_test"
	require.True(t, isStripeWebhookEnabled())

	setting.StripePriceId = ""
	require.False(t, isStripeTopUpEnabled())
	require.True(t, isStripeWebhookEnabled())
	setting.StripeApiSecret = ""
	require.False(t, isStripeWebhookEnabled())
}

func TestCreemWebhookRequiresCredentialsButNotNewSales(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalAPIKey := setting.CreemApiKey
	originalProducts := setting.CreemProducts
	originalWebhookSecret := setting.CreemWebhookSecret
	t.Cleanup(func() {
		setting.CreemApiKey = originalAPIKey
		setting.CreemProducts = originalProducts
		setting.CreemWebhookSecret = originalWebhookSecret
	})

	setting.CreemWebhookSecret = ""
	setting.CreemApiKey = "creem_api_key"
	setting.CreemProducts = `[{"productId":"prod_123"}]`
	require.False(t, isCreemWebhookEnabled())

	setting.CreemWebhookSecret = "creem_secret"
	require.True(t, isCreemWebhookEnabled())

	setting.CreemProducts = "[]"
	require.False(t, isCreemTopUpEnabled())
	require.True(t, isCreemWebhookEnabled())
	setting.CreemApiKey = ""
	require.False(t, isCreemWebhookEnabled())
}

func TestWaffoWebhookRequiresCredentialsButNotNewSales(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalEnabled := setting.WaffoEnabled
	originalSandbox := setting.WaffoSandbox
	originalAPIKey := setting.WaffoApiKey
	originalPrivateKey := setting.WaffoPrivateKey
	originalPublicCert := setting.WaffoPublicCert
	originalSandboxAPIKey := setting.WaffoSandboxApiKey
	originalSandboxPrivateKey := setting.WaffoSandboxPrivateKey
	originalSandboxPublicCert := setting.WaffoSandboxPublicCert
	t.Cleanup(func() {
		setting.WaffoEnabled = originalEnabled
		setting.WaffoSandbox = originalSandbox
		setting.WaffoApiKey = originalAPIKey
		setting.WaffoPrivateKey = originalPrivateKey
		setting.WaffoPublicCert = originalPublicCert
		setting.WaffoSandboxApiKey = originalSandboxAPIKey
		setting.WaffoSandboxPrivateKey = originalSandboxPrivateKey
		setting.WaffoSandboxPublicCert = originalSandboxPublicCert
	})

	setting.WaffoEnabled = true
	setting.WaffoSandbox = false
	setting.WaffoApiKey = ""
	setting.WaffoPrivateKey = "private"
	setting.WaffoPublicCert = "public"
	require.False(t, isWaffoWebhookEnabled())

	setting.WaffoApiKey = "api"
	require.True(t, isWaffoWebhookEnabled())

	setting.WaffoEnabled = false
	require.False(t, isWaffoTopUpEnabled())
	require.True(t, isWaffoWebhookEnabled())

	setting.WaffoEnabled = true
	setting.WaffoSandbox = true
	setting.WaffoSandboxApiKey = ""
	setting.WaffoSandboxPrivateKey = "sandbox_private"
	setting.WaffoSandboxPublicCert = "sandbox_public"
	require.False(t, isWaffoWebhookEnabled())

	setting.WaffoSandboxApiKey = "sandbox_api"
	require.True(t, isWaffoWebhookEnabled())
}

func TestWaffoPancakeWebhookRequiresCredentialsButNotNewSales(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalMerchantID := setting.WaffoPancakeMerchantID
	originalPrivateKey := setting.WaffoPancakePrivateKey
	originalProductID := setting.WaffoPancakeProductID
	t.Cleanup(func() {
		setting.WaffoPancakeMerchantID = originalMerchantID
		setting.WaffoPancakePrivateKey = originalPrivateKey
		setting.WaffoPancakeProductID = originalProductID
	})

	// Merchant credentials also serve authenticated inquiry; the product is
	// required only for a new wallet checkout.
	setting.WaffoPancakeMerchantID = ""
	setting.WaffoPancakePrivateKey = "private"
	setting.WaffoPancakeProductID = "product"
	require.False(t, isWaffoPancakeWebhookEnabled())

	setting.WaffoPancakeMerchantID = "merchant"
	require.True(t, isWaffoPancakeWebhookEnabled())

	setting.WaffoPancakeProductID = ""
	require.False(t, isWaffoPancakeTopUpEnabled())
	require.True(t, isWaffoPancakeWebhookEnabled())

	setting.WaffoPancakeProductID = "product"
	setting.WaffoPancakePrivateKey = ""
	require.False(t, isWaffoPancakeWebhookEnabled())
}

func TestEpayWebhookRequiresCredentialsButNotNewSales(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalPayAddress := operation_setting.PayAddress
	originalEpayID := operation_setting.EpayId
	originalEpayKey := operation_setting.EpayKey
	paymentSetting := operation_setting.GetPaymentSetting()
	originalSignType := paymentSetting.EpaySignType
	originalMerchantPrivateKey := paymentSetting.EpayMerchantPrivateKey
	originalPlatformPublicKey := paymentSetting.EpayPlatformPublicKey
	originalPayMethods := operation_setting.PayMethods
	t.Cleanup(func() {
		operation_setting.PayAddress = originalPayAddress
		operation_setting.EpayId = originalEpayID
		operation_setting.EpayKey = originalEpayKey
		paymentSetting.EpaySignType = originalSignType
		paymentSetting.EpayMerchantPrivateKey = originalMerchantPrivateKey
		paymentSetting.EpayPlatformPublicKey = originalPlatformPublicKey
		operation_setting.PayMethods = originalPayMethods
	})

	operation_setting.PayAddress = "https://pay.example.com"
	operation_setting.EpayId = "epay_id"
	operation_setting.EpayKey = ""
	paymentSetting.EpaySignType = operation_setting.EpaySignTypeMD5
	operation_setting.PayMethods = []map[string]string{{"type": "alipay"}}
	require.False(t, isEpayWebhookEnabled())
	require.Nil(t, GetEpayClient(), "the SDK does not reject an empty MD5 key by itself")

	operation_setting.EpayKey = "epay_key"
	require.True(t, isEpayWebhookEnabled())

	operation_setting.PayMethods = nil
	require.False(t, isEpayTopUpEnabled())
	require.True(t, isEpayWebhookEnabled())

	// RSA needs both keys, and the MD5 key no longer counts.
	operation_setting.PayMethods = []map[string]string{{"type": "alipay"}}
	paymentSetting.EpaySignType = operation_setting.EpaySignTypeRSA
	paymentSetting.EpayMerchantPrivateKey = "merchant_private_key"
	paymentSetting.EpayPlatformPublicKey = ""
	require.False(t, isEpayWebhookEnabled())

	paymentSetting.EpayPlatformPublicKey = "platform_public_key"
	operation_setting.EpayKey = ""
	require.True(t, isEpayWebhookEnabled())
	require.Nil(t, GetEpayClient(), "invalid historical RSA keys must not produce a usable client")

	paymentSetting.EpaySignType = "unsupported"
	operation_setting.EpayKey = "leftover_md5_key"
	require.False(t, isEpayWebhookEnabled())
	require.Nil(t, GetEpayClient(), "corrupt signing configuration must not fall back to MD5")
}

// epayCallbackCase is one callback sent to every Epay callback endpoint.
type epayCallbackCase struct {
	name         string
	params       map[string]string
	validPending bool
}

// setupEpayCallbackTest configures an Epay gateway and leaves model.DB nil:
// rejected callbacks and valid non-success events must never reach settlement,
// so an accidental attempt to settle fails the test.
func setupEpayCallbackTest(t *testing.T) {
	t.Helper()
	confirmPaymentComplianceForTest(t)
	originalPayAddress := operation_setting.PayAddress
	originalEpayID := operation_setting.EpayId
	originalEpayKey := operation_setting.EpayKey
	paymentSetting := operation_setting.GetPaymentSetting()
	originalSignType := paymentSetting.EpaySignType
	originalMerchantPrivateKey := paymentSetting.EpayMerchantPrivateKey
	originalPlatformPublicKey := paymentSetting.EpayPlatformPublicKey
	originalPayMethods := operation_setting.PayMethods
	originalServerAddress := system_setting.ServerAddress
	originalDB := model.DB
	t.Cleanup(func() {
		operation_setting.PayAddress = originalPayAddress
		operation_setting.EpayId = originalEpayID
		operation_setting.EpayKey = originalEpayKey
		paymentSetting.EpaySignType = originalSignType
		paymentSetting.EpayMerchantPrivateKey = originalMerchantPrivateKey
		paymentSetting.EpayPlatformPublicKey = originalPlatformPublicKey
		operation_setting.PayMethods = originalPayMethods
		system_setting.ServerAddress = originalServerAddress
		model.DB = originalDB
	})
	operation_setting.PayAddress = "https://pay.example.com"
	operation_setting.EpayId = "epay_id"
	operation_setting.PayMethods = []map[string]string{{"type": "alipay"}}
	system_setting.ServerAddress = "https://dashboard.example.com"
	model.DB = nil
}

// assertEpayCallbacksVerifyBeforeSettlement sends each callback to the top-up
// and subscription endpoints by GET and POST. Only a valid pending callback is
// accepted; every other callback is rejected.
func assertEpayCallbacksVerifyBeforeSettlement(t *testing.T, cases []epayCallbackCase) {
	t.Helper()
	endpoints := []struct {
		name             string
		path             string
		handler          gin.HandlerFunc
		status           int
		rejectedBody     string
		pendingBody      string
		rejectedLocation string
		pendingLocation  string
	}{
		{
			name: "topup notify", path: "/api/user/epay/notify", handler: EpayNotify,
			status: http.StatusOK, rejectedBody: "fail", pendingBody: "success",
		},
		{
			name: "subscription notify", path: "/api/subscription/epay/notify", handler: SubscriptionEpayNotify,
			status: http.StatusOK, rejectedBody: "fail", pendingBody: "fail",
		},
		{
			name: "subscription return", path: "/api/subscription/epay/return", handler: SubscriptionEpayReturn,
			status:           http.StatusFound,
			rejectedLocation: "https://dashboard.example.com/wallet?pay=fail",
			pendingLocation:  "https://dashboard.example.com/wallet?pay=pending",
		},
	}
	router := gin.New()
	for _, endpoint := range endpoints {
		router.Any(endpoint.path, endpoint.handler)
	}
	for _, endpoint := range endpoints {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			for _, tc := range cases {
				t.Run(endpoint.name+"/"+method+"/"+tc.name, func(t *testing.T) {
					params := url.Values{}
					for key, value := range tc.params {
						params.Set(key, value)
					}
					request := httptest.NewRequest(method, endpoint.path+"?"+params.Encode(), nil)
					if method == http.MethodPost {
						request = httptest.NewRequest(method, endpoint.path, strings.NewReader(params.Encode()))
						request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					}
					recorder := httptest.NewRecorder()
					require.NotPanics(t, func() { router.ServeHTTP(recorder, request) })
					assert.Equal(t, endpoint.status, recorder.Code)
					wantBody, wantLocation := endpoint.rejectedBody, endpoint.rejectedLocation
					if tc.validPending {
						wantBody, wantLocation = endpoint.pendingBody, endpoint.pendingLocation
					}
					if wantBody != "" {
						assert.Equal(t, wantBody, recorder.Body.String())
					}
					assert.Equal(t, wantLocation, recorder.Header().Get("Location"))
				})
			}
		}
	}
}

// newEpayRSAKeyPairForTest returns a throwaway key pair as single-line Base64
// text, the format Epay merchant consoles show.
func newEpayRSAKeyPairForTest(t *testing.T) (string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	privateDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	publicDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(privateDER), base64.StdEncoding.EncodeToString(publicDER)
}

func TestEpayCallbacksVerifyBeforeSettlement(t *testing.T) {
	setupEpayCallbackTest(t)
	paymentSetting := operation_setting.GetPaymentSetting()
	paymentSetting.EpaySignType = operation_setting.EpaySignTypeMD5
	operation_setting.EpayKey = "test-key"
	require.True(t, isEpayWebhookEnabled())

	// Both ambiguous maps below had this same valid signing string in v0.0.4.
	// This must fail because of parameter ambiguity, not a mismatched signature.
	ambiguousSign := epay.MD5String("money=1.00&name=item&out_trade_no=other&out_trade_no=order&pid=epay_id&trade_status=TRADE_SUCCESS&type=alipay", "test-key")
	pendingSign := epay.MD5String("money=1.00&name=item%26other&out_trade_no=order&pid=epay_id&trade_status=WAIT_BUYER_PAY&type=alipay", "test-key")
	rows := []struct {
		name         string
		productName  string
		tradeNo      string
		status       string
		sign         string
		validPending bool
	}{
		{"separator in product name", "item&out_trade_no=other", "order", epay.StatusTradeSuccess, ambiguousSign, false},
		{"separator in order number", "item", "other&out_trade_no=order", epay.StatusTradeSuccess, ambiguousSign, false},
		{"invalid signature", "item", "order", epay.StatusTradeSuccess, "invalid", false},
		{"missing signature", "item", "order", epay.StatusTradeSuccess, "", false},
		{"valid pending with literal percent escape", "item%26other", "order", "WAIT_BUYER_PAY", pendingSign, true},
	}
	cases := make([]epayCallbackCase, 0, len(rows))
	for _, row := range rows {
		params := map[string]string{
			"pid": "epay_id", "type": "alipay", "money": "1.00",
			"name": row.productName, "out_trade_no": row.tradeNo,
			"trade_status": row.status, "sign_type": "MD5",
		}
		if row.sign != "" {
			params["sign"] = row.sign
		}
		cases = append(cases, epayCallbackCase{name: row.name, params: params, validPending: row.validPending})
	}
	assertEpayCallbacksVerifyBeforeSettlement(t, cases)
}

func TestEpayRSAModeSignsOrdersAndVerifiesCallbacks(t *testing.T) {
	setupEpayCallbackTest(t)
	paymentSetting := operation_setting.GetPaymentSetting()
	merchantPrivateKey, merchantPublicKey := newEpayRSAKeyPairForTest(t)
	platformPrivateKey, platformPublicKey := newEpayRSAKeyPairForTest(t)
	paymentSetting.EpaySignType = operation_setting.EpaySignTypeRSA
	// A leftover MD5 key must not be accepted once RSA is selected.
	operation_setting.EpayKey = "test-key"
	paymentSetting.EpayMerchantPrivateKey = merchantPrivateKey
	paymentSetting.EpayPlatformPublicKey = platformPublicKey
	require.True(t, isEpayWebhookEnabled())

	client := GetEpayClient()
	require.NotNil(t, client)
	notifyURL, err := url.Parse("https://dashboard.example.com/api/user/epay/notify")
	require.NoError(t, err)
	returnURL, err := url.Parse("https://dashboard.example.com/usage-logs")
	require.NoError(t, err)
	paymentURL, order, err := client.Purchase(&epay.PurchaseArgs{
		Type: "alipay", ServiceTradeNo: "order", Name: "TUC1", Money: "1.00",
		Device: epay.PC, NotifyUrl: notifyURL, ReturnUrl: returnURL,
	})
	require.NoError(t, err)
	assert.Equal(t, "https://pay.example.com/api/pay/submit", paymentURL)
	assert.Equal(t, epay.SignTypeRSA, order["sign_type"])

	// The platform side holds the merchant public key and signs callbacks with its own private key.
	platform, err := epay.NewClient(&epay.Config{
		PartnerID: "epay_id", SignType: epay.SignTypeRSA,
		MerchantPrivateKey: platformPrivateKey, PlatformPublicKey: merchantPublicKey,
	}, "https://pay.example.com")
	require.NoError(t, err)
	verifiedOrder, err := platform.Verify(order)
	require.NoError(t, err)
	assert.True(t, verifiedOrder.VerifyStatus)

	pending, err := platform.SignParams(map[string]string{
		"type": "alipay", "money": "1.00", "name": "item", "out_trade_no": "order", "trade_status": "WAIT_BUYER_PAY",
	})
	require.NoError(t, err)
	paidFields := map[string]string{
		"type": "alipay", "money": "1.00", "name": "item", "out_trade_no": "order", "trade_status": epay.StatusTradeSuccess,
	}
	paid, err := platform.SignParams(paidFields)
	require.NoError(t, err)
	tampered := maps.Clone(paid)
	tampered["money"] = "100.00"
	merchantSigned, err := client.SignParams(paidFields)
	require.NoError(t, err)
	md5Client, err := epay.NewClient(&epay.Config{PartnerID: "epay_id", Key: "test-key"}, "https://pay.example.com")
	require.NoError(t, err)
	md5Signed, err := md5Client.SignParams(paidFields)
	require.NoError(t, err)
	unsigned := maps.Clone(paid)
	delete(unsigned, "sign")

	assertEpayCallbacksVerifyBeforeSettlement(t, []epayCallbackCase{
		{name: "valid pending signed by platform", params: pending, validPending: true},
		{name: "tampered amount", params: tampered},
		{name: "signed with merchant key", params: merchantSigned},
		{name: "MD5 signature in RSA mode", params: md5Signed},
		{name: "missing signature", params: unsigned},
	})
}

func TestSubscriptionEpayCallbacksBindMerchantAndQuotedAmount(t *testing.T) {
	merchantPrivate, merchantPublic := newEpayRSAKeyPairForTest(t)
	platformPrivate, platformPublic := newEpayRSAKeyPairForTest(t)
	for _, signType := range []string{epay.SignTypeMD5, epay.SignTypeRSA} {
		for _, endpoint := range []struct {
			name    string
			handler gin.HandlerFunc
		}{
			{"notify", SubscriptionEpayNotify},
			{"return", SubscriptionEpayReturn},
		} {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				t.Run(signType+"/"+endpoint.name+"/"+method, func(t *testing.T) {
					router, _ := walletWebhookFixture(t)
					sqlDB, err := model.DB.DB()
					require.NoError(t, err)
					sqlDB.SetMaxOpenConns(2)
					require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}, &model.UserSubscription{}))
					plan := model.SubscriptionPlan{Id: 904, Title: "Epay payment proof fixture", PriceAmount: 99.90, Enabled: true, DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1}
					require.NoError(t, model.DB.Create(&plan).Error)
					model.InvalidateSubscriptionPlanCache(plan.Id)
					t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(plan.Id) })
					// The original checkout formats its stored price to two decimals.
					// A later plan price must neither reject that quote nor replace it.
					order := model.SubscriptionOrder{UserId: 902, PlanId: plan.Id, Money: 12.346, TradeNo: "SUBUSR902NO-proof", PaymentProvider: model.PaymentProviderEpay, PaymentMethod: "alipay", Status: common.TopUpStatusPending}
					require.NoError(t, model.DB.Create(&order).Error)
					payment := operation_setting.GetPaymentSetting()
					payment.EpaySignType = signType
					payment.EpayMerchantPrivateKey, payment.EpayPlatformPublicKey = merchantPrivate, platformPublic
					platform, err := epay.NewClient(&epay.Config{PartnerID: operation_setting.EpayId, Key: operation_setting.EpayKey, SignType: signType, MerchantPrivateKey: platformPrivate, PlatformPublicKey: merchantPublic}, operation_setting.PayAddress)
					require.NoError(t, err)
					router.Any("/subscription", endpoint.handler)
					settled := false
					var firstPayload string
					var firstCompleted int64
					const privateQuery = "private-subscription-callback-query"
					output := walletPaymentLogCapture(t)
					for _, step := range []struct {
						name, merchant, money string
						success               bool
					}{
						{"another merchant", "other_merchant", "12.35", false},
						{"missing merchant", "", "12.35", false},
						{"underpaid", "epay_fixture", "12.34", false},
						{"overpaid", "epay_fixture", "12.36", false},
						{"zero", "epay_fixture", "0", false},
						{"negative", "epay_fixture", "-12.35", false},
						{"invalid", "epay_fixture", "NaN", false},
						{"current price", "epay_fixture", "99.90", false},
						{"original quote", "epay_fixture", "12.35", true},
						{"wrong merchant replay", "other_merchant", "12.35", false},
						{"wrong amount replay", "epay_fixture", "12.34", false},
						{"duplicate", "epay_fixture", "12.35", true},
					} {
						platform.Config.PartnerID = step.merchant
						signed, err := platform.SignParams(map[string]string{"type": "alipay", "name": "fixture", "money": step.money, "out_trade_no": order.TradeNo, "trade_status": epay.StatusTradeSuccess, "private_query": privateQuery})
						require.NoError(t, err, step.name)
						verified, err := GetEpayClient().Verify(signed)
						require.NoError(t, err, step.name)
						require.True(t, verified.VerifyStatus, "the callback has a genuine platform signature: %s", step.name)
						form := url.Values{}
						for key, value := range signed {
							form.Set(key, value)
						}
						request := httptest.NewRequest(method, "/subscription?"+form.Encode(), nil)
						if method == http.MethodPost {
							request = httptest.NewRequest(method, "/subscription", strings.NewReader(form.Encode()))
							request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
						}
						recorder := httptest.NewRecorder()
						router.ServeHTTP(recorder, request)
						assert.NotContains(t, output.String(), privateQuery, step.name)
						assert.NotContains(t, output.String(), signed["sign"], step.name)
						if step.merchant != operation_setting.EpayId {
							assert.Contains(t, output.String(), order.TradeNo, "merchant rejection remains diagnosable: %s", step.name)
						}
						wantResult := "fail"
						if step.success {
							wantResult = "success"
						}
						if endpoint.name == "notify" {
							assert.Equal(t, http.StatusOK, recorder.Code, step.name)
							assert.Equal(t, wantResult, recorder.Body.String(), step.name)
						} else {
							assert.Equal(t, http.StatusFound, recorder.Code, step.name)
							assert.Equal(t, paymentReturnPath("/wallet?pay="+wantResult), recorder.Header().Get("Location"), step.name)
						}
						require.NoError(t, model.DB.First(&order, order.Id).Error)
						if step.success && !settled {
							firstPayload, firstCompleted = order.ProviderPayload, order.CompleteTime
							settled = true
						}
						var subscriptions, rebates, displayedTopUps int64
						require.NoError(t, model.DB.Model(&model.UserSubscription{}).Count(&subscriptions).Error)
						require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
						require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&displayedTopUps).Error)
						if settled {
							assert.Equal(t, common.TopUpStatusSuccess, order.Status, step.name)
							assert.EqualValues(t, 1, subscriptions, step.name)
							assert.EqualValues(t, 1, displayedTopUps, step.name)
							assert.Equal(t, firstPayload, order.ProviderPayload, step.name)
							assert.Equal(t, firstCompleted, order.CompleteTime, step.name)
						} else {
							assert.Equal(t, common.TopUpStatusPending, order.Status, step.name)
							assert.Zero(t, subscriptions, step.name)
							assert.Zero(t, displayedTopUps, step.name)
						}
						assert.Zero(t, rebates, "subscriptions must never award a wallet rebate: %s", step.name)
						var invitee, inviter model.User
						require.NoError(t, model.DB.First(&invitee, 902).Error)
						require.NoError(t, model.DB.First(&inviter, 901).Error)
						assert.Equal(t, -10, invitee.Quota, step.name)
						assert.Equal(t, 7, inviter.AffQuota, step.name)
					}
				})
			}
		}
	}
}

func TestUpdateOptionValidatesEpaySignSettings(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Option{}))
	originalOptionMap := common.OptionMap
	paymentSetting := operation_setting.GetPaymentSetting()
	originalSignType := paymentSetting.EpaySignType
	originalMerchantPrivateKey := paymentSetting.EpayMerchantPrivateKey
	originalPlatformPublicKey := paymentSetting.EpayPlatformPublicKey
	t.Cleanup(func() {
		common.OptionMap = originalOptionMap
		paymentSetting.EpaySignType = originalSignType
		paymentSetting.EpayMerchantPrivateKey = originalMerchantPrivateKey
		paymentSetting.EpayPlatformPublicKey = originalPlatformPublicKey
	})
	// A site upgraded from an MD5-only release has no saved RSA settings.
	common.OptionMap = map[string]string{
		operation_setting.EpaySignTypeOptionKey:           operation_setting.EpaySignTypeMD5,
		operation_setting.EpayMerchantPrivateKeyOptionKey: "",
		operation_setting.EpayPlatformPublicKeyOptionKey:  "",
	}
	paymentSetting.EpaySignType = operation_setting.EpaySignTypeMD5
	paymentSetting.EpayMerchantPrivateKey = ""
	paymentSetting.EpayPlatformPublicKey = ""
	signTypeKey := operation_setting.EpaySignTypeOptionKey
	privateKeyKey := operation_setting.EpayMerchantPrivateKeyOptionKey
	publicKeyKey := operation_setting.EpayPlatformPublicKeyOptionKey
	merchantPrivateKey, _ := newEpayRSAKeyPairForTest(t)
	_, platformPublicKey := newEpayRSAKeyPairForTest(t)
	const privateKeyError = "The Epay merchant private key is missing or invalid"
	const publicKeyError = "The Epay platform public key is missing or invalid"

	steps := []struct {
		name      string
		key       string
		value     string
		wantError string
	}{
		{"unknown signature type", signTypeKey, "SHA1", "Epay signature type must be MD5 or RSA"},
		{"RSA before keys are saved", signTypeKey, "RSA", privateKeyError},
		{"malformed private key", privateKeyKey, "not a key", privateKeyError},
		{"public key in the private key field", privateKeyKey, platformPublicKey, privateKeyError},
		{"save private key", privateKeyKey, merchantPrivateKey, ""},
		{"RSA before the public key is saved", signTypeKey, "RSA", publicKeyError},
		{"private key in the public key field", publicKeyKey, merchantPrivateKey, publicKeyError},
		{"save public key", publicKeyKey, platformPublicKey, ""},
		{"switch to RSA", signTypeKey, "RSA", ""},
		{"clear private key while RSA is active", privateKeyKey, "", privateKeyError},
		{"switch back to MD5", signTypeKey, "MD5", ""},
	}
	for _, step := range steps {
		err := model.UpdateOption(step.key, step.value)
		if step.wantError == "" {
			require.NoError(t, err, step.name)
			continue
		}
		require.Error(t, err, step.name)
		assert.Equal(t, step.wantError, err.Error(), step.name)
	}
	assert.Equal(t, operation_setting.EpaySignTypeMD5, paymentSetting.EpaySignType)
	assert.Equal(t, merchantPrivateKey, paymentSetting.EpayMerchantPrivateKey)
	assert.Equal(t, platformPublicKey, paymentSetting.EpayPlatformPublicKey)

	// The private key is never sent back to the settings page; the public key may be.
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/option/", nil)
	GetOptions(context)
	var response struct {
		Success bool           `json:"success"`
		Data    []model.Option `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	returned := make(map[string]string, len(response.Data))
	for _, option := range response.Data {
		returned[option.Key] = option.Value
	}
	assert.Equal(t, operation_setting.EpaySignTypeMD5, returned[signTypeKey])
	assert.Equal(t, platformPublicKey, returned[publicKeyKey])
	assert.NotContains(t, returned, privateKeyKey)
}

func TestWalletEpayCallbackRequiresQuotedOrderAmount(t *testing.T) {
	for _, tc := range []struct {
		name          string
		money         float64
		callbackMoney string
		legacy        bool
		wantSuccess   bool
	}{
		{"underpaid", 100, "90.00", false, false},
		{"overpaid", 100, "101.00", false, false},
		{"zero", 100, "0.00", false, false},
		{"exact", 100, "100.00", false, true},
		{"discount_already_in_quote", 90, "90.00", false, true},
		{"checkout_rounds_down", 12.344, "12.34", false, true},
		{"checkout_rounds_up", 12.346, "12.35", false, true},
		{"legacy_exact", 100, "100.00", true, true},
		{"legacy_wrong_amount", 100, "90.00", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			order := walletWebhookOrder(t, model.PaymentProviderEpay, "epay-amount-binding")
			updates := map[string]any{"money": tc.money}
			if tc.legacy {
				updates["credited_quota"] = nil
			}
			require.NoError(t, model.DB.Model(order).Updates(updates).Error)
			// Current pricing must not replace the original order's signed price.
			oldPrice := operation_setting.Price
			operation_setting.Price = 2
			t.Cleanup(func() { operation_setting.Price = oldPrice })
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, walletWebhookRequest(t, keys, model.PaymentProviderEpay, order.TradeNo, tc.callbackMoney, true))
			var invitee model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			var facts int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			if tc.wantSuccess {
				assert.Equal(t, "success", recorder.Body.String())
				assert.Equal(t, 990, invitee.Quota)
				assert.EqualValues(t, 1, facts)
			} else {
				assert.Equal(t, "fail", recorder.Body.String())
				assert.Equal(t, -10, invitee.Quota)
				assert.Zero(t, facts)
				reloaded, err := model.GetTopUpByTradeNoWithError(order.TradeNo)
				require.NoError(t, err)
				assert.Equal(t, common.TopUpStatusPending, reloaded.Status)
			}
			for range 2 {
				retry := httptest.NewRecorder()
				router.ServeHTTP(retry, walletWebhookRequest(t, keys, model.PaymentProviderEpay, order.TradeNo, strconv.FormatFloat(tc.money, 'f', 2, 64), true))
				assert.Equal(t, "success", retry.Body.String())
			}
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			assert.Equal(t, 990, invitee.Quota)
			assert.EqualValues(t, 1, facts)
		})
	}
}

func TestWalletEpayCallbackRequiresConfiguredMerchant(t *testing.T) {
	merchantPrivate, merchantPublic := newEpayRSAKeyPairForTest(t)
	platformPrivate, platformPublic := newEpayRSAKeyPairForTest(t)
	for _, signType := range []string{epay.SignTypeMD5, epay.SignTypeRSA} {
		for _, merchant := range []string{"", " ", "another_merchant", "epay_fixture"} {
			t.Run(fmt.Sprintf("%s/merchant_%q", signType, merchant), func(t *testing.T) {
				router, _ := walletWebhookFixture(t)
				router.GET("/epay", EpayNotify)
				order := walletWebhookOrder(t, model.PaymentProviderEpay, "epay-merchant-binding")
				payment := operation_setting.GetPaymentSetting()
				payment.EpaySignType = signType
				payment.EpayMerchantPrivateKey, payment.EpayPlatformPublicKey = merchantPrivate, platformPublic
				platform, err := epay.NewClient(&epay.Config{PartnerID: merchant, Key: operation_setting.EpayKey, SignType: signType, MerchantPrivateKey: platformPrivate, PlatformPublicKey: merchantPublic}, operation_setting.PayAddress)
				require.NoError(t, err)
				const privateQuery = "private-wallet-callback-query"
				params := map[string]string{
					"type": "alipay", "name": "fixture", "money": "100.00", "private_query": privateQuery,
					"out_trade_no": order.TradeNo, "trade_status": epay.StatusTradeSuccess,
				}
				signed, err := platform.SignParams(params)
				require.NoError(t, err)
				verified, err := GetEpayClient().Verify(signed)
				require.NoError(t, err)
				require.True(t, verified.VerifyStatus, "merchant binding must be checked after real signature verification")
				form := url.Values{}
				for key, value := range signed {
					form.Set(key, value)
				}
				output := walletPaymentLogCapture(t)
				request := httptest.NewRequest(http.MethodGet, "/epay?"+form.Encode(), nil)
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				assert.NotContains(t, output.String(), privateQuery)
				assert.NotContains(t, output.String(), signed["sign"])
				assert.Contains(t, output.String(), order.TradeNo, "callback outcome remains diagnosable")
				var invitee model.User
				require.NoError(t, model.DB.First(&invitee, 902).Error)
				var facts int64
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
				if merchant != operation_setting.EpayId {
					assert.Equal(t, "fail", recorder.Body.String())
					assert.Equal(t, -10, invitee.Quota)
					assert.Zero(t, facts)
					require.NoError(t, model.DB.First(order, order.Id).Error)
					assert.Equal(t, common.TopUpStatusPending, order.Status)
				} else {
					assert.Equal(t, "success", recorder.Body.String())
					assert.Equal(t, 990, invitee.Quota)
					assert.EqualValues(t, 1, facts)
				}
				// The original order remains recoverable by the matching merchant;
				// a replay after success cannot credit either wallet a second time.
				platform.Config.PartnerID = operation_setting.EpayId
				signed, err = platform.SignParams(params)
				require.NoError(t, err)
				for key, value := range signed {
					form.Set(key, value)
				}
				for range 2 {
					retry := httptest.NewRecorder()
					request := httptest.NewRequest(http.MethodPost, "/epay", strings.NewReader(form.Encode()))
					request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					router.ServeHTTP(retry, request)
					assert.Equal(t, "success", retry.Body.String())
				}
				require.NoError(t, model.DB.First(&invitee, 902).Error)
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
				assert.Equal(t, 990, invitee.Quota)
				assert.EqualValues(t, 1, facts)
			})
		}
	}
}

func TestWalletEpaySigningSwitchPreservesFrozenAndHistoricalSettlement(t *testing.T) {
	merchantPrivate, merchantPublic := newEpayRSAKeyPairForTest(t)
	platformPrivate, platformPublic := newEpayRSAKeyPairForTest(t)
	for _, tc := range []struct {
		name        string
		legacy      bool
		manualFirst bool
		wantQuota   int
	}{
		{name: "frozen_order", wantQuota: 1000},
		{name: "historical_pending", legacy: true, wantQuota: 2000},
		{name: "manual_completion_then_callback", manualFirst: true, wantQuota: 1000},
		{name: "historical_manual_then_callback", legacy: true, manualFirst: true, wantQuota: 2000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			order := walletWebhookOrder(t, model.PaymentProviderEpay, "epay-signature-switch")
			if tc.legacy {
				require.NoError(t, model.DB.Model(order).Update("credited_quota", nil).Error)
			}
			oldMD5Callback := walletWebhookRequest(t, keys, model.PaymentProviderEpay, order.TradeNo, "100.00", true)
			payment := operation_setting.GetPaymentSetting()
			payment.EpaySignType = operation_setting.EpaySignTypeRSA
			payment.EpayMerchantPrivateKey, payment.EpayPlatformPublicKey = merchantPrivate, platformPublic
			common.QuotaPerUnit = 20
			platform, err := epay.NewClient(&epay.Config{
				PartnerID: operation_setting.EpayId, SignType: epay.SignTypeRSA,
				MerchantPrivateKey: platformPrivate, PlatformPublicKey: merchantPublic,
			}, operation_setting.PayAddress)
			require.NoError(t, err)
			// Switching modes does not permit an old MD5 signature to bypass RSA.
			// Pending orders must be resolved under matching merchant configuration.
			response := httptest.NewRecorder()
			router.ServeHTTP(response, oldMD5Callback)
			assert.Equal(t, "fail", response.Body.String())
			var originalAudit string
			var originalCompleted int64
			for _, step := range []string{"wrong_amount", "wrong_merchant", "pending", "success", "duplicate"} {
				if step == "success" && tc.manualFirst {
					body, err := common.Marshal(map[string]string{"trade_no": order.TradeNo})
					require.NoError(t, err)
					request := httptest.NewRequest(http.MethodPost, "/manual", bytes.NewReader(body))
					request.Header.Set("Content-Type", "application/json")
					manual := httptest.NewRecorder()
					router.ServeHTTP(manual, request)
					require.Contains(t, manual.Body.String(), `"success":true`)
				}
				fields := map[string]string{
					"pid": operation_setting.EpayId, "type": "alipay", "name": "fixture", "money": "100.00",
					"out_trade_no": order.TradeNo, "trade_status": epay.StatusTradeSuccess,
				}
				switch step {
				case "wrong_amount":
					fields["money"] = "99.99"
				case "wrong_merchant":
					fields["pid"] = "other_merchant"
				case "pending":
					fields["trade_status"] = "WAIT_BUYER_PAY"
				case "duplicate":
					common.QuotaPerUnit = 30
					require.NoError(t, model.SaveReferralRebateRule(model.ReferralRebateRule{Enabled: true, RateBPS: 9000, ValidDays: 365}))
				}
				platform.Config.PartnerID = fields["pid"]
				signed, err := platform.SignParams(fields)
				require.NoError(t, err)
				verified, err := GetEpayClient().Verify(signed)
				require.NoError(t, err)
				require.True(t, verified.VerifyStatus, "payment proof checks follow RSA signature verification")
				form := url.Values{}
				for key, value := range signed {
					form.Set(key, value)
				}
				request := httptest.NewRequest(http.MethodPost, "/epay", strings.NewReader(form.Encode()))
				request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				wantResponse := "success"
				if step == "wrong_amount" || step == "wrong_merchant" {
					wantResponse = "fail"
				}
				assert.Equal(t, wantResponse, response.Body.String(), step)
				var invitee, inviter model.User
				require.NoError(t, model.DB.First(&invitee, 902).Error)
				require.NoError(t, model.DB.First(&inviter, 901).Error)
				require.NoError(t, model.DB.First(order, order.Id).Error)
				var rebates []model.ReferralRebate
				require.NoError(t, model.DB.Find(&rebates).Error)
				if step != "success" && step != "duplicate" {
					assert.Equal(t, common.TopUpStatusPending, order.Status, step)
					assert.Equal(t, -10, invitee.Quota, step)
					assert.Equal(t, 7, inviter.AffQuota, step)
					assert.Empty(t, rebates, step)
					continue
				}
				require.Equal(t, common.TopUpStatusSuccess, order.Status, step)
				require.NotNil(t, order.CreditedQuota)
				assert.Equal(t, tc.wantQuota, *order.CreditedQuota, step)
				assert.Equal(t, tc.wantQuota-10, invitee.Quota, step)
				assert.Equal(t, 7+tc.wantQuota/10, inviter.AffQuota, step)
				assert.Equal(t, 11+tc.wantQuota/10, inviter.AffHistoryQuota, step)
				require.Len(t, rebates, 1)
				assert.EqualValues(t, tc.wantQuota, rebates[0].CreditedQuota)
				assert.EqualValues(t, tc.wantQuota/10, rebates[0].RewardQuota)
				settlement, err := order.GetSettlementAudit()
				require.NoError(t, err)
				require.NotNil(t, settlement)
				wantSource := "payment"
				if tc.manualFirst {
					wantSource = "manual"
					require.NotNil(t, settlement.Operator)
					assert.Equal(t, 999, settlement.Operator.ID)
				}
				assert.Equal(t, wantSource, settlement.Source)
				if step == "success" {
					originalAudit, originalCompleted = *order.SettlementAudit, order.CompleteTime
				} else {
					assert.Equal(t, originalAudit, *order.SettlementAudit)
					assert.Equal(t, originalCompleted, order.CompleteTime)
				}
			}
		})
	}
}

func TestWalletEpaySigningBatchRotationPreservesPendingOrder(t *testing.T) {
	router, _ := walletWebhookFixture(t)
	oldOptions := common.OptionMap
	common.OptionMap = make(map[string]string)
	maps.Copy(common.OptionMap, oldOptions)
	t.Cleanup(func() { common.OptionMap = oldOptions })
	payment := operation_setting.GetPaymentSetting()
	merchantPrivate, merchantPublic := newEpayRSAKeyPairForTest(t)
	platformPrivate, platformPublic := newEpayRSAKeyPairForTest(t)
	nextPrivate, nextPublic := newEpayRSAKeyPairForTest(t)
	keys := []string{operation_setting.EpaySignTypeOptionKey, operation_setting.EpayMerchantPrivateKeyOptionKey, operation_setting.EpayPlatformPublicKeyOptionKey}
	initial := map[string]string{keys[0]: operation_setting.EpaySignTypeRSA, keys[1]: merchantPrivate, keys[2]: platformPublic}
	rotated := map[string]string{keys[0]: operation_setting.EpaySignTypeRSA, keys[1]: merchantPrivate, keys[2]: nextPublic}
	order := walletWebhookOrder(t, model.PaymentProviderEpay, "epay-batch-rotation")

	// A legacy database without signing rows cannot inherit a node's stale RSA
	// keys. Reload retains the documented MD5 default without writing new rows.
	payment.EpaySignType, payment.EpayMerchantPrivateKey, payment.EpayPlatformPublicKey = "RSA", merchantPrivate, platformPublic
	require.NoError(t, model.LoadOptionsFromDatabase())
	assert.Equal(t, operation_setting.EpaySignTypeMD5, payment.EpaySignType)
	assert.Empty(t, payment.EpayMerchantPrivateKey)
	assert.Empty(t, payment.EpayPlatformPublicKey)

	invalid := maps.Clone(initial)
	invalid[keys[2]] = "invalid-public-key"
	require.Error(t, model.UpdateOptionsBulk(invalid))
	var rows []model.Option
	require.NoError(t, model.DB.Where(map[string]any{"key": keys}).Find(&rows).Error)
	assert.Empty(t, rows, "rejected first configuration must not leave partial signing rows")
	require.NoError(t, model.UpdateOptionsBulk(initial))

	// Fault the public-key write after the complete candidate has been checked.
	// Earlier writes in this batch must roll back with it, and runtime proof
	// verification must keep the old public key until a successful commit.
	fault := errors.New("isolated Epay key rotation write failure")
	var failedWrites atomic.Int32
	require.NoError(t, model.DB.Callback().Update().After("gorm:update").Register("test:epay_rotation_write_failure", func(tx *gorm.DB) {
		option, ok := tx.Statement.Dest.(*model.Option)
		if ok && option.Key == keys[2] {
			failedWrites.Add(1)
			tx.AddError(fault)
		}
	}))
	t.Cleanup(func() { _ = model.DB.Callback().Update().Remove("test:epay_rotation_write_failure") })
	require.ErrorIs(t, model.UpdateOptionsBulk(rotated), fault)
	require.EqualValues(t, 1, failedWrites.Load())
	require.NoError(t, model.DB.Callback().Update().Remove("test:epay_rotation_write_failure"))

	for _, stage := range []string{"failed_rotation", "successful_single_key_rotation", "stale_node_clear_rejected"} {
		t.Run(stage, func(t *testing.T) {
			want := initial
			if stage == "successful_single_key_rotation" {
				require.NoError(t, model.UpdateOption(keys[2], nextPublic))
				want = rotated
			} else if stage == "stale_node_clear_rejected" {
				// A stale node's MD5 state cannot remove a key required by the
				// durable RSA mode. This simulates stale state, not a second process.
				payment.EpaySignType = operation_setting.EpaySignTypeMD5
				require.Error(t, model.UpdateOption(keys[1], ""))
				require.NoError(t, model.LoadOptionsFromDatabase())
				want = rotated
			}
			require.NoError(t, model.DB.Where(map[string]any{"key": keys}).Find(&rows).Error)
			stored := make(map[string]string, len(rows))
			for _, row := range rows {
				stored[row.Key] = row.Value
			}
			assert.Equal(t, want, stored)
			assert.Equal(t, want[keys[0]], payment.EpaySignType)
			assert.Equal(t, want[keys[1]], payment.EpayMerchantPrivateKey)
			assert.Equal(t, want[keys[2]], payment.EpayPlatformPublicKey)

			for _, signer := range []struct{ name, private string }{{"old", platformPrivate}, {"new", nextPrivate}} {
				platform, err := epay.NewClient(&epay.Config{PartnerID: operation_setting.EpayId, SignType: epay.SignTypeRSA,
					MerchantPrivateKey: signer.private, PlatformPublicKey: merchantPublic}, operation_setting.PayAddress)
				require.NoError(t, err)
				fields, err := platform.SignParams(map[string]string{"pid": operation_setting.EpayId, "type": "alipay", "money": "100.00",
					"name": "rotation fixture", "out_trade_no": order.TradeNo, "trade_status": "WAIT_BUYER_PAY"})
				require.NoError(t, err)
				form := url.Values{}
				for key, value := range fields {
					form.Set(key, value)
				}
				request := httptest.NewRequest(http.MethodPost, "/epay", strings.NewReader(form.Encode()))
				request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				accepted := stage == "failed_rotation" && signer.name == "old" || stage != "failed_rotation" && signer.name == "new"
				if accepted {
					assert.Equal(t, "success", response.Body.String())
				} else {
					assert.Equal(t, "fail", response.Body.String())
				}
			}
			require.NoError(t, model.DB.First(order, order.Id).Error)
			assert.Equal(t, common.TopUpStatusPending, order.Status, "configuration changes and unpaid callbacks must preserve the original order")
		})
	}

	// Switching back to MD5 and clearing RSA keys is one valid atomic change.
	require.NoError(t, model.UpdateOptionsBulk(map[string]string{keys[0]: operation_setting.EpaySignTypeMD5, keys[1]: "", keys[2]: ""}))
	assert.Equal(t, operation_setting.EpaySignTypeMD5, payment.EpaySignType)
	assert.Empty(t, payment.EpayMerchantPrivateKey)
	assert.Empty(t, payment.EpayPlatformPublicKey)
	for range 2 {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, walletWebhookRequest(t, nil, model.PaymentProviderEpay, order.TradeNo, "100.00", true))
		assert.Equal(t, "success", response.Body.String())
	}
	var buyer, inviter model.User
	require.NoError(t, model.DB.First(&buyer, 902).Error)
	require.NoError(t, model.DB.First(&inviter, 901).Error)
	assert.Equal(t, 990, buyer.Quota)
	assert.Equal(t, 107, inviter.AffQuota)
	assert.Equal(t, 111, inviter.AffHistoryQuota)
	var count int64
	require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Where("top_up_id = ?", order.Id).Count(&count).Error)
	assert.EqualValues(t, 1, count)
}

// walletWebhookFixture uses real controllers, the providers' real signature
// verification, and a disposable database. These are local protocol
// fixtures; platform sandbox and cross-process database tests are separate.
func walletWebhookFixture(t *testing.T) (*gin.Engine, *waffoutils.KeyPair) {
	t.Helper()
	confirmPaymentComplianceForTest(t)
	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	oldQuota, oldRedis := common.QuotaPerUnit, common.RedisEnabled
	dialect := os.Getenv("NEW_API_PAYMENT_TEST_DIALECT")
	if dialect == "" {
		dialect = "sqlite"
	}
	require.Contains(t, []string{"sqlite", "mysql", "postgres"}, dialect)
	db, _ := newAuditTestDatabase(t, dialect, os.Getenv("TEST_"+strings.ToUpper(dialect)+"_DSN"))
	databaseType := common.DatabaseType(dialect)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.TopUp{}, &model.SubscriptionOrder{}, &model.Option{}, &model.ReferralRebate{}, &model.Log{}, &model.AuditLog{}, &model.SystemTask{}))
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(databaseType, databaseType)
	common.QuotaPerUnit, common.RedisEnabled = 10, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.SetDatabaseTypes(oldMainType, oldLogType)
		common.QuotaPerUnit, common.RedisEnabled = oldQuota, oldRedis
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, model.InitializeReferralRebateRule(db))
	require.NoError(t, model.SaveReferralRebateRule(model.ReferralRebateRule{Enabled: true, RateBPS: 1000, ValidDays: 30}))
	now := time.Now().Unix()
	require.NoError(t, db.Create(&model.User{Id: 901, Username: "wallet_inviter", AffCode: "w901", Status: common.UserStatusEnabled, AffQuota: 7, AffHistoryQuota: 11}).Error)
	require.NoError(t, db.Create(&model.User{Id: 902, Username: "wallet_invitee", AffCode: "w902", Status: common.UserStatusEnabled, Quota: -10, InviterId: 901, CreatedAt: now - 60, ReferralRateBPS: 1000, ReferralExpiresAt: now + 3600}).Error)

	keys, err := waffoutils.GenerateKeyPair()
	require.NoError(t, err)
	stringsToRestore := []*string{
		&setting.StripeApiSecret, &setting.StripeWebhookSecret, &setting.StripePriceId,
		&setting.CreemApiKey, &setting.CreemProducts, &setting.CreemWebhookSecret,
		&setting.WaffoApiKey, &setting.WaffoPrivateKey, &setting.WaffoPublicCert,
		&setting.WaffoPancakeMerchantID, &setting.WaffoPancakePrivateKey, &setting.WaffoPancakeProductID, &setting.WaffoPancakeStoreID,
		&operation_setting.PayAddress, &operation_setting.EpayId, &operation_setting.EpayKey,
		&operation_setting.GetPaymentSetting().EpaySignType,
		&operation_setting.GetPaymentSetting().EpayMerchantPrivateKey,
		&operation_setting.GetPaymentSetting().EpayPlatformPublicKey,
	}
	values := make([]string, len(stringsToRestore))
	for i, value := range stringsToRestore {
		values[i] = *value
	}
	oldWaffoEnabled, oldSandbox, oldCreemTest, oldMethods := setting.WaffoEnabled, setting.WaffoSandbox, setting.CreemTestMode, operation_setting.PayMethods
	t.Cleanup(func() {
		for i, pointer := range stringsToRestore {
			*pointer = values[i]
		}
		setting.WaffoEnabled, setting.WaffoSandbox, setting.CreemTestMode, operation_setting.PayMethods = oldWaffoEnabled, oldSandbox, oldCreemTest, oldMethods
	})
	setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId = "sk_test_fixture", "whsec_fixture", "price_fixture"
	setting.CreemApiKey, setting.CreemProducts, setting.CreemWebhookSecret, setting.CreemTestMode = "fixture", `[{"productId":"fixture"}]`, "creem_fixture", false
	setting.WaffoEnabled, setting.WaffoSandbox = true, false
	setting.WaffoApiKey, setting.WaffoPrivateKey, setting.WaffoPublicCert = "fixture", keys.PrivateKey, keys.PublicKey
	oldWaffoTransport := service.WaffoHTTPTransport
	service.WaffoHTTPTransport = &walletWaffoInquiryTransport{t: t, keys: keys}
	t.Cleanup(func() { service.WaffoHTTPTransport = oldWaffoTransport })
	setting.WaffoPancakeMerchantID, setting.WaffoPancakePrivateKey, setting.WaffoPancakeProductID, setting.WaffoPancakeStoreID = "MER_AbCdEfGhIjKlMnOpQrStUv", keys.PrivateKey, "product_fixture", "store_fixture"
	oldPancakeClient := http.DefaultClient
	pancakeClient := *oldPancakeClient
	pancakeClient.Transport = &walletPancakeInquiryTransport{t: t, next: oldPancakeClient.Transport}
	http.DefaultClient = &pancakeClient
	t.Cleanup(func() { http.DefaultClient = oldPancakeClient })
	t.Setenv("WAFFO_WEBHOOK_TEST_PUBLIC_KEY", keys.PublicKey)
	operation_setting.PayAddress, operation_setting.EpayId, operation_setting.EpayKey = "https://pay.example.invalid", "epay_fixture", "epay_fixture_key"
	operation_setting.GetPaymentSetting().EpaySignType = operation_setting.EpaySignTypeMD5
	operation_setting.GetPaymentSetting().EpayMerchantPrivateKey = ""
	operation_setting.GetPaymentSetting().EpayPlatformPublicKey = ""
	operation_setting.PayMethods = []map[string]string{{"type": "alipay"}}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(middleware.RequestId())
	router.POST("/epay", EpayNotify)
	router.POST("/stripe", StripeWebhook)
	router.POST("/creem", CreemWebhook)
	router.POST("/waffo", WaffoWebhook)
	router.POST("/waffo_pancake/:env", WaffoPancakeWebhook)
	// Direct handler fixtures supply an explicit server identity. Authorization
	// itself is exercised by the AdminAuth/session/PAT regression cases.
	router.POST("/manual", func(c *gin.Context) {
		c.Set("id", 999)
		c.Set("username", "manual_fixture_admin")
		c.Set("role", common.RoleAdminUser)
		c.Next()
	}, AdminCompleteTopUp)
	return router, keys
}

func walletWebhookOrder(t *testing.T, provider, tradeNo string) *model.TopUp {
	t.Helper()
	amount := int64(100)
	if provider == model.PaymentProviderCreem {
		amount = 1000 // Creem's Amount is already quota, not currency units.
	}
	topup := &model.TopUp{UserId: 902, Amount: amount, Money: 100, TradeNo: tradeNo, PaymentMethod: provider, PaymentProvider: provider, CreateTime: time.Now().Unix(), Status: common.TopUpStatusPending}
	if provider == model.PaymentProviderStripe {
		topup.StripeSessionKey = stripe.String(stripeTradeNo("cs_" + tradeNo))
	}
	require.NoError(t, topup.Insert())
	require.NotNil(t, topup.CreditedQuota)
	require.Equal(t, 1000, *topup.CreditedQuota)
	return topup
}

func stripeCheckoutPaymentRequest(t *testing.T, keys *waffoutils.KeyPair, sessionID, marker string, amount int64) *http.Request {
	t.Helper()
	object := map[string]any{
		"id": sessionID, "object": "checkout.session", "mode": "payment", "status": "complete", "payment_status": "paid",
		"customer": "cus_fixture", "currency": "usd", "amount_total": amount,
	}
	if marker != "" {
		object["metadata"] = map[string]string{"new_api_wallet_order": marker}
	}
	return signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, map[string]any{
		"id": "evt_checkout", "object": "event", "type": "checkout.session.completed", "data": map[string]any{"object": object},
	})
}

func walletWebhookRequest(t *testing.T, keys *waffoutils.KeyPair, provider, tradeNo, amount string, paid bool) *http.Request {
	t.Helper()
	if provider == model.PaymentProviderEpay {
		status := "TRADE_SUCCESS"
		if !paid {
			status = "WAIT_BUYER_PAY"
		}
		params := url.Values{"pid": {"epay_fixture"}, "type": {"alipay"}, "name": {"fixture"}, "out_trade_no": {tradeNo}, "trade_status": {status}, "sign_type": {"MD5"}}
		if amount != "" {
			params.Set("money", amount)
		}
		var signed []string
		for _, key := range []string{"money", "name", "out_trade_no", "pid", "trade_status", "type"} {
			if params.Get(key) != "" {
				signed = append(signed, key+"="+params.Get(key))
			}
		}
		params.Set("sign", epay.MD5String(strings.Join(signed, "&"), operation_setting.EpayKey))
		request := httptest.NewRequest(http.MethodPost, "/epay", strings.NewReader(params.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return request
	}
	var payload map[string]any
	switch provider {
	case model.PaymentProviderStripe:
		status := "paid"
		if !paid {
			status = "unpaid"
		} else if amount == "0" {
			status = "no_payment_required"
		}
		object := map[string]any{"id": "cs_" + tradeNo, "mode": "payment", "payment_link": nil, "status": "complete", "payment_status": status, "customer": "cus_fixture", "currency": "usd"}
		if amount != "" {
			if value, err := strconv.ParseInt(amount, 10, 64); err == nil {
				object["amount_total"] = value
			} else {
				object["amount_total"] = amount
			}
		}
		payload = map[string]any{"id": "evt_fixture", "object": "event", "type": "checkout.session.completed", "data": map[string]any{"object": object}}
	case model.PaymentProviderCreem:
		status := "paid"
		if !paid {
			status = "pending"
		}
		order := map[string]any{"id": "order_fixture", "status": status, "type": "onetime", "currency": "USD"}
		if amount != "" {
			if value, err := strconv.ParseInt(amount, 10, 64); err == nil {
				order["amount_paid"] = value
			} else {
				order["amount_paid"] = amount
			}
		}
		payload = map[string]any{"id": "event_fixture", "eventType": "checkout.completed", "object": map[string]any{"request_id": tradeNo, "order": order}}
	case model.PaymentProviderWaffo:
		status := "PAY_SUCCESS"
		if !paid {
			status = "ORDER_CLOSE"
		}
		payload = map[string]any{"eventType": "PAYMENT_NOTIFICATION", "result": map[string]any{"merchantOrderId": tradeNo, "paymentRequestId": tradeNo, "orderStatus": status, "orderAmount": amount, "orderCurrency": "USD"}}
	case model.PaymentProviderWaffoPancake:
		eventType := "order.completed"
		if !paid {
			eventType = "order.pending"
		}
		payload = map[string]any{"id": "event_fixture", "eventType": eventType, "mode": "test", "storeId": "store_fixture", "data": map[string]any{"orderId": "ORD_fixture", "orderMerchantExternalId": tradeNo, "merchantProvidedBuyerIdentity": "new-api-user-902", "amount": amount, "currency": "USD"}}
	}
	return signedWalletWebhookRequest(t, keys, provider, payload)
}

func signedWalletWebhookRequest(t *testing.T, keys *waffoutils.KeyPair, provider string, payload map[string]any) *http.Request {
	t.Helper()
	body, err := common.Marshal(payload)
	require.NoError(t, err)
	path := "/" + provider
	if provider == model.PaymentProviderWaffoPancake {
		path += "/test"
	}
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	switch provider {
	case model.PaymentProviderStripe:
		signed := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{Payload: body, Secret: setting.StripeWebhookSecret})
		request.Header.Set("Stripe-Signature", signed.Header)
	case model.PaymentProviderCreem:
		request.Header.Set(CreemSignatureHeader, generateCreemSignature(string(body), setting.CreemWebhookSecret))
	case model.PaymentProviderWaffo:
		if transport, ok := service.WaffoHTTPTransport.(*walletWaffoInquiryTransport); ok {
			transport.setResult(payload["result"].(map[string]any))
		}
		signature, err := waffoutils.Sign(string(body), keys.PrivateKey)
		require.NoError(t, err)
		request.Header.Set("X-SIGNATURE", signature)
	case model.PaymentProviderWaffoPancake:
		if transport, ok := http.DefaultClient.Transport.(*walletPancakeInquiryTransport); ok {
			transport.setResult(payload)
		}
		timestamp := strconv.FormatInt(time.Now().UnixMilli(), 10)
		signature, err := waffoutils.Sign(timestamp+"."+string(body), keys.PrivateKey)
		require.NoError(t, err)
		request.Header.Set("X-Waffo-Signature", "t="+timestamp+",v1="+signature)
	}
	return request
}

func TestWalletPancakeWebhookPreservesOfficialRetryWindow(t *testing.T) {
	t.Run("delayed original signature settles only once", func(t *testing.T) {
		router, keys := walletWebhookFixture(t)
		order := walletWebhookOrder(t, model.PaymentProviderWaffoPancake, "pancake-delayed-original-signature")
		request := walletWebhookRequest(t, keys, model.PaymentProviderWaffoPancake, order.TradeNo, "90", true)
		body, err := io.ReadAll(request.Body)
		require.NoError(t, err)
		// Waffo retries reuse the first delivery's signature header. Their
		// documented schedule can deliver a timestamp over 31 minutes old.
		timestamp := strconv.FormatInt(time.Now().Add(-32*time.Minute).UnixMilli(), 10)
		signature, err := waffoutils.Sign(timestamp+"."+string(body), keys.PrivateKey)
		require.NoError(t, err)
		for range 2 {
			retry := httptest.NewRequest(http.MethodPost, request.URL.Path, bytes.NewReader(body))
			retry.Header.Set("X-Waffo-Signature", "t="+timestamp+",v1="+signature)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, retry)
			assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		}
		var invitee, inviter model.User
		require.NoError(t, model.DB.First(&invitee, 902).Error)
		require.NoError(t, model.DB.First(&inviter, 901).Error)
		assert.Equal(t, 990, invitee.Quota)
		assert.Equal(t, 107, inviter.AffQuota)
		assert.Equal(t, 111, inviter.AffHistoryQuota)
		var facts []model.ReferralRebate
		require.NoError(t, model.DB.Find(&facts).Error)
		assert.Len(t, facts, 1)
		stored, err := model.GetTopUpByTradeNoWithError(order.TradeNo)
		require.NoError(t, err)
		assert.Equal(t, common.TopUpStatusSuccess, stored.Status)
	})

	t.Run("bounded signature timestamp", func(t *testing.T) {
		_, keys := walletWebhookFixture(t)
		request := walletWebhookRequest(t, keys, model.PaymentProviderWaffoPancake, "window-boundary", "90", true)
		body, err := io.ReadAll(request.Body)
		require.NoError(t, err)
		// The fake clock also freezes the installed SDK's time.Now, so exact
		// millisecond boundaries need neither sleeps nor production test hooks.
		synctest.Test(t, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				offset  time.Duration
				wantErr bool
			}{
				{"current", 0, false},
				{"last retry", -32 * time.Minute, false},
				{"old boundary", -45 * time.Minute, false},
				{"too old", -45*time.Minute - time.Millisecond, true},
				{"future boundary", time.Minute, false},
				{"too far in future", time.Minute + time.Millisecond, true},
			} {
				timestamp := strconv.FormatInt(time.Now().Add(tc.offset).UnixMilli(), 10)
				signature, err := waffoutils.Sign(timestamp+"."+string(body), keys.PrivateKey)
				require.NoError(t, err)
				header := "t=" + timestamp + ",v1=" + signature
				_, err = service.VerifyConfiguredWaffoPancakeWebhook(string(body), header)
				if tc.wantErr {
					assert.Error(t, err, tc.name)
				} else {
					assert.NoError(t, err, tc.name)
				}
				// Match the SDK's last-value parsing; an earlier duplicate t
				// must not override the signed final timestamp.
				_, duplicateErr := service.VerifyConfiguredWaffoPancakeWebhook(string(body), "t=invalid, "+header)
				assert.Equal(t, err != nil, duplicateErr != nil, tc.name)
			}
			for _, header := range []string{"", "v1=missing-t", "t=1", "t=invalid,v1=invalid", "t=9223372036854775808,v1=invalid"} {
				_, err := service.VerifyConfiguredWaffoPancakeWebhook(string(body), header)
				assert.Error(t, err, header)
			}
		})
	})

	t.Run("subscription dispatch remains separate", func(t *testing.T) {
		router, keys := walletWebhookFixture(t)
		sqlDB, err := model.DB.DB()
		require.NoError(t, err)
		sqlDB.SetMaxOpenConns(2)
		require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}, &model.UserSubscription{}))
		plan := model.SubscriptionPlan{Id: 904, Title: "Pancake retry dispatch fixture", PriceAmount: 100, Enabled: true, DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1}
		require.NoError(t, model.DB.Create(&plan).Error)
		model.InvalidateSubscriptionPlanCache(plan.Id)
		t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(plan.Id) })
		order := model.SubscriptionOrder{UserId: 902, PlanId: plan.Id, TradeNo: "WAFFO_PANCAKE_SUB-delayed-retry", PaymentProvider: model.PaymentProviderWaffoPancake, PaymentMethod: model.PaymentMethodWaffoPancake, Status: common.TopUpStatusPending}
		require.NoError(t, model.DB.Create(&order).Error)
		request := walletWebhookRequest(t, keys, model.PaymentProviderWaffoPancake, order.TradeNo, "90", true)
		body, err := io.ReadAll(request.Body)
		require.NoError(t, err)
		timestamp := strconv.FormatInt(time.Now().Add(-32*time.Minute).UnixMilli(), 10)
		signature, err := waffoutils.Sign(timestamp+"."+string(body), keys.PrivateKey)
		require.NoError(t, err)
		for range 2 {
			retry := httptest.NewRequest(http.MethodPost, request.URL.Path, bytes.NewReader(body))
			retry.Header.Set("X-Waffo-Signature", "t="+timestamp+",v1="+signature)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, retry)
			assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		}
		require.NoError(t, model.DB.First(&order, order.Id).Error)
		assert.Equal(t, common.TopUpStatusSuccess, order.Status)
		var subscriptions, rebates int64
		require.NoError(t, model.DB.Model(&model.UserSubscription{}).Count(&subscriptions).Error)
		assert.EqualValues(t, 1, subscriptions)
		require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
		assert.Zero(t, rebates)
		var invitee model.User
		require.NoError(t, model.DB.First(&invitee, 902).Error)
		assert.Equal(t, -10, invitee.Quota)
	})
}

func TestWalletReferralSignedCallbacksAndManualCompletion(t *testing.T) {
	providers := []string{model.PaymentProviderEpay, model.PaymentProviderStripe, model.PaymentProviderCreem, model.PaymentProviderWaffo, model.PaymentProviderWaffoPancake}
	for _, provider := range providers {
		for _, manualFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/manual_first_%t", provider, manualFirst), func(t *testing.T) {
				router, keys := walletWebhookFixture(t)
				order := walletWebhookOrder(t, provider, "wallet_fixture")
				paidAmount := "90"
				if provider == model.PaymentProviderEpay {
					paidAmount = "100"
				}
				common.QuotaPerUnit = 20 // Frozen new orders must not be repriced.
				if manualFirst {
					recorder := httptest.NewRecorder()
					request := httptest.NewRequest(http.MethodPost, "/manual", strings.NewReader(`{"trade_no":"wallet_fixture"}`))
					request.Header.Set("Content-Type", "application/json")
					router.ServeHTTP(recorder, request)
					assert.Contains(t, recorder.Body.String(), `"success":true`)
				}
				// A delayed non-success notification after duplicate success must
				// preserve the committed order and its original referral contribution.
				for _, paid := range []bool{true, true, false} {
					recorder := httptest.NewRecorder()
					router.ServeHTTP(recorder, walletWebhookRequest(t, keys, provider, order.TradeNo, paidAmount, paid))
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					assert.NotContains(t, recorder.Body.String(), "fail")
				}
				require.NoError(t, model.ManualCompleteTopUp(order.TradeNo, "127.0.0.1", model.TopUpSettlementOperator{ID: 999, Username: "manual_fixture_admin", Role: common.RoleAdminUser, AuthMethod: "session", RequestID: "manual-fixture-request"}))
				// A late failure cannot overwrite success or clear its snapshot.
				order.Status = common.TopUpStatusFailed
				require.ErrorIs(t, order.Update(), model.ErrTopUpStatusInvalid)
				var invitee, inviter model.User
				require.NoError(t, model.DB.First(&invitee, 902).Error)
				require.NoError(t, model.DB.First(&inviter, 901).Error)
				assert.Equal(t, 990, invitee.Quota)
				assert.Equal(t, 107, inviter.AffQuota)
				assert.Equal(t, 111, inviter.AffHistoryQuota)
				var facts []model.ReferralRebate
				require.NoError(t, model.DB.Find(&facts).Error)
				require.Len(t, facts, 1)
				assert.EqualValues(t, 1000, facts[0].CreditedQuota)
				assert.EqualValues(t, 100, facts[0].RewardQuota)
				require.NoError(t, model.DB.First(order, order.Id).Error)
				settlement, err := order.GetSettlementAudit()
				require.NoError(t, err)
				require.NotNil(t, settlement)
				if manualFirst {
					assert.Equal(t, "manual", settlement.Source)
					require.NotNil(t, settlement.Operator)
					assert.Equal(t, 999, settlement.Operator.ID)
				} else {
					assert.Equal(t, "payment", settlement.Source)
					assert.Nil(t, settlement.Operator)
				}
				reloaded, err := model.GetTopUpByTradeNoWithError(order.TradeNo)
				require.NoError(t, err)
				assert.Equal(t, common.TopUpStatusSuccess, reloaded.Status)
				assert.Equal(t, facts[0].SettledAt, reloaded.CompleteTime)
				assert.Equal(t, 1000, *reloaded.CreditedQuota)
			})
		}
	}
}

func TestWalletReferralCallbacksPaymentProofAndRollback(t *testing.T) {
	for _, provider := range []string{model.PaymentProviderEpay, model.PaymentProviderStripe, model.PaymentProviderCreem, model.PaymentProviderWaffo, model.PaymentProviderWaffoPancake} {
		for _, scenario := range []string{"unpaid", "missing_amount", "invalid_amount", "zero_paid", "reward_overflow", "wrong_provider", "bad_signature", "blank_signature", "paused", "lookup_failure", "subscription_lookup_failure", "redis_capture_failure"} {
			t.Run(provider+"/"+scenario, func(t *testing.T) {
				router, keys := walletWebhookFixture(t)
				order := walletWebhookOrder(t, provider, "wallet_proof")
				amount, paid := "90", true
				if provider == model.PaymentProviderEpay {
					amount = "100"
				}
				var faultRedis *redis.Client
				var faultKey string
				switch scenario {
				case "unpaid":
					paid = false
				case "missing_amount":
					amount = ""
				case "invalid_amount":
					amount = "invalid"
				case "zero_paid":
					amount = "0"
				case "reward_overflow":
					require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 901).Update("aff_quota", common.MaxWalletQuota).Error)
				case "wrong_provider":
					require.NoError(t, model.DB.Model(&model.TopUp{}).Where("id = ?", order.Id).Update("payment_provider", "other").Error)
				case "paused":
					require.NoError(t, model.SaveReferralRebateRule(model.ReferralRebateRule{RateBPS: 1000, ValidDays: 30}))
				case "redis_capture_failure":
					address := os.Getenv("NEW_API_REFERRAL_REDIS_ADDR")
					if address == "" {
						t.Skip("set NEW_API_REFERRAL_REDIS_ADDR to a disposable isolated Redis instance")
					}
					// DB 13 is isolated from the model fixtures. Own only this user's keys;
					// never flush the server or overwrite an existing fixture.
					faultRedis = redis.NewClient(&redis.Options{Addr: address, DB: 13, MaxRetries: -1})
					t.Cleanup(func() { assert.NoError(t, faultRedis.Close()) })
					require.NoError(t, faultRedis.Ping(t.Context()).Err())
					faultKey = fmt.Sprintf("user:%d", order.UserId)
					ownedKeys := []string{faultKey, "wallet:user:fill:{" + faultKey + "}", "auth:user:fence:{" + faultKey + "}", "auth:user:version:{" + faultKey + "}"}
					count, err := faultRedis.Exists(t.Context(), ownedKeys...).Result()
					require.NoError(t, err)
					require.Zero(t, count, "never overwrite another Redis fixture")
					owned, err := faultRedis.SetNX(t.Context(), faultKey, "wrong-type-fixture", time.Minute).Result()
					require.NoError(t, err)
					require.True(t, owned, "the Redis fixture key must not already belong to another test")
					oldClient, oldEnabled := common.RDB, common.RedisEnabled
					common.RDB, common.RedisEnabled = faultRedis, true
					t.Cleanup(func() {
						common.RDB, common.RedisEnabled = oldClient, oldEnabled
						assert.NoError(t, faultRedis.Del(context.Background(), ownedKeys...).Err())
					})
					require.ErrorContains(t, faultRedis.HGet(t.Context(), faultKey, "Quota").Err(), "WRONGTYPE")
				case "lookup_failure", "subscription_lookup_failure":
					require.NoError(t, model.DB.Callback().Query().Before("gorm:query").Register("test:wallet_lookup_outage", func(tx *gorm.DB) {
						if scenario == "lookup_failure" && tx.Statement.Table == "top_ups" || scenario == "subscription_lookup_failure" && tx.Statement.Table == "subscription_orders" {
							tx.AddError(errors.New("injected wallet lookup outage"))
						}
					}))
				}
				request := walletWebhookRequest(t, keys, provider, order.TradeNo, amount, paid)
				var notificationBody []byte
				if scenario == "redis_capture_failure" {
					var err error
					notificationBody, err = io.ReadAll(request.Body)
					require.NoError(t, err)
					request.Body = io.NopCloser(bytes.NewReader(notificationBody))
				}
				if scenario == "bad_signature" || scenario == "blank_signature" {
					signature := "invalid"
					if scenario == "blank_signature" {
						signature = " \t "
					}
					if provider == model.PaymentProviderEpay {
						require.NoError(t, request.ParseForm())
						request.PostForm.Set("sign", signature)
					} else {
						for _, header := range []string{"Stripe-Signature", CreemSignatureHeader, "X-SIGNATURE", "X-Waffo-Signature"} {
							request.Header.Set(header, signature)
						}
					}
				}
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				if scenario == "redis_capture_failure" {
					switch provider {
					case model.PaymentProviderEpay:
						assert.Equal(t, http.StatusOK, recorder.Code)
						assert.Equal(t, "fail", recorder.Body.String())
					case model.PaymentProviderWaffo:
						assert.Equal(t, http.StatusOK, recorder.Code)
						assert.JSONEq(t, `{"message":"failed"}`, recorder.Body.String())
						assert.True(t, waffoutils.Verify(recorder.Body.String(), recorder.Header().Get("X-SIGNATURE"), keys.PublicKey))
					case model.PaymentProviderWaffoPancake:
						assert.Equal(t, http.StatusInternalServerError, recorder.Code)
						assert.Equal(t, "retry", recorder.Body.String())
					default:
						assert.Equal(t, http.StatusInternalServerError, recorder.Code)
						assert.Empty(t, recorder.Body.String())
					}
					t.Logf("precommit capture failure response: HTTP %d, body %q", recorder.Code, recorder.Body.String())
				}
				if scenario == "lookup_failure" || scenario == "subscription_lookup_failure" {
					require.NoError(t, model.DB.Callback().Query().Remove("test:wallet_lookup_outage"))
					if provider == model.PaymentProviderEpay || provider == model.PaymentProviderWaffo {
						assert.Contains(t, recorder.Body.String(), "fail")
					} else {
						assert.Equal(t, http.StatusInternalServerError, recorder.Code)
					}
				}
				var invitee model.User
				require.NoError(t, model.DB.First(&invitee, 902).Error)
				var facts int64
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
				if scenario == "zero_paid" && provider != model.PaymentProviderEpay {
					assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					assert.Equal(t, 990, invitee.Quota)
					assert.EqualValues(t, 1, facts)
					return
				}
				if scenario == "paused" {
					assert.Equal(t, 990, invitee.Quota)
					require.NoError(t, model.SaveReferralRebateRule(model.ReferralRebateRule{Enabled: true, RateBPS: 1000, ValidDays: 30}))
					router.ServeHTTP(httptest.NewRecorder(), walletWebhookRequest(t, keys, provider, order.TradeNo, amount, paid))
					require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
					assert.Zero(t, facts, "a paused settlement must never be backfilled by replay")
					return
				}
				assert.Equal(t, -10, invitee.Quota)
				assert.Zero(t, facts)
				reloaded, err := model.GetTopUpByTradeNoWithError(order.TradeNo)
				require.NoError(t, err)
				assert.NotEqual(t, common.TopUpStatusSuccess, reloaded.Status)
				assert.Zero(t, reloaded.CompleteTime)
				if scenario == "redis_capture_failure" {
					var inviter model.User
					require.NoError(t, model.DB.First(&inviter, 901).Error)
					assert.Equal(t, 7, inviter.AffQuota)
					assert.Equal(t, 11, inviter.AffHistoryQuota)
					assert.Equal(t, common.TopUpStatusPending, reloaded.Status)
					require.NotNil(t, reloaded.CreditedQuota)
					assert.Equal(t, 1000, *reloaded.CreditedQuota)
					require.NoError(t, faultRedis.Del(t.Context(), faultKey).Err())
					common.QuotaPerUnit = 20 // The retry still uses the order's frozen quota.
				}
				if scenario == "reward_overflow" {
					if provider == model.PaymentProviderEpay || provider == model.PaymentProviderWaffo {
						assert.Contains(t, recorder.Body.String(), "fail")
					} else {
						assert.Equal(t, http.StatusInternalServerError, recorder.Code)
					}
					// Rollback leaves no successful timestamp; the same identity can retry.
					require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 901).Update("aff_quota", 7).Error)
				}
				if scenario == "reward_overflow" || scenario == "lookup_failure" || scenario == "subscription_lookup_failure" || scenario == "redis_capture_failure" {
					attempts := 1
					if scenario == "redis_capture_failure" {
						attempts = 2
					}
					for range attempts {
						retried := httptest.NewRecorder()
						var retryRequest *http.Request
						if scenario == "redis_capture_failure" {
							// Replay the same signed notification, including its body and headers.
							retryRequest = request.Clone(t.Context())
							retryRequest.Body = io.NopCloser(bytes.NewReader(notificationBody))
						} else {
							retryRequest = walletWebhookRequest(t, keys, provider, order.TradeNo, amount, paid)
						}
						router.ServeHTTP(retried, retryRequest)
						require.Equal(t, http.StatusOK, retried.Code, retried.Body.String())
						assert.NotContains(t, retried.Body.String(), "fail")
						if scenario == "redis_capture_failure" {
							switch provider {
							case model.PaymentProviderEpay:
								assert.Equal(t, "success", retried.Body.String())
							case model.PaymentProviderWaffo:
								assert.JSONEq(t, `{"message":"success"}`, retried.Body.String())
								assert.True(t, waffoutils.Verify(retried.Body.String(), retried.Header().Get("X-SIGNATURE"), keys.PublicKey))
							case model.PaymentProviderWaffoPancake:
								assert.Equal(t, "OK", retried.Body.String())
							default:
								assert.Empty(t, retried.Body.String())
							}
							t.Logf("same-notification retry response: HTTP %d, body %q", retried.Code, retried.Body.String())
						}
					}
					require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
					assert.EqualValues(t, 1, facts)
					require.NoError(t, model.DB.First(&invitee, 902).Error)
					assert.Equal(t, 990, invitee.Quota)
					if scenario == "redis_capture_failure" {
						var inviter model.User
						require.NoError(t, model.DB.First(&inviter, 901).Error)
						assert.Equal(t, 107, inviter.AffQuota)
						assert.Equal(t, 111, inviter.AffHistoryQuota)
						require.NoError(t, model.DB.First(reloaded, order.Id).Error)
						assert.Equal(t, common.TopUpStatusSuccess, reloaded.Status)
						assert.Positive(t, reloaded.CompleteTime)
						require.NotNil(t, reloaded.CreditedQuota)
						assert.Equal(t, 1000, *reloaded.CreditedQuota)
						var fact model.ReferralRebate
						require.NoError(t, model.DB.First(&fact).Error)
						assert.Equal(t, order.Id, fact.TopUpID)
						assert.Equal(t, reloaded.CompleteTime, fact.SettledAt)
						assert.EqualValues(t, 1000, fact.CreditedQuota)
						assert.EqualValues(t, 100, fact.RewardQuota)
					}
				}
			})
		}
	}
}

func TestWalletReferralStripePersistsCreditBeforeCheckoutAndLateFailure(t *testing.T) {
	router, keys := walletWebhookFixture(t)
	originalBackend, originalKey := stripe.GetBackend(stripe.APIBackend), stripe.Key
	oldMin, oldRatio, oldDisplay := setting.StripeMinTopUp, common.TopupGroupRatio2JSONString(), operation_setting.GetGeneralSetting().QuotaDisplayType
	setting.StripeMinTopUp = 1
	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeUSD
	require.NoError(t, common.UpdateTopupGroupRatioByJSONString(`{"default":1}`))
	t.Cleanup(func() {
		stripe.SetBackend(stripe.APIBackend, originalBackend)
		stripe.Key = originalKey
		setting.StripeMinTopUp = oldMin
		operation_setting.GetGeneralSetting().QuotaDisplayType = oldDisplay
		require.NoError(t, common.UpdateTopupGroupRatioByJSONString(oldRatio))
	})
	// A real local HTTP server delivers the authenticated success while the
	// checkout request is in flight, then simulates a lost/error response.
	var observed model.TopUp
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if err := request.ParseForm(); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.Empty(t, request.Form.Get("client_reference_id"))
		marker := request.Form.Get("metadata[new_api_wallet_order]")
		assert.NotEmpty(t, marker)
		tradeNo := stripeWalletTradeNo(marker)
		if err := model.DB.Where("trade_no = ?", tradeNo).First(&observed).Error; err != nil {
			t.Error("checkout reached the provider before its credit was persisted", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.Equal(t, "price_fixture", request.Form.Get("line_items[0][price]"))
		assert.Equal(t, "100", request.Form.Get("line_items[0][quantity]"))
		assert.Equal(t, common.TopUpStatusPending, observed.Status)
		assert.Equal(t, 1000, *observed.CreditedQuota)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, stripeCheckoutPaymentRequest(t, keys, "cs_early", marker, 90))
		assert.Equal(t, http.StatusOK, recorder.Code)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"simulated response loss","type":"api_error"}}`))
	}))
	defer server.Close()
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(server.URL), HTTPClient: server.Client(), MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false)}))
	router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestStripePay)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":100,"payment_method":"stripe"}`))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recorder, request)
	assert.Contains(t, recorder.Body.String(), `"message":"error"`)
	require.NotZero(t, observed.Id)
	reloaded, err := model.GetTopUpByTradeNoWithError(observed.TradeNo)
	require.NoError(t, err)
	assert.Equal(t, common.TopUpStatusSuccess, reloaded.Status)
	assert.Equal(t, 1000, *reloaded.CreditedQuota)
	var invitee model.User
	require.NoError(t, model.DB.First(&invitee, 902).Error)
	assert.Equal(t, 990, invitee.Quota)
	var facts int64
	require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
	assert.EqualValues(t, 1, facts)
}

type walletCheckoutTransport func(*http.Request) (*http.Response, error)

func TestWalletWaffoPaymentNotificationStateSequence(t *testing.T) {
	for _, tc := range []struct {
		name       string
		states     []string
		wantStatus string
		wantQuota  int
	}{
		{"payment in progress then paid", []string{"PAY_IN_PROGRESS", "PAY_SUCCESS"}, common.TopUpStatusSuccess, 990},
		{"authorization required then paid", []string{"AUTHORIZATION_REQUIRED", "PAY_SUCCESS"}, common.TopUpStatusSuccess, 990},
		{"awaiting capture then paid", []string{"AUTHED_WAITING_CAPTURE", "PAY_SUCCESS"}, common.TopUpStatusSuccess, 990},
		{"unknown then paid", []string{"FUTURE_INTERMEDIATE_STATUS", "PAY_SUCCESS"}, common.TopUpStatusSuccess, 990},
		{"closed then late payment", []string{"ORDER_CLOSE", "PAY_SUCCESS"}, common.TopUpStatusFailed, -10},
		{"paid then progress and close", []string{"PAY_SUCCESS", "PAY_IN_PROGRESS", "ORDER_CLOSE"}, common.TopUpStatusSuccess, 990},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			router.POST("/api/waffo/webhook", WaffoWebhook)
			order := walletWebhookOrder(t, model.PaymentProviderWaffo, "waffo_state_sequence")
			for _, state := range tc.states {
				payload := map[string]any{"eventType": "PAYMENT_NOTIFICATION", "result": map[string]any{"merchantOrderId": order.TradeNo, "paymentRequestId": order.TradeNo, "orderStatus": state, "orderAmount": "100.00", "orderCurrency": "USD"}}
				request := signedWalletWebhookRequest(t, keys, model.PaymentProviderWaffo, payload)
				request.URL.Path, request.RequestURI = "/api/waffo/webhook", "/api/waffo/webhook"
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				require.Equal(t, http.StatusOK, recorder.Code)
				if state != "PAY_SUCCESS" {
					assert.NotContains(t, recorder.Body.String(), "FAIL")
				}
			}
			require.NoError(t, model.DB.First(order, order.Id).Error)
			assert.Equal(t, tc.wantStatus, order.Status)
			var user model.User
			require.NoError(t, model.DB.First(&user, 902).Error)
			assert.Equal(t, tc.wantQuota, user.Quota)
			var rebates int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
			if tc.wantStatus == common.TopUpStatusSuccess {
				assert.EqualValues(t, 1, rebates)
			} else {
				assert.Zero(t, rebates)
			}
		})
	}
}

func walletPaymentLogCapture(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	common.LogWriterMu.Lock()
	oldOutput, oldErrors := gin.DefaultWriter, gin.DefaultErrorWriter
	gin.DefaultWriter, gin.DefaultErrorWriter = &output, &output
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultWriter, gin.DefaultErrorWriter = oldOutput, oldErrors
		common.LogWriterMu.Unlock()
	})
	return &output
}

func TestWalletPaymentWebhookLogsExcludeRequestSecrets(t *testing.T) {
	for _, provider := range []string{model.PaymentProviderEpay, model.PaymentProviderStripe, model.PaymentProviderCreem, model.PaymentProviderWaffo, model.PaymentProviderWaffoPancake} {
		for _, verified := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/verified_%t", provider, verified), func(t *testing.T) {
				router, keys := walletWebhookFixture(t)
				order := walletWebhookOrder(t, provider, "payment_log_order")
				request := walletWebhookRequest(t, keys, provider, order.TradeNo, "100", true)
				const privateBody = "private-customer-email@example.invalid"
				const privateQuery = "private-query-credential"
				var signature string
				if provider == model.PaymentProviderEpay {
					require.NoError(t, request.ParseForm())
					params := request.PostForm
					params.Set("name", privateBody)
					params.Set("private_query", privateQuery)
					var signed []string
					for _, key := range []string{"money", "name", "out_trade_no", "pid", "private_query", "trade_status", "type"} {
						signed = append(signed, key+"="+params.Get(key))
					}
					signature = epay.MD5String(strings.Join(signed, "&"), operation_setting.EpayKey)
					if !verified {
						signature = "private-invalid-signature"
					}
					params.Set("sign", signature)
					request = httptest.NewRequest(http.MethodGet, "/api/user/epay/notify?"+params.Encode(), nil)
					router.GET("/api/user/epay/notify", EpayNotify)
				} else {
					var payload map[string]any
					require.NoError(t, common.DecodeJson(request.Body, &payload))
					payload["private_customer_data"] = privateBody
					if provider == model.PaymentProviderStripe {
						payload["data"].(map[string]any)["object"].(map[string]any)["currency"] = "jpy"
					}
					request = signedWalletWebhookRequest(t, keys, provider, payload)
					header, path, handler := "Stripe-Signature", "/api/stripe/webhook", StripeWebhook
					switch provider {
					case model.PaymentProviderCreem:
						header, path, handler = CreemSignatureHeader, "/api/creem/webhook", CreemWebhook
					case model.PaymentProviderWaffo:
						header, path, handler = "X-SIGNATURE", "/api/waffo/webhook", WaffoWebhook
					case model.PaymentProviderWaffoPancake:
						header, path, handler = "X-Waffo-Signature", "/api/waffo-pancake/webhook/test", WaffoPancakeWebhook
					}
					if !verified {
						request.Header.Set(header, "private-invalid-signature")
					}
					signature = request.Header.Get(header)
					request.URL.Path = path
					if provider == model.PaymentProviderWaffoPancake {
						path = "/api/waffo-pancake/webhook/:env"
					}
					router.POST(path, handler)
				}
				query := request.URL.Query()
				query.Set("private_query", privateQuery)
				request.URL.RawQuery = query.Encode()
				request.RequestURI = request.URL.RequestURI()
				output := walletPaymentLogCapture(t)
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				assert.NotEmpty(t, output.String(), "payment diagnostics remain available")
				assert.NotContains(t, output.String(), privateBody)
				assert.NotContains(t, output.String(), privateQuery)
				assert.NotContains(t, output.String(), signature)
				require.NoError(t, model.DB.First(order, order.Id).Error)
				if verified {
					assert.Equal(t, http.StatusOK, recorder.Code)
					assert.Equal(t, common.TopUpStatusSuccess, order.Status)
					assert.Contains(t, output.String(), order.TradeNo)
					if provider == model.PaymentProviderStripe {
						assert.Contains(t, output.String(), "amount_total_minor=100 currency=JPY")
					}
				} else {
					assert.Equal(t, common.TopUpStatusPending, order.Status)
				}
			})
		}
	}
}

func TestWalletPaymentCheckoutLogsExcludeCustomerAndCheckoutSecrets(t *testing.T) {
	for _, provider := range []string{model.PaymentProviderEpay, model.PaymentProviderCreem} {
		t.Run(provider, func(t *testing.T) {
			router, _ := walletCheckoutFixture(t)
			const customerEmail = "private-checkout-customer@example.invalid"
			const checkoutURL = "https://checkout.example.invalid/?token=private-checkout-token"
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 902).Update("email", customerEmail).Error)
			path, handler := "/api/user/self/pay", RequestEpay
			body := "{\"amount\":100,\"payment_method\":\"alipay\"}"
			if provider == model.PaymentProviderCreem {
				path, handler = "/api/user/self/creem/pay", RequestCreemPay
				body = "{\"product_id\":\"fixture\",\"payment_method\":\"creem\",\"private_input\":\"private-checkout-input\"}"
				setting.CreemProducts = "[{\"productId\":\"fixture\",\"price\":100,\"currency\":\"USD\",\"quota\":1000}]"
				originalTransport := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = originalTransport })
				http.DefaultTransport = walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
					assert.Equal(t, "api.creem.io", request.URL.Host)
					assert.Equal(t, "/v1/checkouts", request.URL.Path)
					var checkout CreemCheckoutRequest
					require.NoError(t, common.DecodeJson(request.Body, &checkout))
					assert.Equal(t, customerEmail, checkout.Customer.Email)
					responseBody, err := common.Marshal(map[string]string{"id": "checkout_fixture", "checkout_url": checkoutURL, "customer_email": customerEmail})
					require.NoError(t, err)
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(responseBody))}, nil
				})
			}
			router.POST(path, func(c *gin.Context) { c.Set("id", 902) }, handler)
			output := walletPaymentLogCapture(t)
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusOK, recorder.Code)
			var response struct {
				Message string
				Data    map[string]string
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			require.Equal(t, "success", response.Message)
			assert.NotContains(t, output.String(), customerEmail)
			assert.NotContains(t, output.String(), checkoutURL)
			assert.NotContains(t, output.String(), "private-checkout-input")
			if provider == model.PaymentProviderEpay {
				require.NotEmpty(t, response.Data["sign"])
				assert.NotContains(t, output.String(), response.Data["sign"])
			} else {
				assert.Equal(t, checkoutURL, response.Data["checkout_url"])
			}
			var order model.TopUp
			require.NoError(t, model.DB.First(&order).Error)
			assert.Equal(t, common.TopUpStatusPending, order.Status)
			assert.Contains(t, output.String(), order.TradeNo)
		})
	}
}

func TestWalletCreemCheckoutHonorsDisplayCurrency(t *testing.T) {
	router, _ := walletCheckoutFixture(t)
	router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestCreemPay)
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	var visits int
	http.DefaultTransport = walletCheckoutTransport(func(*http.Request) (*http.Response, error) {
		visits++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"checkout_url":"https://checkout.example.invalid/creem"}`))}, nil
	})
	for _, tc := range []struct {
		name, price, currency string
		allowed               bool
	}{
		{"omitted_currency", "10", "", true}, {"euro", "0.01", `,"currency":"EUR"`, true},
		{"unknown", "10", `,"currency":"XYZ"`, false}, {"null", "10", `,"currency":null`, false}, {"empty", "10", `,"currency":""`, false},
		{"negative_price", "-1", "", false}, {"sub_cent_price", "0.009", "", false},
		{"fractional_cent_above_minimum", "10.005", "", false},
		{"fraction_beyond_float_precision", "10.000000000000000001", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setting.CreemProducts = `[{"productId":"fixture","price":` + tc.price + `,"quota":100` + tc.currency + `}]`
			before := visits
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"product_id":"fixture","payment_method":"creem"}`)))
			if tc.allowed {
				assert.Contains(t, w.Body.String(), `"message":"success"`)
				assert.Equal(t, before+1, visits)
			} else {
				assert.Contains(t, w.Body.String(), "Product configuration error")
				assert.Equal(t, before, visits)
			}
		})
	}
	var count int64
	require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&count).Error)
	assert.EqualValues(t, visits, count, "invalid offers must not leave a local order")
}

func TestWalletCreemCheckoutRequiresUnambiguousSelectedOffer(t *testing.T) {
	const offer = `{"productId":"fixture","price":10,"quota":100}`
	for _, tc := range []struct {
		name, other string
		allowed     bool
	}{
		{"different_quota", `{"productId":"fixture","price":10,"quota":900}`, false},
		{"different_currency", `{"productId":"fixture","price":10,"quota":100,"currency":"EUR"}`, false},
		{"different_price", `{"productId":"fixture","price":11,"quota":100}`, false},
		{"equivalent_legacy_USD", `{"productId":"fixture","price":10,"quota":100,"currency":"USD"}`, true},
		{"equivalent_integer_quota", `{"productId":"fixture","price":10,"quota":1e2}`, true},
		{"other_invalid_quota", `{"productId":"other","price":10,"quota":1.5}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, _ := walletCheckoutFixture(t)
			setting.CreemProducts = "[" + offer + "," + tc.other + "]"
			old := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = old })
			visits := 0
			http.DefaultTransport = walletCheckoutTransport(func(r *http.Request) (*http.Response, error) {
				visits++
				var req CreemCheckoutRequest
				require.NoError(t, common.DecodeJson(r.Body, &req))
				assert.Equal(t, "fixture", req.ProductId)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"checkout_url":"https://checkout.example.invalid/one"}`))}, nil
			})
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestCreemPay)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"product_id":"fixture","payment_method":"creem"}`)))
			var orders []model.TopUp
			require.NoError(t, model.DB.Find(&orders).Error)
			if !tc.allowed {
				assert.Contains(t, w.Body.String(), "Product configuration error")
				assert.Zero(t, visits)
				assert.Empty(t, orders)
				return
			}
			assert.Contains(t, w.Body.String(), `"message":"success"`)
			assert.Equal(t, 1, visits)
			require.Len(t, orders, 1)
			require.NotNil(t, orders[0].CreditedQuota)
			assert.Equal(t, 100, *orders[0].CreditedQuota)
			assert.Equal(t, float64(10), orders[0].Money)
		})
	}
}

func TestWalletCreemCheckoutBindsConfirmedOffer(t *testing.T) {
	router, _ := walletCheckoutFixture(t)
	router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestCreemPay)
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	visits := 0
	http.DefaultTransport = walletCheckoutTransport(func(*http.Request) (*http.Response, error) {
		visits++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"checkout_url":"https://checkout.example.invalid/current"}`))}, nil
	})
	// The buyer confirmed $10 for 100 credits. The merchant can edit that same product ID before the POST.
	for _, tc := range []struct {
		name, price, currency string
		quota                 int
		allowed               bool
	}{
		{"changed_credit", "10", "USD", 90, false}, {"changed_price", "11", "USD", 100, false},
		{"changed_currency", "10", "EUR", 100, false}, {"unchanged", "10.00", "USD", 100, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setting.CreemProducts = fmt.Sprintf(`[{"productId":"fixture","name":"Credits","price":%s,"currency":%q,"quota":%d}]`, tc.price, tc.currency, tc.quota)
			before := visits
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"product_id":"fixture","payment_method":"creem","expected_offer":{"price":10,"currency":"USD","quota":100}}`)))
			if tc.allowed {
				assert.Contains(t, w.Body.String(), `"message":"success"`)
				assert.Equal(t, before+1, visits)
			} else {
				assert.Contains(t, w.Body.String(), "This offer has changed. Reload the wallet and review it before paying.")
				assert.Equal(t, before, visits)
			}
		})
	}
	var orders []model.TopUp
	require.NoError(t, model.DB.Find(&orders).Error)
	require.Len(t, orders, 1)
	require.NotNil(t, orders[0].CreditedQuota)
	assert.Equal(t, 100, *orders[0].CreditedQuota)
}

// Only the network endpoint is replaced. Production JSON generation, HTTP
// transmission, response parsing and raw-body webhook verification all run.
func TestWalletCreemCheckoutHTTPPreservesFrozenOrderAndRecovery(t *testing.T) {
	for _, scenario := range []string{
		"success", "explicit_rejection", "malformed_json", "missing_checkout_url",
		"blank_checkout_url", "relative_checkout_url", "mismatched_request_id", "http_401_with_checkout_url", "http_500_with_checkout_url",
		"truncated_body", "response_lost", "response_timeout", "callback_before_response",
		"callback_before_response_loss", "caller_cancelled_after_acceptance",
		"http_400_null", "http_400_empty_object", "callback_before_rejection",
		"documented_refusal", "validation_refusal", "conflicting_refusal_status", "duplicate_resource", "unclassified_bad_request",
		"other_product", "recurring_product", "completed_checkout", "success_with_error", "other_environment", "other_quantity",
		"other_catalog_price", "other_catalog_currency", "unexpected_custom_price", "refusal_with_custom_price",
		"non_checkout_resource", "non_order_resource", "refusal_with_checkout_resource",
		"null_request_id", "empty_request_id", "nested_recurring_order", "nested_other_product", "nested_paid_order", "checkout_with_subscription", "refusal_with_order",
	} {
		t.Run(scenario, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			const checkoutURL = "https://checkout.example.invalid/creem-fixture"
			const customerEmail = "creem-checkout@example.invalid"
			setting.CreemProducts = `[{"productId":"fixture","name":"Wallet fixture","price":100,"currency":"USD","quota":1000}]`
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 902).Update("email", customerEmail).Error)
			router.POST("/api/creem/webhook", CreemWebhook)
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestCreemPay)
			application := httptest.NewServer(router)
			defer application.Close()
			applicationURL, err := url.Parse(application.URL)
			require.NoError(t, err)
			localTransport := &http.Transport{DisableKeepAlives: true}
			defer localTransport.CloseIdleConnections()
			localClient := &http.Client{Transport: localTransport, Timeout: 10 * time.Second}
			sendPaidCallback := func(tradeNo string) {
				request := walletWebhookRequest(t, keys, model.PaymentProviderCreem, tradeNo, "9000", true)
				request.URL.Scheme, request.URL.Host, request.URL.Path = applicationURL.Scheme, applicationURL.Host, "/api/creem/webhook"
				request.RequestURI = ""
				response, err := localClient.Do(request)
				if !assert.NoError(t, err) {
					return
				}
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				assert.NoError(t, err)
				assert.Equal(t, http.StatusOK, response.StatusCode, string(body))
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			observed := make(chan model.TopUp, 1)
			providerDone := make(chan struct{})
			var completeProvider sync.Once
			var requests atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				defer completeProvider.Do(func() { close(providerDone) })
				if !assert.EqualValues(t, 1, requests.Add(1), "checkout POST must not be reissued with a new payment identity") {
					w.WriteHeader(http.StatusConflict)
					return
				}
				assert.Equal(t, http.MethodPost, request.Method)
				assert.Equal(t, "/v1/checkouts", request.URL.Path)
				assert.Equal(t, "application/json", request.Header.Get("Content-Type"))
				assert.Equal(t, "fixture", request.Header.Get("x-api-key"))
				var checkout CreemCheckoutRequest
				if !assert.NoError(t, common.DecodeJson(request.Body, &checkout)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, "fixture", checkout.ProductId)
				assert.Equal(t, customerEmail, checkout.Customer.Email)
				assert.Equal(t, "wallet_invitee", checkout.Metadata["username"])
				assert.Equal(t, "1000", checkout.Metadata["quota"])
				assert.Equal(t, "Wallet fixture", checkout.Metadata["product_name"])
				assert.Equal(t, checkout.RequestId, checkout.Metadata["reference_id"])
				assert.True(t, strings.HasPrefix(checkout.RequestId, "ref_"))
				var order model.TopUp
				if !assert.NoError(t, model.DB.Where("trade_no = ?", checkout.RequestId).First(&order).Error) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, 902, order.UserId)
				assert.Equal(t, common.TopUpStatusPending, order.Status)
				assert.Equal(t, model.PaymentProviderCreem, order.PaymentProvider)
				assert.Equal(t, model.PaymentMethodCreem, order.PaymentMethod)
				assert.EqualValues(t, 1000, order.Amount)
				assert.Equal(t, float64(100), order.Money)
				if assert.NotNil(t, order.CreditedQuota) {
					assert.Equal(t, 1000, *order.CreditedQuota)
				}
				observed <- order
				if strings.HasPrefix(scenario, "callback_before_") {
					sendPaidCallback(order.TradeNo)
				}
				if scenario == "response_timeout" {
					// Exercise the real production client timeout, without replacing
					// its duration or injecting a synthetic transport error.
					<-request.Context().Done()
					return
				}
				if scenario == "caller_cancelled_after_acceptance" {
					// Cancelling the caller cannot undo the provider's receipt of this
					// order. Lose its response and later recover using the same ID.
					cancel()
				}
				if scenario == "response_lost" || scenario == "callback_before_response_loss" || scenario == "caller_cancelled_after_acceptance" {
					connection, _, err := w.(http.Hijacker).Hijack()
					if assert.NoError(t, err) {
						assert.NoError(t, connection.Close())
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch scenario {
				case "explicit_rejection", "callback_before_rejection":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"message":"Product not found"}`)
				case "duplicate_resource", "unclassified_bad_request":
					w.WriteHeader(http.StatusBadRequest)
					msg := "A resource with this identifier already exists"
					if scenario == "unclassified_bad_request" {
						msg = "Could not determine checkout result"
					}
					_, _ = fmt.Fprintf(w, `{"status":400,"error":"Bad Request","message":[%q]}`, msg)
				case "documented_refusal", "conflicting_refusal_status":
					w.WriteHeader(http.StatusForbidden)
					status := http.StatusForbidden
					if scenario == "conflicting_refusal_status" {
						status = http.StatusInternalServerError
					}
					_, _ = fmt.Fprintf(w, `{"status":%d,"error":"Forbidden","trace_id":"fixture"}`, status)
				case "validation_refusal":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"status":400,"error":"Bad Request","message":["product_id must be a string","success_url must be a valid URL"]}`)
				case "refusal_with_custom_price":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"status":400,"error":"Bad Request","message":"Product not found","custom_price":15000}`)
				case "http_400_null", "http_400_empty_object":
					w.WriteHeader(http.StatusBadRequest)
					if scenario == "http_400_null" {
						_, _ = io.WriteString(w, `null`)
					} else {
						_, _ = io.WriteString(w, `{}`)
					}
				case "malformed_json":
					_, _ = io.WriteString(w, `{"checkout_url":`)
				case "missing_checkout_url":
					_, _ = io.WriteString(w, `{"id":"ch_fixture"}`)
				case "blank_checkout_url":
					_, _ = io.WriteString(w, `{"id":"ch_fixture","checkout_url":"   "}`)
				case "relative_checkout_url":
					_, _ = io.WriteString(w, `{"id":"ch_fixture","checkout_url":"/checkout/session"}`)
				case "mismatched_request_id":
					_, _ = io.WriteString(w, `{"id":"ch_fixture","request_id":"another-purchase","checkout_url":"`+checkoutURL+`"}`)
				case "null_request_id", "empty_request_id":
					ref := `null`
					if scenario == "empty_request_id" {
						ref = `""`
					}
					_, _ = fmt.Fprintf(w, `{"request_id":%s,"checkout_url":%q}`, ref, checkoutURL)
				case "nested_recurring_order":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"product":"fixture","order":{"type":"recurring"},"checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "non_checkout_resource":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"object":"subscription","checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "non_order_resource":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"order":{"object":"refund"},"checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "refusal_with_checkout_resource":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"status":400,"message":"Product not found","object":"checkout"}`)
				case "nested_other_product":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"product":"fixture","order":{"product":"prod_other"},"checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "nested_paid_order":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"order":{"status":"paid"},"checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "checkout_with_subscription":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"product":"fixture","subscription":"sub_fixture","checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "refusal_with_order":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"status":400,"message":"Product not found","order":{"id":"ord_fixture","status":"paid"}}`)
				case "other_product":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"product":"other_product","checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "recurring_product":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"product":{"id":"fixture","billing_type":"recurring"},"checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "completed_checkout":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"status":"completed","checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "success_with_error":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"error":"Forbidden","checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "other_environment":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"mode":"test","checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "other_quantity":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"units":2,"checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "other_catalog_price":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"product":{"id":"fixture","price":10001,"currency":"USD"},"checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "other_catalog_currency":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"product":{"id":"fixture","price":10000,"currency":"EUR"},"checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "unexpected_custom_price":
					_, _ = fmt.Fprintf(w, `{"request_id":%q,"product":"fixture","custom_price":15000,"checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "success":
					_, _ = fmt.Fprintf(w, `{"id":"ch_fixture","request_id":%q,"product":{"id":"fixture","billing_type":"onetime","price":10000.0,"currency":"USD"},"discount":{"type":"percentage","amount":10},"status":"pending","mode":"prod","units":1.0,"checkout_url":%q}`, checkout.RequestId, checkoutURL)
				case "http_401_with_checkout_url", "http_500_with_checkout_url":
					status := http.StatusUnauthorized
					if scenario == "http_500_with_checkout_url" {
						status = http.StatusInternalServerError
					}
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `{"id":"ch_fixture","checkout_url":"`+checkoutURL+`"}`)
				case "truncated_body":
					w.Header().Set("Content-Length", "1000")
					_, _ = io.WriteString(w, `{"checkout_url":`)
				default:
					_, _ = io.WriteString(w, `{"id":"ch_fixture","checkout_url":"`+checkoutURL+`"}`)
				}
			}))
			defer provider.Close()
			endpoint, err := url.Parse(provider.URL)
			require.NoError(t, err)
			originalTransport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = originalTransport })
			http.DefaultTransport = walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
				if request.URL.Host != "api.creem.io" || request.URL.Scheme != "https" {
					return nil, fmt.Errorf("unexpected checkout endpoint: %s", request.URL.Host)
				}
				local := request.Clone(request.Context())
				local.URL.Scheme, local.URL.Host = endpoint.Scheme, endpoint.Host
				response, err := localTransport.RoundTrip(local)
				// TCP close is not a Go race-detector barrier. Wait for the simulated
				// provider's callback and body write to finish.
				select {
				case <-providerDone:
				case <-t.Context().Done():
					return nil, t.Context().Err()
				}
				return response, err
			})
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/checkout", strings.NewReader(`{"product_id":"fixture","payment_method":"creem","quota":999999,"request_id":"client-forged-id"}`))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusOK, recorder.Code)
			var response struct {
				Message    string          `json:"message"`
				MessageKey string          `json:"message_key"`
				TradeNo    string          `json:"trade_no"`
				Data       json.RawMessage `json:"data"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			var data map[string]string
			if scenario == "success" || scenario == "callback_before_response" {
				require.NoError(t, common.Unmarshal(response.Data, &data))
				assert.Equal(t, "success", response.Message)
				assert.Equal(t, checkoutURL, data["checkout_url"])
			} else {
				assert.Equal(t, "error", response.Message)
				assert.NotContains(t, recorder.Body.String(), checkoutURL)
			}
			var order model.TopUp
			select {
			case order = <-observed:
			default:
				t.Fatal("checkout did not reach the isolated HTTP provider")
			}
			definiteRefusal := scenario == "explicit_rejection" || scenario == "documented_refusal" || scenario == "validation_refusal"
			if response.Message == "success" {
				assert.Equal(t, order.TradeNo, data["order_id"])
			} else if definiteRefusal {
				assert.Equal(t, "Failed to start payment", response.MessageKey)
				assert.Empty(t, response.TradeNo)
			} else {
				assert.Equal(t, "Payment request result is unknown. Check Order History before trying again.", response.MessageKey)
				assert.Equal(t, order.TradeNo, response.TradeNo)
			}
			require.NoError(t, model.DB.First(&order, order.Id).Error)
			var invitee, inviter model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			var facts []model.ReferralRebate
			require.NoError(t, model.DB.Find(&facts).Error)
			if strings.HasPrefix(scenario, "callback_before_") {
				assert.Equal(t, common.TopUpStatusSuccess, order.Status)
				assert.Equal(t, 990, invitee.Quota)
				assert.Equal(t, 107, inviter.AffQuota)
				require.Len(t, facts, 1)
			} else {
				// Creem historically retains even explicit create failures as pending.
				// An operator-completable local order is not proof of platform payment.
				assert.Equal(t, common.TopUpStatusPending, order.Status)
				assert.Zero(t, order.CompleteTime)
				assert.Equal(t, -10, invitee.Quota)
				assert.Equal(t, 7, inviter.AffQuota)
				assert.Equal(t, 11, inviter.AffHistoryQuota)
				assert.Empty(t, facts)
			}
			common.QuotaPerUnit = 20
			setting.CreemProducts = `[{"productId":"fixture","price":200,"currency":"USD","quota":10000}]`
			if scenario == "recurring_product" {
				payload := map[string]any{"eventType": "checkout.completed", "object": map[string]any{"request_id": order.TradeNo,
					"order": map[string]any{"status": "paid", "type": "recurring", "amount_paid": 9000}}}
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, model.PaymentProviderCreem, payload))
				require.Equal(t, http.StatusOK, recorder.Code)
				require.NoError(t, model.DB.First(&order, order.Id).Error)
				assert.Equal(t, common.TopUpStatusPending, order.Status)
				require.NoError(t, model.DB.First(&invitee, 902).Error)
				assert.Equal(t, -10, invitee.Quota)
				require.NoError(t, model.DB.Find(&facts).Error)
				assert.Empty(t, facts)
				return
			}
			if definiteRefusal {
				// Do not invent platform success after explicit rejection. Exercise
				// only the original authorized manual-completion path.
				manual := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodPost, "/manual", strings.NewReader(fmt.Sprintf(`{"trade_no":%q}`, order.TradeNo)))
				request.Header.Set("Content-Type", "application/json")
				router.ServeHTTP(manual, request)
				assert.Contains(t, manual.Body.String(), `"success":true`)
			} else {
				for range 2 {
					sendPaidCallback(order.TradeNo)
				}
			}
			require.NoError(t, model.DB.First(&order, order.Id).Error)
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			require.NoError(t, model.DB.Find(&facts).Error)
			assert.Equal(t, common.TopUpStatusSuccess, order.Status)
			require.NotNil(t, order.CreditedQuota)
			assert.Equal(t, 1000, *order.CreditedQuota)
			assert.Equal(t, 990, invitee.Quota)
			assert.Equal(t, 107, inviter.AffQuota)
			assert.Equal(t, 111, inviter.AffHistoryQuota)
			require.Len(t, facts, 1)
			assert.Equal(t, order.Id, facts[0].TopUpID)
			assert.EqualValues(t, 1000, facts[0].CreditedQuota)
			assert.EqualValues(t, 100, facts[0].RewardQuota)
			assert.Equal(t, order.CompleteTime, facts[0].SettledAt)
			assert.EqualValues(t, 1, requests.Load())
		})
	}
}

func TestWalletStripeCheckoutSDKLogsExcludeProviderResponse(t *testing.T) {
	for _, flow := range []string{"wallet", "subscription"} {
		for _, responseStatus := range []int{http.StatusOK, http.StatusBadRequest} {
			t.Run(flow+"/"+strconv.Itoa(responseStatus), func(t *testing.T) {
				router, _ := walletCheckoutFixture(t)
				originalBackend, originalKey, originalStderr := stripe.GetBackend(stripe.APIBackend), stripe.Key, os.Stderr
				stderr, err := os.CreateTemp(t.TempDir(), "stripe-stderr-*")
				require.NoError(t, err)
				os.Stderr = stderr
				t.Cleanup(func() {
					os.Stderr = originalStderr
					stripe.SetBackend(stripe.APIBackend, originalBackend)
					stripe.Key = originalKey
					require.NoError(t, stderr.Close())
				})
				const privateData = "private-stripe-customer@example.invalid"
				seen := make(chan url.Values, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
					require.NoError(t, request.ParseForm())
					seen <- request.PostForm
					w.Header().Set("Request-Id", "req_safe_fixture")
					w.WriteHeader(responseStatus)
					if responseStatus == http.StatusOK {
						_, _ = w.Write([]byte("invalid checkout response: " + privateData))
						return
					}
					payload, err := common.Marshal(map[string]any{"error": map[string]string{"type": "invalid_request_error", "code": "parameter_invalid_empty", "message": privateData}})
					require.NoError(t, err)
					_, _ = w.Write(payload)
				}))
				defer server.Close()
				configuredBackend := stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(server.URL), HTTPClient: server.Client(), MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false)})
				stripe.SetBackend(stripe.APIBackend, configuredBackend)
				path, handler := "/api/user/self/stripe/pay", RequestStripePay
				body, err := common.Marshal(StripePayRequest{Amount: 100, PaymentMethod: "stripe"})
				require.NoError(t, err)
				if flow == "subscription" {
					require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}))
					plan := model.SubscriptionPlan{Id: 903, Title: "Stripe fixture plan", PriceAmount: 100, Enabled: true, StripePriceId: "price_fixture"}
					require.NoError(t, model.DB.Create(&plan).Error)
					model.InvalidateSubscriptionPlanCache(plan.Id)
					t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(plan.Id) })
					path, handler = "/api/subscription/stripe/pay", SubscriptionRequestStripePay
					body, err = common.Marshal(SubscriptionStripePayRequest{PlanId: plan.Id})
					require.NoError(t, err)
				}
				router.POST(path, func(c *gin.Context) { c.Set("id", 902) }, handler)
				output := walletPaymentLogCapture(t)
				request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				assert.Contains(t, recorder.Body.String(), "\"message\":\"error\"")
				var upstreamForm url.Values
				select {
				case upstreamForm = <-seen:
				default:
					t.Fatal("checkout did not reach the configured Stripe HTTP backend")
				}
				wantMode := "payment"
				if flow == "subscription" {
					wantMode = "subscription"
				}
				assert.Equal(t, wantMode, upstreamForm.Get("mode"))
				assert.Empty(t, upstreamForm.Get("client_reference_id"))
				if flow == "wallet" {
					marker := upstreamForm.Get("metadata[new_api_wallet_order]")
					require.NotEmpty(t, marker)
					assert.Contains(t, output.String(), stripeWalletTradeNo(marker))
					assert.NotContains(t, output.String(), marker)
					assert.NotContains(t, recorder.Body.String(), marker)
				} else {
					assert.Contains(t, output.String(), "plan_id=903")
					assert.Empty(t, upstreamForm.Get("customer_creation"))
				}
				assert.Same(t, configuredBackend, stripe.GetBackend(stripe.APIBackend))
				configuredBackend.(*stripe.BackendImplementation).LeveledLogger.Errorf("unrelated Stripe SDK diagnostic")
				logged, err := os.ReadFile(stderr.Name())
				require.NoError(t, err)
				assert.Contains(t, string(logged), "unrelated Stripe SDK diagnostic")
				assert.NotContains(t, string(logged), privateData)
				assert.NotContains(t, output.String(), privateData)
				if responseStatus == http.StatusBadRequest {
					assert.Contains(t, output.String(), "req_safe_fixture")
					assert.Contains(t, output.String(), "parameter_invalid_empty")
					assert.Contains(t, output.String(), "400")
				}
				if flow == "subscription" {
					var count int64
					require.NoError(t, model.DB.Model(&model.SubscriptionOrder{}).Count(&count).Error)
					assert.Zero(t, count)
					return
				}
				var order model.TopUp
				require.NoError(t, model.DB.First(&order).Error)
				if responseStatus == http.StatusOK {
					assert.Equal(t, common.TopUpStatusPending, order.Status)
				} else {
					assert.Equal(t, common.TopUpStatusFailed, order.Status)
				}
			})
		}
	}
}

func TestWalletReferralStripeCheckoutRejectionPreservesCompletionPolicy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantStatus string
	}{
		{"invalid_price", http.StatusBadRequest, `{"error":{"type":"invalid_request_error","code":"resource_missing","param":"line_items[0][price]","message":"No such price"}}`, common.TopUpStatusFailed},
		{"authentication_rejected", http.StatusUnauthorized, `{"error":{"type":"invalid_request_error","message":"Invalid API Key provided"}}`, common.TopUpStatusFailed},
		{"permission_rejected", http.StatusForbidden, `{"error":{"type":"invalid_request_error","message":"This API key does not have permission"}}`, common.TopUpStatusFailed},
		{"callback_before_rejection", http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"Invalid request"}}`, common.TopUpStatusSuccess},
		{"callback_before_conflicting_session", http.StatusOK, `{"id":"cs_different","url":"https://checkout.example.invalid/different"}`, common.TopUpStatusSuccess},
		{"idempotency_conflict", http.StatusConflict, `{"error":{"type":"idempotency_error","message":"Request is still in progress"}}`, common.TopUpStatusPending},
		{"mixed_error_and_session", http.StatusBadRequest, `{"error":{"type":"invalid_request_error"},"object":"checkout.session","id":"cs_fixture","url":"https://checkout.example.invalid/existing"}`, common.TopUpStatusPending},
		{"request_key_in_use", http.StatusBadRequest, `{"error":{"type":"invalid_request_error","code":"idempotency_key_in_use"}}`, common.TopUpStatusPending},
		{"provider_requests_retry", http.StatusBadRequest, `{"error":{"type":"invalid_request_error"}}`, common.TopUpStatusPending},
		{"server_error", http.StatusInternalServerError, `{"error":{"type":"api_error","message":"Unknown checkout result"}}`, common.TopUpStatusPending},
		{"unstructured_error", http.StatusBadRequest, "unstructured gateway response", common.TopUpStatusPending},
		{"missing_checkout_url", http.StatusOK, `{"id":"cs_fixture"}`, common.TopUpStatusPending},
		{"empty_checkout_url", http.StatusOK, `{"id":"cs_fixture","url":""}`, common.TopUpStatusPending},
		{"blank_checkout_url", http.StatusOK, `{"id":"cs_fixture","url":"   "}`, common.TopUpStatusPending},
		{"relative_checkout_url", http.StatusOK, `{"id":"cs_fixture","url":"/checkout/session"}`, common.TopUpStatusPending},
		{"mismatched_reference", http.StatusOK, `{"id":"cs_other","client_reference_id":"another-purchase","url":"https://checkout.example.invalid/other"}`, common.TopUpStatusPending},
		{"missing_session_id", http.StatusOK, `{"url":"https://checkout.example.invalid/unbound"}`, common.TopUpStatusPending},
		{"mismatched_metadata", http.StatusOK, `{"id":"cs_fixture","metadata":{"new_api_wallet_order":"another-checkout"},"url":"https://checkout.example.invalid/unbound"}`, common.TopUpStatusPending},
		{"null_metadata", http.StatusOK, `{"id":"cs_fixture","metadata":null,"url":"https://checkout.example.invalid/unbound"}`, common.TopUpStatusPending},
		{"empty_metadata", http.StatusOK, `{"id":"cs_fixture","metadata":{},"url":"https://checkout.example.invalid/unbound"}`, common.TopUpStatusPending},
		{"different_price", http.StatusOK, `{"id":"cs_fixture","line_items":{"data":[{"price":{"id":"price_other"},"quantity":100}]},"url":"https://checkout.example.invalid/other"}`, common.TopUpStatusPending},
		{"different_quantity", http.StatusOK, `{"id":"cs_fixture","line_items":{"data":[{"price":{"id":"price_fixture"},"quantity":1}]},"url":"https://checkout.example.invalid/other"}`, common.TopUpStatusPending},
		{"additional_item", http.StatusOK, `{"id":"cs_fixture","line_items":{"has_more":true,"data":[{"price":{"id":"price_fixture"},"quantity":100}]},"url":"https://checkout.example.invalid/other"}`, common.TopUpStatusPending},
		{"different_customer", http.StatusOK, `{"id":"cs_fixture","customer":"cus_other","url":"https://checkout.example.invalid/other"}`, common.TopUpStatusPending},
		{"null_existing_customer", http.StatusOK, `{"id":"cs_fixture","customer":null,"url":"https://checkout.example.invalid/unbound"}`, common.TopUpStatusPending},
		{"subscription_reference", http.StatusOK, `{"id":"cs_fixture","subscription":"sub_fixture","url":"https://checkout.example.invalid/plan"}`, common.TopUpStatusPending},
		{"recurring_price", http.StatusOK, `{"id":"cs_fixture","mode":"payment","line_items":{"data":[{"price":{"id":"price_fixture","type":"recurring"},"quantity":100}]},"url":"https://checkout.example.invalid/plan"}`, common.TopUpStatusPending},
		{"subscription_checkout", http.StatusOK, `{"id":"cs_fixture","mode":"subscription","url":"https://checkout.example.invalid/subscription"}`, common.TopUpStatusPending},
		{"success_with_error", http.StatusOK, `{"id":"cs_fixture","url":"https://checkout.example.invalid/existing","error":{"type":"invalid_request_error"}}`, common.TopUpStatusPending},
		{"other_environment", http.StatusOK, `{"id":"cs_fixture","livemode":true,"url":"https://checkout.example.invalid/live"}`, common.TopUpStatusPending},
		{"expired_checkout", http.StatusOK, `{"id":"cs_fixture","mode":"payment","status":"expired","url":"https://checkout.example.invalid/expired"}`, common.TopUpStatusPending},
		{"http_401_with_checkout_url", http.StatusUnauthorized, `{"id":"cs_fixture","url":"https://checkout.example.invalid/untrusted"}`, common.TopUpStatusPending},
		{"http_500_with_checkout_url", http.StatusInternalServerError, `{"id":"cs_fixture","url":"https://checkout.example.invalid/untrusted"}`, common.TopUpStatusPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			originalBackend, originalKey := stripe.GetBackend(stripe.APIBackend), stripe.Key
			t.Cleanup(func() {
				stripe.SetBackend(stripe.APIBackend, originalBackend)
				stripe.Key = originalKey
			})
			type checkoutObservation struct {
				order  model.TopUp
				marker string
			}
			observed := make(chan checkoutObservation, 1)
			existingCustomer := tc.name == "different_customer" || tc.name == "null_existing_customer"
			if existingCustomer {
				require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 902).Update("stripe_customer", "cus_original").Error)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if !assert.NoError(t, request.ParseForm()) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var order model.TopUp
				marker := request.Form.Get("metadata[new_api_wallet_order]")
				if !assert.NotEmpty(t, marker) || !assert.NoError(t, model.DB.Where("trade_no = ?", stripeWalletTradeNo(marker)).First(&order).Error) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				observed <- checkoutObservation{order, marker}
				if existingCustomer {
					assert.Equal(t, "cus_original", request.Form.Get("customer"))
				}
				if tc.wantStatus == common.TopUpStatusSuccess {
					callback := httptest.NewRecorder()
					router.ServeHTTP(callback, stripeCheckoutPaymentRequest(t, keys, "cs_recovery", marker, 90))
					assert.Equal(t, http.StatusOK, callback.Code)
				}
				if tc.name == "provider_requests_retry" {
					w.Header().Set("Stripe-Should-Retry", "true")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(server.URL), HTTPClient: server.Client(), MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false)}))
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestStripePay)
			request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":100,"payment_method":"stripe"}`))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			assert.Contains(t, recorder.Body.String(), `"message":"error"`)
			var result checkoutObservation
			select {
			case result = <-observed:
			default:
				t.Fatal("checkout did not reach the isolated Stripe HTTP fixture")
			}
			order, marker := result.order, result.marker
			require.Equal(t, common.TopUpStatusPending, order.Status)
			var response struct {
				MessageKey string `json:"message_key"`
				TradeNo    string `json:"trade_no"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			if tc.wantStatus == common.TopUpStatusFailed {
				assert.Equal(t, "Failed to start payment", response.MessageKey)
				assert.Empty(t, response.TradeNo)
			} else {
				assert.Equal(t, "Payment request result is unknown. Check Order History before trying again.", response.MessageKey)
				assert.Equal(t, order.TradeNo, response.TradeNo)
			}
			require.NotNil(t, order.CreditedQuota)
			assert.Equal(t, 1000, *order.CreditedQuota)
			require.NoError(t, model.DB.First(&order, order.Id).Error)
			assert.Equal(t, tc.wantStatus, order.Status)
			if tc.wantStatus == common.TopUpStatusSuccess {
				assert.Positive(t, order.CompleteTime)
				require.NotNil(t, order.StripeSessionKey)
				assert.Equal(t, stripeTradeNo("cs_recovery"), *order.StripeSessionKey)
				assert.NotContains(t, recorder.Body.String(), "https://checkout.example.invalid/different")
				var buyer model.User
				require.NoError(t, model.DB.First(&buyer, order.UserId).Error)
				assert.Equal(t, 990, buyer.Quota)
				var rebates []model.ReferralRebate
				require.NoError(t, model.DB.Where("top_up_id = ?", order.Id).Find(&rebates).Error)
				require.Len(t, rebates, 1)
				assert.EqualValues(t, 100, rebates[0].RewardQuota)
				return
			}
			assert.Zero(t, order.CompleteTime)
			assert.Equal(t, 1000, *order.CreditedQuota)
			if tc.wantStatus == common.TopUpStatusFailed {
				recorder = httptest.NewRecorder()
				request = httptest.NewRequest(http.MethodPost, "/manual", strings.NewReader(fmt.Sprintf(`{"trade_no":%q}`, order.TradeNo)))
				request.Header.Set("Content-Type", "application/json")
				router.ServeHTTP(recorder, request)
				assert.Contains(t, recorder.Body.String(), `"success":false`)
			}
			var invitee, inviter model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, -10, invitee.Quota)
			assert.Equal(t, 7, inviter.AffQuota)
			var facts int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			assert.Zero(t, facts)
			if tc.wantStatus == common.TopUpStatusPending && tc.name != "subscription_checkout" && tc.name != "expired_checkout" {
				for range 2 {
					recorder = httptest.NewRecorder()
					router.ServeHTTP(recorder, stripeCheckoutPaymentRequest(t, keys, "cs_recovery", marker, 90))
					assert.Equal(t, http.StatusOK, recorder.Code)
				}
				require.NoError(t, model.DB.First(&invitee, 902).Error)
				assert.Equal(t, 990, invitee.Quota)
				require.NoError(t, model.DB.First(&order, order.Id).Error)
				assert.Equal(t, common.TopUpStatusSuccess, order.Status)
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
				assert.EqualValues(t, 1, facts)
			}
		})
	}
}

func (transport walletCheckoutTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func walletCheckoutFixture(t *testing.T) (*gin.Engine, *waffoutils.KeyPair) {
	t.Helper()
	router, keys := walletWebhookFixture(t)
	// Initialize the reserved-column quoting used by GetUserGroup through the
	// normal startup path, without opening another DB or running migrations.
	t.Setenv("LOG_SQL_DSN", "")
	master := common.IsMasterNode
	common.IsMasterNode = false
	err := model.InitLogDB()
	common.IsMasterNode = master
	require.NoError(t, err)
	oldPrice, oldMin := operation_setting.Price, operation_setting.MinTopUp
	oldPancakePrice, oldPancakeMin, oldStripeMin := setting.WaffoPancakeUnitPrice, setting.WaffoPancakeMinTopUp, setting.StripeMinTopUp
	oldRatio, oldDisplay := common.TopupGroupRatio2JSONString(), operation_setting.GetGeneralSetting().QuotaDisplayType
	oldDiscounts := operation_setting.GetPaymentSetting().AmountDiscount
	t.Cleanup(func() {
		operation_setting.Price, operation_setting.MinTopUp = oldPrice, oldMin
		setting.WaffoPancakeUnitPrice, setting.WaffoPancakeMinTopUp, setting.StripeMinTopUp = oldPancakePrice, oldPancakeMin, oldStripeMin
		operation_setting.GetGeneralSetting().QuotaDisplayType = oldDisplay
		operation_setting.GetPaymentSetting().AmountDiscount = oldDiscounts
		require.NoError(t, common.UpdateTopupGroupRatioByJSONString(oldRatio))
	})
	operation_setting.Price, operation_setting.MinTopUp = 1, 1
	setting.WaffoPancakeUnitPrice, setting.WaffoPancakeMinTopUp, setting.StripeMinTopUp = 1, 1, 1
	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeUSD
	operation_setting.GetPaymentSetting().AmountDiscount = map[int]float64{}
	require.NoError(t, common.UpdateTopupGroupRatioByJSONString(`{"default":1}`))
	setting.WaffoPancakeMerchantID = "MER_" + strings.Repeat("a", 22)
	setting.WaffoPancakeProductID = "PROD_" + strings.Repeat("b", 22)
	return router, keys
}

func TestWalletReferralCheckoutLocalFailurePreservesCompletionPolicy(t *testing.T) {
	for _, scenario := range []string{"epay_signing", "stripe_api_key", "waffo_sdk", "pancake_store", "pancake_merchant", "pancake_private_key", "pancake_product"} {
		t.Run(scenario, func(t *testing.T) {
			router, _ := walletCheckoutFixture(t)
			oldClient := http.DefaultClient
			var requests atomic.Int32
			http.DefaultClient = &http.Client{Transport: walletCheckoutTransport(func(*http.Request) (*http.Response, error) {
				requests.Add(1)
				return nil, errors.New("unexpected external request in local failure fixture")
			})}
			t.Cleanup(func() { http.DefaultClient = oldClient })
			handler, method := RequestWaffoPancakePay, model.PaymentMethodWaffoPancake
			switch scenario {
			case "epay_signing":
				operation_setting.EpayId = "invalid&partner"
				handler, method = RequestEpay, "alipay"
			case "stripe_api_key":
				setting.StripeApiSecret = "configured-but-invalid"
				handler, method = RequestStripePay, model.PaymentMethodStripe
			case "waffo_sdk":
				setting.WaffoApiKey = ""
				handler, method = RequestWaffoPay, model.PaymentMethodWaffo
			case "pancake_store":
				setting.WaffoPancakeStoreID = ""
			case "pancake_merchant":
				setting.WaffoPancakeMerchantID = "configured-but-invalid"
			case "pancake_private_key":
				setting.WaffoPancakePrivateKey = "configured-but-invalid"
			case "pancake_product":
				setting.WaffoPancakeProductID = "configured-but-invalid"
			}
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, handler)
			request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(fmt.Sprintf(`{"amount":100,"payment_method":%q}`, method)))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			assert.Contains(t, recorder.Body.String(), `"message":"error"`)
			assert.Zero(t, requests.Load(), "these failures must happen before any provider request")
			assert.NotContains(t, recorder.Body.String(), "Payment request result is unknown")
			assert.NotContains(t, recorder.Body.String(), `"trade_no"`)
			var orders []model.TopUp
			require.NoError(t, model.DB.Find(&orders).Error)
			tradeNo := "no-checkout-created"
			if scenario == "waffo_sdk" || strings.HasPrefix(scenario, "pancake_") {
				require.Len(t, orders, 1)
				assert.Equal(t, common.TopUpStatusFailed, orders[0].Status)
				require.NotNil(t, orders[0].CreditedQuota)
				assert.Equal(t, 1000, *orders[0].CreditedQuota)
				assert.Zero(t, orders[0].CompleteTime)
				tradeNo = orders[0].TradeNo
			} else {
				assert.Empty(t, orders, "the original Epay/Stripe local rejection created no order")
				if len(orders) > 0 {
					tradeNo = orders[0].TradeNo
				}
			}
			recorder = httptest.NewRecorder()
			request = httptest.NewRequest(http.MethodPost, "/manual", strings.NewReader(fmt.Sprintf(`{"trade_no":%q}`, tradeNo)))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(recorder, request)
			assert.Contains(t, recorder.Body.String(), `"success":false`)
			var invitee model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			assert.Equal(t, -10, invitee.Quota)
			var facts int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			assert.Zero(t, facts)
		})
	}
}

func TestWalletLocalCheckoutFailureKeepsOriginalReference(t *testing.T) {
	for _, provider := range []string{model.PaymentProviderWaffo, model.PaymentProviderWaffoPancake} {
		for _, status := range []string{common.TopUpStatusPending, common.TopUpStatusExpired} {
			t.Run(provider+"/"+status, func(t *testing.T) {
				router, _ := walletCheckoutFixture(t)
				handler := RequestWaffoPay
				if provider == model.PaymentProviderWaffo {
					setting.WaffoApiKey = ""
					service.WaffoHTTPTransport = walletWaffoSDKTransport(func(context.Context, *waffonet.HttpRequest) (*waffonet.HttpResponse, error) {
						t.Error("unexpected provider request before SDK initialization")
						return nil, errors.New("unexpected checkout")
					})
				} else {
					handler = RequestWaffoPancakePay
					setting.WaffoPancakeStoreID = ""
					http.DefaultClient = &http.Client{Transport: walletCheckoutTransport(func(*http.Request) (*http.Response, error) {
						t.Error("unexpected provider request without a configured store")
						return nil, errors.New("unexpected checkout")
					})}
				}
				if status == common.TopUpStatusPending {
					require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("test:unavailable_checkout_status", func(tx *gorm.DB) {
						if tx.Statement.Table == "top_ups" {
							tx.AddError(errors.New("checkout status write unavailable"))
						}
					}))
				} else {
					// The original already reached a terminal state before checkout failed locally.
					require.NoError(t, model.DB.Callback().Create().After("gorm:create").Register("test:expired_checkout", func(tx *gorm.DB) {
						if order, ok := tx.Statement.Dest.(*model.TopUp); ok {
							tx.AddError(tx.Session(&gorm.Session{NewDB: true}).Model(&model.TopUp{}).Where("id = ?", order.Id).UpdateColumn("status", status).Error)
						}
					}))
				}
				router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, handler)
				request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":100}`))
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				var orders []model.TopUp
				require.NoError(t, model.DB.Find(&orders).Error)
				require.Len(t, orders, 1)
				assert.Equal(t, status, orders[0].Status)
				assert.Zero(t, orders[0].CompleteTime)
				var reply struct {
					Success bool              `json:"success"`
					Key     string            `json:"message_key"`
					Params  map[string]string `json:"message_params"`
				}
				require.NoError(t, common.Unmarshal(response.Body.Bytes(), &reply))
				assert.False(t, reply.Success)
				assert.Equal(t, "Payment was not started. Check order {{trade_no}} in Order History.", reply.Key)
				assert.Equal(t, orders[0].TradeNo, reply.Params["trade_no"])
			})
		}
	}
}

type walletCheckoutCommitPool struct {
	gorm.ConnPool
	commit func(*sql.Tx) error
}

func (pool walletCheckoutCommitPool) BeginTx(ctx context.Context, options *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := pool.ConnPool.(gorm.TxBeginner).BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	return &walletCheckoutCommitTx{Tx: tx, commit: pool.commit}, nil
}

type walletCheckoutCommitTx struct {
	*sql.Tx
	commit func(*sql.Tx) error
}

func (tx *walletCheckoutCommitTx) Commit() error {
	return tx.commit(tx.Tx)
}

func TestWalletCheckoutContinuesOnlyItsConfirmedInsert(t *testing.T) {
	for _, outcome := range []string{"committed", "rolled_back", "lookup_unavailable", "different_owner", "changed_quota", "terminal_failed", "terminal_expired", "terminal_success", "conflict", "explicit_id"} {
		t.Run(outcome, func(t *testing.T) {
			router, _ := walletCheckoutFixture(t)
			healthy := model.DB
			if outcome == "conflict" || outcome == "explicit_id" {
				existing := walletWebhookOrder(t, model.PaymentProviderCreem, "existing-checkout")
				duplicate := *existing
				if outcome == "conflict" {
					duplicate.Id = 0
				}
				require.Error(t, duplicate.Insert())
				var total int64
				require.NoError(t, healthy.Model(&model.TopUp{}).Count(&total).Error)
				assert.EqualValues(t, 1, total)
				return
			}
			setting.CreemProducts = `[{"productId":"fixture","name":"Wallet fixture","price":100,"currency":"USD","quota":1000}]`
			var submitted string
			previous := http.DefaultTransport
			http.DefaultTransport = walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
				assert.Empty(t, submitted, "a checkout must be submitted at most once")
				var checkout CreemCheckoutRequest
				require.NoError(t, common.DecodeJson(request.Body, &checkout))
				submitted = checkout.RequestId
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"checkout_url":"https://checkout.example.invalid/original"}`))}, nil
			})
			t.Cleanup(func() { http.DefaultTransport = previous; model.DB = healthy })
			var original model.TopUp
			commits := 0
			pool := walletCheckoutCommitPool{ConnPool: healthy.Statement.ConnPool, commit: func(tx *sql.Tx) error {
				commits++
				if outcome == "rolled_back" {
					require.NoError(t, tx.Rollback())
				} else {
					require.NoError(t, tx.Commit())
					require.NoError(t, healthy.First(&original).Error)
					switch outcome {
					case "lookup_unavailable":
						const callbackName = "test:unavailable_checkout_lookup"
						require.NoError(t, healthy.Callback().Query().Before("gorm:query").Register(callbackName, func(db *gorm.DB) {
							if db.Statement.Table == "top_ups" {
								db.AddError(errors.New("checkout lookup unavailable"))
							}
						}))
						t.Cleanup(func() { _ = healthy.Callback().Query().Remove(callbackName) })
					case "different_owner":
						require.NoError(t, healthy.Model(&original).Updates(map[string]any{"user_id": 901, "status": common.TopUpStatusFailed}).Error)
					case "changed_quota":
						require.NoError(t, healthy.Model(&original).Updates(map[string]any{"credited_quota": 999, "status": common.TopUpStatusFailed}).Error)
					case "terminal_failed":
						require.NoError(t, healthy.Model(&original).Update("status", common.TopUpStatusFailed).Error)
					case "terminal_expired":
						require.NoError(t, healthy.Model(&original).Update("status", common.TopUpStatusExpired).Error)
					case "terminal_success":
						// Synthetic post-settlement row for checkout read-back only.
						require.NoError(t, healthy.Model(&original).Updates(map[string]any{"status": common.TopUpStatusSuccess, "complete_time": original.CreateTime + 1, "settlement_audit": `{"source":"payment"}`}).Error)
					}
				}
				return errors.New("isolated checkout commit acknowledgement unavailable")
			}}
			wrapped := healthy.Session(&gorm.Session{NewDB: true})
			wrapped.Statement = &gorm.Statement{DB: wrapped, Context: t.Context(), ConnPool: pool}
			model.DB = wrapped
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestCreemPay)
			request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"product_id":"fixture","payment_method":"creem"}`))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, 1, commits)
			if outcome == "committed" {
				require.NotEmpty(t, original.TradeNo)
				assert.Equal(t, original.TradeNo, submitted)
				assert.Contains(t, response.Body.String(), fmt.Sprintf(`"order_id":%q`, original.TradeNo))
				assert.Contains(t, response.Body.String(), `"checkout_url":"https://checkout.example.invalid/original"`)
			} else {
				assert.Empty(t, submitted)
				assert.Contains(t, response.Body.String(), `"success":false`)
				assert.NotContains(t, response.Body.String(), "checkout_url")
				assert.NotContains(t, response.Body.String(), "Payment request result is unknown")
				if strings.HasPrefix(outcome, "terminal_") {
					assert.Contains(t, response.Body.String(), fmt.Sprintf(`"trade_no":%q`, original.TradeNo))
				} else {
					assert.NotContains(t, response.Body.String(), `"trade_no"`)
				}
			}
		})
	}
}

func TestWalletReferralPancakeUnknownCheckoutKeepsFrozenPendingOrder(t *testing.T) {
	for _, scenario := range []string{"late_callback", "manual_then_callback", "callback_before_response_loss", "non_json_remote_error", "session_http500", "session_http401", "token_http500", "token_http401", "session_timeout", "token_timeout", "missing_session_id", "blank_session_id", "empty_checkout_url", "blank_checkout_url", "relative_checkout_url", "conflicting_checkout_fragment", "empty_buyer_token", "blank_buyer_token", "successful_checkout"} {
		t.Run(scenario, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			var quoted string
			if scenario == "successful_checkout" {
				// 100.125 USD is exactly halfway between two cents, even in binary.
				setting.WaffoPancakeUnitPrice = 1.00125
				router.POST("/quote", func(c *gin.Context) { c.Set("id", 902) }, RequestWaffoPancakeAmount)
				r := httptest.NewRequest(http.MethodPost, "/quote", strings.NewReader(`{"amount":100}`))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				router.ServeHTTP(w, r)
				var quote struct {
					Data string `json:"data"`
				}
				require.NoError(t, common.Unmarshal(w.Body.Bytes(), &quote))
				quoted = quote.Data
			}
			observed := make(chan model.TopUp, 1)
			providerDone := make(chan struct{})
			var observeCheckout, completeProvider sync.Once
			var firstOrder model.TopUp
			var remoteOrder atomic.Pointer[model.TopUp]
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/v1/graphql" {
					stored := remoteOrder.Load()
					if !assert.NotNil(t, stored) {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					body, err := common.Marshal(map[string]any{"data": map[string]any{"onetimeOrder": map[string]any{
						"id": "ORD_fixture", "orderMerchantExternalId": stored.TradeNo, "status": "completed", "testMode": true, "currency": "USD",
						"store": map[string]string{"id": "store_fixture"}, "priceSnapshot": map[string]string{"currency": "USD", "subtotal": formatWaffoPancakeAmount(stored.Money)},
					}}})
					if assert.NoError(t, err) {
						_, _ = w.Write(body)
					}
					return
				}
				if request.URL.Path == "/v1/actions/auth/issue-session-token" {
					w.Header().Set("Content-Type", "application/json")
					if scenario == "token_http500" {
						w.WriteHeader(http.StatusInternalServerError)
					} else if scenario == "token_http401" {
						w.WriteHeader(http.StatusUnauthorized)
					}
					if scenario == "empty_buyer_token" || scenario == "blank_buyer_token" {
						token := ""
						if scenario == "blank_buyer_token" {
							token = "   "
						}
						_, _ = fmt.Fprintf(w, `{"data":{"token":%q,"expiresAt":"2099-01-01T00:00:00Z"}}`, token)
						return
					}
					_, _ = w.Write([]byte(`{"data":{"token":"fixture","expiresAt":"2099-01-01T00:00:00Z"}}`))
					return
				}
				defer completeProvider.Do(func() { close(providerDone) })
				if !assert.Equal(t, "/v1/actions/checkout/create-session", request.URL.Path) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var payload struct {
					OrderMerchantExternalID string `json:"orderMerchantExternalId"`
					PriceSnapshot           struct {
						Amount string `json:"amount"`
					} `json:"priceSnapshot"`
				}
				if !assert.NoError(t, common.DecodeJson(request.Body, &payload)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if scenario == "successful_checkout" {
					assert.Equal(t, "100.13", payload.PriceSnapshot.Amount)
					assert.Equal(t, payload.PriceSnapshot.Amount, quoted, "unchanged pricing must quote the provider's cents")
				}
				var order model.TopUp
				if !assert.NoError(t, model.DB.Where("trade_no = ?", payload.OrderMerchantExternalID).First(&order).Error) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				remoteOrder.Store(&order)
				// The SDK's idempotency header allows net/http to retry after a
				// reused connection loses its response. Observe the original
				// checkout once, but verify every attempt keeps its local order.
				observeCheckout.Do(func() {
					firstOrder = order
					assert.Equal(t, common.TopUpStatusPending, order.Status)
					assert.Equal(t, 1000, *order.CreditedQuota)
					observed <- order
					if scenario == "callback_before_response_loss" {
						recorder := httptest.NewRecorder()
						router.ServeHTTP(recorder, walletWebhookRequest(t, keys, model.PaymentProviderWaffoPancake, order.TradeNo, "90", true))
						assert.Equal(t, http.StatusOK, recorder.Code)
					}
				})
				assert.Equal(t, firstOrder.Id, order.Id)
				assert.Equal(t, firstOrder.TradeNo, order.TradeNo)
				if scenario == "non_json_remote_error" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte("remote response is not JSON"))
					return
				}
				switch scenario {
				case "missing_session_id":
					_, _ = w.Write([]byte(`{"data":{"checkoutUrl":"https://checkout.example.invalid/pancake","expiresAt":"2099-01-01T00:00:00Z"}}`))
					return
				case "blank_session_id":
					_, _ = w.Write([]byte(`{"data":{"sessionId":"   ","checkoutUrl":"https://checkout.example.invalid/pancake","expiresAt":"2099-01-01T00:00:00Z"}}`))
					return
				case "empty_checkout_url", "blank_checkout_url", "relative_checkout_url", "conflicting_checkout_fragment":
					checkoutURL := ""
					switch scenario {
					case "blank_checkout_url":
						checkoutURL = "   "
					case "relative_checkout_url":
						checkoutURL = "/checkout/session"
					case "conflicting_checkout_fragment":
						checkoutURL = "https://checkout.example.invalid/pancake#receipt"
					}
					_, _ = fmt.Fprintf(w, `{"data":{"sessionId":"CS_fixture","checkoutUrl":%q,"expiresAt":"2099-01-01T00:00:00Z"}}`, checkoutURL)
					return
				case "session_http500", "session_http401", "token_http500", "token_http401", "empty_buyer_token", "blank_buyer_token", "session_timeout", "token_timeout", "successful_checkout":
					if scenario == "session_http500" {
						w.WriteHeader(http.StatusInternalServerError)
					} else if scenario == "session_http401" {
						w.WriteHeader(http.StatusUnauthorized)
					}
					_, _ = w.Write([]byte(`{"data":{"sessionId":"CS_fixture","checkoutUrl":"https://checkout.example.invalid/pancake","expiresAt":"2099-01-01T00:00:00Z"}}`))
					return
				}
				// The provider received the signed create request, then its TCP
				// response was lost. No API rejection is invented by the fixture.
				connection, _, err := w.(http.Hijacker).Hijack()
				if assert.NoError(t, err) {
					_ = connection.Close()
				}
			}))
			defer server.Close()
			target, err := url.Parse(server.URL)
			require.NoError(t, err)
			oldClient := http.DefaultClient
			http.DefaultClient = &http.Client{Transport: walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
				if request.URL.Host != "api.waffo.ai" {
					return nil, fmt.Errorf("unexpected checkout host: %s", request.URL.Host)
				}
				if request.URL.Path != "/v1/graphql" {
					_, bounded := request.Context().Deadline()
					assert.True(t, bounded, "both remote checkout requests must have a server-side deadline")
				}
				local := request.Clone(request.Context())
				local.URL.Scheme, local.URL.Host = target.Scheme, target.Host
				response, err := server.Client().Transport.RoundTrip(local)
				if request.URL.Path == "/v1/actions/checkout/create-session" {
					// Establish a Go synchronization edge after callback logging;
					// closing a TCP connection alone is not a race-detector barrier.
					select {
					case <-providerDone:
					case <-request.Context().Done():
						return nil, request.Context().Err()
					}
				}
				if (scenario == "session_timeout" && request.URL.Path == "/v1/actions/checkout/create-session") ||
					(scenario == "token_timeout" && request.URL.Path == "/v1/actions/auth/issue-session-token") {
					// The remote request completed, but its response was lost to a
					// deadline. The other concurrent request may also have succeeded.
					if response != nil && response.Body != nil {
						response.Body.Close()
					}
					return nil, context.DeadlineExceeded
				}
				return response, err
			})}
			t.Cleanup(func() { http.DefaultClient = oldClient })
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestWaffoPancakePay)
			recorder := httptest.NewRecorder()
			// Incoming HTTP requests normally have no deadline. The payment
			// boundary must bound both SDK requests without relying on the caller.
			request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":100}`))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(recorder, request)
			if scenario == "successful_checkout" {
				assert.Contains(t, recorder.Body.String(), `"message":"success"`)
				assert.Contains(t, recorder.Body.String(), "https://checkout.example.invalid/pancake#token=fixture")
			} else {
				assert.Contains(t, recorder.Body.String(), `"message":"error"`)
				assert.NotContains(t, recorder.Body.String(), "checkout.example.invalid")
			}
			var order model.TopUp
			select {
			case order = <-observed:
			default:
				t.Fatal("checkout did not reach the isolated HTTP provider fixture")
			}
			if scenario != "successful_checkout" {
				var response struct {
					MessageKey string `json:"message_key"`
					TradeNo    string `json:"trade_no"`
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
				assert.Equal(t, "Payment request result is unknown. Check Order History before trying again.", response.MessageKey)
				assert.Equal(t, order.TradeNo, response.TradeNo)
			}
			require.NoError(t, model.DB.First(&order, order.Id).Error)
			if scenario == "callback_before_response_loss" {
				assert.Equal(t, common.TopUpStatusSuccess, order.Status)
			} else {
				assert.Equal(t, common.TopUpStatusPending, order.Status)
				assert.Zero(t, order.CompleteTime)
			}
			common.QuotaPerUnit = 20
			if scenario == "manual_then_callback" {
				recorder = httptest.NewRecorder()
				request = httptest.NewRequest(http.MethodPost, "/manual", strings.NewReader(fmt.Sprintf(`{"trade_no":%q}`, order.TradeNo)))
				request.Header.Set("Content-Type", "application/json")
				router.ServeHTTP(recorder, request)
				assert.Contains(t, recorder.Body.String(), `"success":true`)
			}
			for range 2 {
				recorder = httptest.NewRecorder()
				router.ServeHTTP(recorder, walletWebhookRequest(t, keys, model.PaymentProviderWaffoPancake, order.TradeNo, "90", true))
				require.Equal(t, http.StatusOK, recorder.Code)
			}
			require.NoError(t, model.DB.First(&order, order.Id).Error)
			assert.Equal(t, common.TopUpStatusSuccess, order.Status)
			assert.Equal(t, 1000, *order.CreditedQuota)
			var invitee, inviter model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, 990, invitee.Quota)
			assert.Equal(t, 107, inviter.AffQuota)
			var facts []model.ReferralRebate
			require.NoError(t, model.DB.Find(&facts).Error)
			require.Len(t, facts, 1)
			assert.EqualValues(t, 1000, facts[0].CreditedQuota)
			assert.EqualValues(t, 100, facts[0].RewardQuota)
		})
	}
}

func TestWalletPancakeSharedCheckoutPreservesSubscriptionDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, failedPath string
		status           int
		localFailure     bool
		accepted         bool
	}{
		{name: "session_http401", failedPath: "/v1/actions/checkout/create-session", status: http.StatusUnauthorized},
		{name: "session_http500", failedPath: "/v1/actions/checkout/create-session", status: http.StatusInternalServerError},
		{name: "token_http401", failedPath: "/v1/actions/auth/issue-session-token", status: http.StatusUnauthorized},
		{name: "token_http500", failedPath: "/v1/actions/auth/issue-session-token", status: http.StatusInternalServerError},
		{name: "empty_checkout_url"},
		{name: "empty_buyer_token"},
		{name: "local_product_rejection", localFailure: true},
		{name: "successful_checkout", accepted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			sqlDB, err := model.DB.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(2)
			require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}, &model.UserSubscription{}))
			plan := model.SubscriptionPlan{Id: 905, Title: "Pancake shared checkout fixture", PriceAmount: 100, Enabled: true, DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1, WaffoPancakeProductId: setting.WaffoPancakeProductID}
			if tc.localFailure {
				plan.WaffoPancakeProductId = "invalid-product"
			}
			require.NoError(t, model.DB.Create(&plan).Error)
			model.InvalidateSubscriptionPlanCache(plan.Id)
			t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(plan.Id) })
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if request.URL.Path == tc.failedPath {
					w.WriteHeader(tc.status)
				}
				switch request.URL.Path {
				case "/v1/actions/auth/issue-session-token":
					if tc.name == "empty_buyer_token" {
						_, _ = w.Write([]byte(`{"data":{"token":"","expiresAt":"2099-01-01T00:00:00Z"}}`))
						return
					}
					_, _ = w.Write([]byte(`{"data":{"token":"fixture","expiresAt":"2099-01-01T00:00:00Z"}}`))
				case "/v1/actions/checkout/create-session":
					if tc.name == "empty_checkout_url" {
						_, _ = w.Write([]byte(`{"data":{"sessionId":"CS_fixture","checkoutUrl":"","expiresAt":"2099-01-01T00:00:00Z"}}`))
						return
					}
					_, _ = w.Write([]byte(`{"data":{"sessionId":"CS_fixture","checkoutUrl":"https://checkout.example.invalid/subscription","expiresAt":"2099-01-01T00:00:00Z"}}`))
				default:
					t.Errorf("subscription must not enter wallet inquiry: %s", request.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			target, err := url.Parse(server.URL)
			require.NoError(t, err)
			oldClient := http.DefaultClient
			http.DefaultClient = &http.Client{Transport: walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
				if request.URL.Host != "api.waffo.ai" {
					return nil, fmt.Errorf("unexpected checkout host: %s", request.URL.Host)
				}
				_, bounded := request.Context().Deadline()
				assert.True(t, bounded, "shared subscription checkout must also bound remote requests")
				local := request.Clone(request.Context())
				local.URL.Scheme, local.URL.Host = target.Scheme, target.Host
				return server.Client().Transport.RoundTrip(local)
			})}
			t.Cleanup(func() { http.DefaultClient = oldClient })
			router.POST("/subscription-checkout", func(c *gin.Context) { c.Set("id", 902) }, SubscriptionRequestWaffoPancakePay)
			request := httptest.NewRequest(http.MethodPost, "/subscription-checkout", strings.NewReader(`{"plan_id":905}`))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			if tc.accepted {
				assert.Contains(t, recorder.Body.String(), `"message":"success"`)
			} else {
				assert.Contains(t, recorder.Body.String(), `"message":"error"`)
				assert.NotContains(t, recorder.Body.String(), "checkout.example.invalid")
			}
			var order model.SubscriptionOrder
			require.NoError(t, model.DB.Where("user_id = ?", 902).First(&order).Error)
			require.True(t, strings.HasPrefix(order.TradeNo, "WAFFO_PANCAKE_SUB-"))
			wantStatus := common.TopUpStatusPending
			if tc.localFailure {
				wantStatus = common.TopUpStatusFailed
				assert.Zero(t, requests.Load())
			} else {
				assert.EqualValues(t, 2, requests.Load())
			}
			assert.Equal(t, wantStatus, order.Status)
			for range 2 {
				callback := httptest.NewRecorder()
				router.ServeHTTP(callback, walletWebhookRequest(t, keys, model.PaymentProviderWaffoPancake, order.TradeNo, "90", true))
				if tc.localFailure {
					assert.Equal(t, http.StatusInternalServerError, callback.Code)
				} else {
					assert.Equal(t, http.StatusOK, callback.Code)
				}
			}
			var subscriptions, rebates int64
			require.NoError(t, model.DB.Model(&model.UserSubscription{}).Count(&subscriptions).Error)
			if tc.localFailure {
				assert.Zero(t, subscriptions)
			} else {
				assert.EqualValues(t, 1, subscriptions)
				require.NoError(t, model.DB.First(&order, order.Id).Error)
				assert.Equal(t, common.TopUpStatusSuccess, order.Status)
			}
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
			assert.Zero(t, rebates)
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, -10, buyer.Quota)
			assert.Equal(t, 7, inviter.AffQuota)
		})
	}
}

func TestWalletPancakeSubscriptionLookupFailureRemainsRetryable(t *testing.T) {
	for _, scenario := range []string{"lookup_unavailable", "missing_order", "wrong_provider", "wrong_buyer", "invalid_signature"} {
		t.Run(scenario, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			sqlDB, err := model.DB.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(2)
			require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}, &model.UserSubscription{}))
			plan := model.SubscriptionPlan{Id: 905, Title: "Pancake subscription retry fixture", PriceAmount: 100, Enabled: true, DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1}
			require.NoError(t, model.DB.Create(&plan).Error)
			model.InvalidateSubscriptionPlanCache(plan.Id)
			t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(plan.Id) })
			order := model.SubscriptionOrder{UserId: 902, PlanId: plan.Id, Money: 100, TradeNo: "WAFFO_PANCAKE_SUB-lookup-original", PaymentMethod: model.PaymentMethodWaffoPancake, PaymentProvider: model.PaymentProviderWaffoPancake, Status: common.TopUpStatusPending}
			require.NoError(t, order.Insert())
			original := walletWebhookRequest(t, keys, model.PaymentProviderWaffoPancake, order.TradeNo, "100.00", true)
			originalBody, err := io.ReadAll(original.Body)
			require.NoError(t, err)
			first := original.Clone(t.Context())
			first.Body = io.NopCloser(bytes.NewReader(originalBody))
			if scenario == "invalid_signature" {
				first.Header.Set("X-Waffo-Signature", "invalid")
			} else if scenario != "lookup_unavailable" {
				tradeNo, buyer := order.TradeNo, "new-api-user-902"
				switch scenario {
				case "missing_order":
					tradeNo = "WAFFO_PANCAKE_SUB-absent"
				case "wrong_provider":
					tradeNo = "WAFFO_PANCAKE_SUB-other-provider"
					require.NoError(t, model.DB.Create(&model.SubscriptionOrder{UserId: 902, PlanId: plan.Id, TradeNo: tradeNo, PaymentProvider: model.PaymentProviderStripe, Status: common.TopUpStatusPending}).Error)
				case "wrong_buyer":
					buyer = "new-api-user-901"
				}
				first = signedWalletWebhookRequest(t, keys, model.PaymentProviderWaffoPancake, map[string]any{
					"id": "event_unrelated_subscription", "eventType": "order.completed", "mode": "test", "storeId": "store_fixture",
					"data": map[string]any{"orderId": "ORD_fixture", "orderMerchantExternalId": tradeNo, "merchantProvidedBuyerIdentity": buyer, "amount": "100.00", "currency": "USD"},
				})
			}
			injected := false
			if scenario == "lookup_unavailable" {
				require.NoError(t, model.DB.Callback().Query().Before("gorm:query").Register("test:pancake_subscription_lookup_unavailable", func(tx *gorm.DB) {
					if !injected && tx.Statement.Table == "subscription_orders" {
						injected = true
						tx.AddError(errors.New("isolated subscription lookup unavailable"))
					}
				}))
				t.Cleanup(func() {
					assert.NoError(t, model.DB.Callback().Query().Remove("test:pancake_subscription_lookup_unavailable"))
				})
			}
			for attempt := range 3 {
				request := first
				if attempt > 0 {
					// Replay the original signed body and timestamp, not a new
					// checkout or newly signed substitute for the failed delivery.
					request = original.Clone(t.Context())
					request.Body = io.NopCloser(bytes.NewReader(originalBody))
				}
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				wantHTTP := http.StatusOK
				if attempt == 0 {
					if scenario == "lookup_unavailable" {
						require.True(t, injected, "the real subscription lookup must reach the fault boundary")
						wantHTTP = http.StatusInternalServerError
					} else if scenario == "invalid_signature" {
						wantHTTP = http.StatusUnauthorized
					}
				}
				assert.Equal(t, wantHTTP, response.Code)
				assert.NotContains(t, response.Body.String(), "isolated subscription lookup unavailable")
				require.NoError(t, model.DB.First(&order, order.Id).Error)
				var subscriptions, topups, rebates int64
				require.NoError(t, model.DB.Model(&model.UserSubscription{}).Count(&subscriptions).Error)
				require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&topups).Error)
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
				if attempt == 0 {
					assert.Equal(t, common.TopUpStatusPending, order.Status)
					assert.Zero(t, order.CompleteTime)
					assert.Zero(t, subscriptions)
					assert.Zero(t, topups)
				} else {
					assert.Equal(t, common.TopUpStatusSuccess, order.Status)
					assert.EqualValues(t, 1, subscriptions)
					assert.EqualValues(t, 1, topups)
					assert.Equal(t, string(originalBody), order.ProviderPayload)
				}
				assert.Zero(t, rebates)
				var buyer, inviter model.User
				require.NoError(t, model.DB.First(&buyer, 902).Error)
				require.NoError(t, model.DB.First(&inviter, 901).Error)
				assert.Equal(t, -10, buyer.Quota)
				assert.Zero(t, inviter.Quota)
				assert.Equal(t, 7, inviter.AffQuota)
				assert.Equal(t, 11, inviter.AffHistoryQuota)
			}
		})
	}
}

func TestWalletReferralManualCompletionRejectsSubscriptionDisplayOrder(t *testing.T) {
	router, _ := walletWebhookFixture(t)
	order := walletWebhookOrder(t, model.PaymentProviderStripe, "subscription_display")
	require.NoError(t, model.DB.Create(&model.SubscriptionOrder{UserId: 902, PlanId: 1, TradeNo: order.TradeNo, PaymentProvider: model.PaymentProviderStripe, Status: common.TopUpStatusPending}).Error)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/manual", strings.NewReader(`{"trade_no":"subscription_display"}`))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recorder, request)
	assert.Contains(t, recorder.Body.String(), `"success":false`)
	var user model.User
	require.NoError(t, model.DB.First(&user, 902).Error)
	assert.Equal(t, -10, user.Quota)
	reloaded, err := model.GetTopUpByTradeNoWithError(order.TradeNo)
	require.NoError(t, err)
	assert.Equal(t, common.TopUpStatusPending, reloaded.Status)
	assert.Zero(t, reloaded.CompleteTime)
	var facts int64
	require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
	assert.Zero(t, facts)
}

func TestWalletStripePaymentPreservesCustomerForNextCheckout(t *testing.T) {
	for _, tc := range []struct {
		name, event, want string
		customer          any
	}{
		{"customer_id", "checkout.session.completed", "cus_paid", "cus_paid"},
		{"customer_null", "checkout.session.completed", "cus_existing", nil},
		{"customer_omitted", "checkout.session.async_payment_succeeded", "cus_existing", nil},
		{"expanded_customer", "checkout.session.async_payment_succeeded", "cus_paid", map[string]any{"id": "cus_paid", "object": "customer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 902).Update("stripe_customer", "cus_existing").Error)
			order := walletWebhookOrder(t, model.PaymentProviderStripe, "stripe-customer")
			object := map[string]any{"id": "cs_" + order.TradeNo, "mode": "payment", "status": "complete", "payment_status": "paid", "amount_total": 9000, "currency": "usd"}
			if tc.name != "customer_omitted" {
				object["customer"] = tc.customer
			}
			event := map[string]any{"type": tc.event, "data": map[string]any{"object": object}}
			for range 2 {
				w := httptest.NewRecorder()
				router.ServeHTTP(w, signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, event))
				require.Equal(t, http.StatusOK, w.Code)
			}
			var buyer model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			assert.Equal(t, tc.want, buyer.StripeCustomer)
			assert.Equal(t, 990, buyer.Quota)
			var rebates []model.ReferralRebate
			require.NoError(t, model.DB.Where("top_up_id = ?", order.Id).Find(&rebates).Error)
			require.Len(t, rebates, 1)
			assert.EqualValues(t, 100, rebates[0].RewardQuota)

			previous := stripe.GetBackend(stripe.APIBackend)
			t.Cleanup(func() { stripe.SetBackend(stripe.APIBackend, previous) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tc.want, r.FormValue("customer"))
				assert.Empty(t, r.FormValue("customer_creation"))
				_, _ = io.WriteString(w, `{"id":"cs_next","url":"https://checkout.example.invalid/next"}`)
			}))
			defer server.Close()
			stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(server.URL), HTTPClient: server.Client(), MaxNetworkRetries: stripe.Int64(0)}))
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestStripePay)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":1,"payment_method":"stripe"}`)))
			assert.Contains(t, w.Body.String(), `"message":"success"`)
		})
	}
}

func TestWalletReferralStripeDelayedPaymentSettlesOnlyAfterSuccessEvent(t *testing.T) {
	router, keys := walletWebhookFixture(t)
	order := walletWebhookOrder(t, model.PaymentProviderStripe, "stripe-delayed-payment")
	object := map[string]any{"mode": "payment", "payment_link": nil, "status": "complete", "payment_status": "unpaid", "id": "cs_" + order.TradeNo, "amount_total": 9000, "customer": "cus_fixture", "currency": "usd"}
	payload := map[string]any{"id": "evt_delayed", "object": "event", "type": "checkout.session.completed", "data": map[string]any{"object": object}}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, payload))
	require.Equal(t, http.StatusOK, recorder.Code)
	stored, err := model.GetTopUpByTradeNoWithError(order.TradeNo)
	require.NoError(t, err)
	assert.Equal(t, common.TopUpStatusPending, stored.Status)
	assert.Zero(t, stored.CompleteTime)
	var invitee model.User
	require.NoError(t, model.DB.First(&invitee, 902).Error)
	assert.Equal(t, -10, invitee.Quota)
	var count int64
	require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&count).Error)
	assert.Zero(t, count)

	// Stripe documents async_payment_succeeded as the success event for delayed
	// methods; its paid Checkout Session may follow an unpaid completed event.
	object["payment_status"] = "paid"
	for _, eventType := range []string{"checkout.session.async_payment_succeeded", "checkout.session.async_payment_succeeded", "checkout.session.completed"} {
		payload["type"] = eventType
		recorder = httptest.NewRecorder()
		router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, payload))
		require.Equal(t, http.StatusOK, recorder.Code)
	}
	require.NoError(t, model.DB.First(&invitee, 902).Error)
	assert.Equal(t, 990, invitee.Quota)
	var inviter model.User
	require.NoError(t, model.DB.First(&inviter, 901).Error)
	assert.Equal(t, 107, inviter.AffQuota)
	var facts []model.ReferralRebate
	require.NoError(t, model.DB.Find(&facts).Error)
	require.Len(t, facts, 1)
	assert.EqualValues(t, 100, facts[0].RewardQuota)
	stored, err = model.GetTopUpByTradeNoWithError(order.TradeNo)
	require.NoError(t, err)
	assert.Equal(t, common.TopUpStatusSuccess, stored.Status)
	assert.Equal(t, facts[0].SettledAt, stored.CompleteTime)
}

func TestWalletStripeContradictoryPaymentStatusPreservesOriginalOrder(t *testing.T) {
	router, keys := walletWebhookFixture(t)
	for _, tc := range []struct{ name, eventType, status, paymentStatus string }{
		{"async_success_unpaid", "checkout.session.async_payment_succeeded", "complete", "unpaid"},
		{"async_success_open", "checkout.session.async_payment_succeeded", "open", "paid"},
		{"async_failure_paid", "checkout.session.async_payment_failed", "complete", "paid"},
		{"expiry_paid", "checkout.session.expired", "expired", "paid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			order := walletWebhookOrder(t, model.PaymentProviderStripe, tc.name)
			payload := map[string]any{"id": "evt_" + tc.name, "object": "event", "type": tc.eventType, "data": map[string]any{"object": map[string]any{
				"object": "checkout.session", "id": "cs_" + order.TradeNo, "mode": "payment", "status": tc.status,
				"payment_status": tc.paymentStatus, "amount_total": 9000, "currency": "usd",
			}}}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, payload))
			require.Equal(t, http.StatusOK, w.Code)
			require.NoError(t, model.DB.First(order, order.Id).Error)
			assert.Equal(t, common.TopUpStatusPending, order.Status)
			assert.Zero(t, order.CompleteTime)
		})
	}
	var buyer, inviter model.User
	require.NoError(t, model.DB.First(&buyer, 902).Error)
	require.NoError(t, model.DB.First(&inviter, 901).Error)
	assert.Equal(t, -10, buyer.Quota)
	assert.Equal(t, 7, inviter.AffQuota)
	var rebates int64
	require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
	assert.Zero(t, rebates)
}

// These signed local fixtures model documented Checkout fields; they do not
// claim an attacker can forge a Stripe signature. A public Payment Link on the
// same account/environment accepts a payer-provided client_reference_id. A
// Connect endpoint can also receive API-created sessions owned by a connected
// account; this application's wallet checkout never uses Stripe-Account.
func TestWalletStripeCheckoutSourceCannotSettleOrTerminateAnotherOrder(t *testing.T) {
	for _, source := range []struct {
		name         string
		mode         string
		paymentLink  any
		account      string
		subscription string
		wallet       bool
	}{
		{name: "api_payment", mode: "payment", wallet: true},
		{name: "different_session_same_client_reference", mode: "payment"},
		{name: "different_metadata_same_session", mode: "payment"},
		{name: "connected_account_payment", mode: "payment", account: "acct_other_merchant"},
		{name: "public_payment_link", mode: "payment", paymentLink: "plink_public_low_price"},
		{name: "expanded_payment_link", mode: "payment", paymentLink: map[string]any{"id": "plink_public_low_price"}},
		{name: "subscription", mode: "subscription"},
		{name: "payment_with_subscription", mode: "payment", subscription: "sub_fixture"},
		{name: "setup", mode: "setup"},
		{name: "missing_mode"},
	} {
		for _, eventType := range []string{"checkout.session.completed", "checkout.session.async_payment_succeeded", "checkout.session.async_payment_failed", "checkout.session.expired"} {
			t.Run(source.name+"/"+eventType, func(t *testing.T) {
				router, keys := walletWebhookFixture(t)
				order := walletWebhookOrder(t, model.PaymentProviderStripe, "stripe-source-order")
				object := map[string]any{"id": "cs_" + order.TradeNo, "object": "checkout.session", "mode": source.mode, "payment_link": source.paymentLink, "status": "complete", "payment_status": "paid", "client_reference_id": order.TradeNo, "amount_total": 100, "customer": "cus_fixture", "currency": "usd"}
				if source.name == "different_session_same_client_reference" {
					object["id"] = "cs_unrelated"
				} else if source.name == "different_metadata_same_session" {
					object["metadata"] = map[string]string{"new_api_wallet_order": "unrelated"}
				}
				if source.wallet {
					object["subscription"] = nil
				} else if source.subscription != "" {
					object["subscription"] = source.subscription
				}
				wantStatus := common.TopUpStatusPending
				if source.wallet {
					wantStatus = common.TopUpStatusSuccess
				}
				switch eventType {
				case "checkout.session.expired":
					object["status"], object["payment_status"] = "expired", "unpaid"
					if source.wallet {
						wantStatus = common.TopUpStatusExpired
					}
				case "checkout.session.async_payment_failed":
					object["payment_status"] = "unpaid"
					if source.wallet {
						wantStatus = common.TopUpStatusFailed
					}
				}
				payload := map[string]any{"id": "evt_source", "object": "event", "type": eventType, "account": source.account, "data": map[string]any{"object": object}}
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, payload))
				require.Equal(t, http.StatusOK, recorder.Code)
				stored, err := model.GetTopUpByTradeNoWithError(order.TradeNo)
				require.NoError(t, err)
				assert.Equal(t, wantStatus, stored.Status)
				var user model.User
				require.NoError(t, model.DB.First(&user, 902).Error)
				var rebates int64
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
				if wantStatus == common.TopUpStatusSuccess {
					assert.Equal(t, 990, user.Quota)
					assert.EqualValues(t, 1, rebates)
				} else {
					assert.Equal(t, -10, user.Quota)
					assert.Zero(t, rebates)
				}
				if source.wallet {
					return
				}

				// Ignoring an unrelated Checkout must preserve the legitimate
				// API-created checkout and its discounted payment, including retries.
				for range 2 {
					recorder = httptest.NewRecorder()
					router.ServeHTTP(recorder, walletWebhookRequest(t, keys, model.PaymentProviderStripe, order.TradeNo, "9000", true))
					require.Equal(t, http.StatusOK, recorder.Code)
				}
				require.NoError(t, model.DB.First(&user, 902).Error)
				assert.Equal(t, 990, user.Quota)
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
				assert.EqualValues(t, 1, rebates)
				stored, err = model.GetTopUpByTradeNoWithError(order.TradeNo)
				require.NoError(t, err)
				assert.Equal(t, common.TopUpStatusSuccess, stored.Status)
			})
		}
	}
}

func TestWalletStripeRecoveryCannotSwitchOrdersOrSessions(t *testing.T) {
	router, keys := walletWebhookFixture(t)
	const marker, secondMarker = "server-correlation-first", "server-correlation-second"
	const sessionID = "cs_initial_recovery"
	first, second := stripeWalletTradeNo(marker), stripeWalletTradeNo(secondMarker)
	upstream := stripeTradeNo("cs_upstream")
	const legacy = "ref_legacy_custom"
	for _, tradeNo := range []string{first, second, upstream, legacy} {
		order := model.TopUp{
			UserId: 902, Amount: 100, Money: 100, TradeNo: tradeNo, Status: common.TopUpStatusPending,
			PaymentMethod: model.PaymentMethodStripe, PaymentProvider: model.PaymentProviderStripe,
		}
		require.NoError(t, order.Insert())
	}
	logs := walletPaymentLogCapture(t)
	for _, tc := range []struct {
		sessionID, marker, clientRef string
		wantStatus                   int
	}{
		{"", marker, first, http.StatusBadRequest},
		{sessionID, "", legacy, http.StatusOK},
		{sessionID, first, first, http.StatusOK},
		{"cs_upstream", marker, first, http.StatusOK},
	} {
		object := map[string]any{
			"id": tc.sessionID, "mode": "payment", "status": "complete", "payment_status": "paid",
			"client_reference_id": tc.clientRef, "amount_total": 10000, "currency": "usd",
		}
		if tc.marker != "" {
			object["metadata"] = map[string]string{"new_api_wallet_order": tc.marker}
		}
		payload := map[string]any{"type": "checkout.session.completed", "data": map[string]any{"object": object}}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, payload))
		assert.Equal(t, tc.wantStatus, response.Code)
	}
	var count int64
	require.NoError(t, model.DB.Model(&model.TopUp{}).Where("stripe_session_key IS NOT NULL OR status <> ?", common.TopUpStatusPending).Count(&count).Error)
	require.Zero(t, count)

	const fault = "test:stripe_session_binding"
	require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register(fault, func(tx *gorm.DB) {
		if tx.Statement.Table == "top_ups" {
			tx.AddError(errors.New("checkout binding unavailable"))
		}
	}))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, stripeCheckoutPaymentRequest(t, keys, sessionID, marker, 10000))
	require.NoError(t, model.DB.Callback().Update().Remove(fault))
	require.Equal(t, http.StatusInternalServerError, response.Code)

	for _, tc := range []struct{ sessionID, marker string }{
		{sessionID, marker}, {sessionID, secondMarker}, {"cs_other", marker}, {sessionID, marker},
		{"cs_upstream", ""}, {"cs_upstream", ""},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, stripeCheckoutPaymentRequest(t, keys, tc.sessionID, tc.marker, 10000))
		require.Equal(t, http.StatusOK, response.Code)
	}
	for _, tc := range []struct{ tradeNo, sessionID string }{{first, sessionID}, {upstream, "cs_upstream"}, {second, ""}, {legacy, ""}} {
		order, err := model.GetTopUpByTradeNoWithError(tc.tradeNo)
		require.NoError(t, err)
		if tc.sessionID == "" {
			assert.Nil(t, order.StripeSessionKey)
			assert.Equal(t, common.TopUpStatusPending, order.Status)
			continue
		}
		require.NotNil(t, order.StripeSessionKey)
		assert.Equal(t, stripeTradeNo(tc.sessionID), *order.StripeSessionKey)
		assert.Equal(t, common.TopUpStatusSuccess, order.Status)
		receipt, err := common.Marshal(order)
		require.NoError(t, err)
		assert.NotContains(t, string(receipt), "stripe_session_key")
		assert.NotContains(t, string(receipt), tc.sessionID)
	}
	assert.NotContains(t, logs.String(), marker)
	assert.NotContains(t, logs.String(), sessionID)
	var buyer model.User
	require.NoError(t, model.DB.First(&buyer, 902).Error)
	assert.Equal(t, 1990, buyer.Quota)
	require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&count).Error)
	assert.EqualValues(t, 2, count)
}

func TestWalletStripeSourceCheckPreservesSubscriptionDispatch(t *testing.T) {
	for _, eventType := range []string{"checkout.session.completed", "checkout.session.async_payment_succeeded", "checkout.session.async_payment_failed", "checkout.session.expired"} {
		t.Run(eventType, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			setting.StripePriceId = "" // The wallet Price is independent of the plan Price.
			require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}, &model.UserSubscription{}))
			plan := model.SubscriptionPlan{Id: 904, Title: "Stripe dispatch fixture", PriceAmount: 100, Enabled: true, StripePriceId: "price_fixture", DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1}
			require.NoError(t, model.DB.Create(&plan).Error)
			model.InvalidateSubscriptionPlanCache(plan.Id)
			t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(plan.Id) })
			previous := stripe.GetBackend(stripe.APIBackend)
			t.Cleanup(func() { stripe.SetBackend(stripe.APIBackend, previous) })
			transport := walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
				require.NoError(t, request.ParseForm())
				assert.Equal(t, "subscription", request.Form.Get("mode"))
				assert.Equal(t, plan.StripePriceId, request.Form.Get("line_items[0][price]"))
				assert.Empty(t, request.Form.Get("customer_creation"))
				assert.Empty(t, request.Form.Get("client_reference_id"))
				body := `{"id":"cs_subscription_fixture","object":"checkout.session","mode":"subscription","status":"open","line_items":{"data":[{"price":{"id":"price_fixture","type":"recurring"},"quantity":1}]},"url":"https://checkout.example.invalid/plan"}`
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
				HTTPClient: &http.Client{Transport: transport}, MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false),
			}))
			router.POST("/subscription", func(c *gin.Context) { c.Set("id", 902) }, SubscriptionRequestStripePay)
			create := httptest.NewRecorder()
			router.ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/subscription", strings.NewReader(`{"plan_id":904}`)))
			require.Contains(t, create.Body.String(), "https://checkout.example.invalid/plan")
			require.NotContains(t, create.Body.String(), "cs_subscription_fixture")
			var order model.SubscriptionOrder
			require.NoError(t, model.DB.First(&order).Error)
			require.Equal(t, stripeTradeNo("cs_subscription_fixture"), order.TradeNo)
			object := map[string]any{"id": "cs_subscription_fixture", "object": "checkout.session", "mode": "subscription", "payment_link": nil, "status": "complete", "payment_status": "paid", "client_reference_id": order.TradeNo, "amount_total": 9000, "currency": "usd"}
			wantStatus, wantSubscriptions := common.TopUpStatusSuccess, int64(1)
			switch eventType {
			case "checkout.session.expired":
				object["status"], object["payment_status"] = "expired", "unpaid"
				wantStatus, wantSubscriptions = common.TopUpStatusExpired, 0
			case "checkout.session.async_payment_failed":
				object["payment_status"] = "unpaid"
				wantStatus, wantSubscriptions = common.TopUpStatusPending, 0
			}
			payload := map[string]any{"id": "evt_subscription_source", "object": "event", "type": eventType, "data": map[string]any{"object": object}}
			// Even a matching client_reference_id cannot select another subscription.
			object["id"] = "cs_other_subscription"
			wrong := httptest.NewRecorder()
			router.ServeHTTP(wrong, signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, payload))
			require.Equal(t, http.StatusOK, wrong.Code)
			object["id"] = "cs_subscription_fixture"
			delete(object, "client_reference_id")
			if eventType == "checkout.session.async_payment_succeeded" {
				object["payment_status"] = "unpaid"
				wrong = httptest.NewRecorder()
				router.ServeHTTP(wrong, signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, payload))
				require.Equal(t, http.StatusOK, wrong.Code)
				object["payment_status"] = "paid"
			}
			require.NoError(t, model.DB.First(&order, order.Id).Error)
			require.Equal(t, common.TopUpStatusPending, order.Status)
			// A cold plan lookup and database time must use the transaction's
			// connection. Bound stalled callbacks if the single-slot pool regresses.
			model.InvalidateSubscriptionPlanCache(plan.Id)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			db := model.DB
			model.DB = db.WithContext(ctx)
			defer func() { model.DB = db }()
			for range 2 {
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, payload))
				require.Equal(t, http.StatusOK, recorder.Code)
			}
			require.NoError(t, model.DB.First(&order, order.Id).Error)
			assert.Equal(t, wantStatus, order.Status)
			var subscriptions, rebates int64
			require.NoError(t, model.DB.Model(&model.UserSubscription{}).Count(&subscriptions).Error)
			assert.Equal(t, wantSubscriptions, subscriptions)
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
			assert.Zero(t, rebates)
			var user model.User
			require.NoError(t, model.DB.First(&user, 902).Error)
			assert.Equal(t, -10, user.Quota)
		})
	}
}

func TestWalletReferralStripeZeroPaymentRequiresExplicitCompletedAmount(t *testing.T) {
	for _, tc := range []struct {
		name           string
		amount         any
		status         string
		paymentStatus  string
		subscription   bool
		wantHTTP       int
		wantSettlement bool
	}{
		{name: "completed free wallet", amount: 0, status: "complete", paymentStatus: "no_payment_required", wantHTTP: http.StatusOK, wantSettlement: true},
		{name: "paid zero wallet", amount: 0, status: "complete", paymentStatus: "paid", wantHTTP: http.StatusOK, wantSettlement: true},
		{name: "paid seven digit minor units", amount: 1_000_000, status: "complete", paymentStatus: "paid", wantHTTP: http.StatusOK, wantSettlement: true},
		{name: "free checkout string is not an integer", amount: "0", status: "complete", paymentStatus: "no_payment_required", wantHTTP: http.StatusInternalServerError},
		{name: "free checkout null amount", status: "complete", paymentStatus: "no_payment_required", wantHTTP: http.StatusInternalServerError},
		{name: "free checkout nonzero amount", amount: 9000, status: "complete", paymentStatus: "no_payment_required", wantHTTP: http.StatusInternalServerError},
		{name: "free checkout not complete", amount: 0, status: "open", paymentStatus: "no_payment_required", wantHTTP: http.StatusOK},
		{name: "zero still unpaid", amount: 0, status: "complete", paymentStatus: "unpaid", wantHTTP: http.StatusOK},
		{name: "free subscription retains original branch", amount: 0, status: "complete", paymentStatus: "no_payment_required", subscription: true, wantHTTP: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			tradeNo := "stripe-zero-payment"
			sessionID := "cs_" + tradeNo
			if tc.subscription {
				tradeNo = stripeTradeNo(sessionID)
				require.NoError(t, model.DB.Create(&model.SubscriptionOrder{UserId: 902, PlanId: 1, TradeNo: tradeNo, PaymentProvider: model.PaymentProviderStripe, Status: common.TopUpStatusPending}).Error)
			} else {
				walletWebhookOrder(t, model.PaymentProviderStripe, tradeNo)
			}
			object := map[string]any{"mode": "payment", "payment_link": nil, "status": tc.status, "payment_status": tc.paymentStatus, "id": sessionID, "amount_total": tc.amount, "currency": "usd"}
			if tc.subscription {
				object["mode"] = "subscription"
			}
			payload := map[string]any{"id": "evt_zero", "object": "event", "type": "checkout.session.completed", "data": map[string]any{"object": object}}
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, payload))
			assert.Equal(t, tc.wantHTTP, recorder.Code)
			var invitee model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			var facts int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			stored, err := model.GetTopUpByTradeNoWithError(tradeNo)
			if tc.subscription {
				require.ErrorIs(t, err, gorm.ErrRecordNotFound)
				var subscription model.SubscriptionOrder
				require.NoError(t, model.DB.Where("trade_no = ?", tradeNo).First(&subscription).Error)
				assert.Equal(t, common.TopUpStatusPending, subscription.Status)
				assert.Zero(t, subscription.CompleteTime)
				assert.Equal(t, -10, invitee.Quota)
				assert.Zero(t, facts)
				return
			}
			require.NoError(t, err)
			if tc.wantSettlement {
				assert.Equal(t, 990, invitee.Quota)
				assert.Equal(t, common.TopUpStatusSuccess, stored.Status)
				assert.EqualValues(t, 1, facts)
			} else {
				assert.Equal(t, -10, invitee.Quota)
				assert.Equal(t, common.TopUpStatusPending, stored.Status)
				assert.Zero(t, stored.CompleteTime)
				assert.Zero(t, facts)
			}
		})
	}
}

// walletPancakeInquiryTransport supplies normal provider order snapshots for
// existing callback/transaction fixtures. The dedicated inquiry regression
// below overrides this boundary with independent mismatches and failures.
type walletPancakeInquiryTransport struct {
	t         *testing.T
	next      http.RoundTripper
	mu        sync.Mutex
	responses map[string][]byte
}

func (transport *walletPancakeInquiryTransport) setResult(payload map[string]any) {
	transport.t.Helper()
	data := payload["data"].(map[string]any)
	tradeNo, _ := data["orderMerchantExternalId"].(string)
	orderID, _ := data["orderId"].(string)
	price := "100.00"
	if topUp, err := model.GetTopUpByTradeNoWithError(tradeNo); err == nil {
		price = formatWaffoPancakeAmount(topUp.Money)
	}
	body, err := common.Marshal(map[string]any{"data": map[string]any{"onetimeOrder": map[string]any{
		"id": orderID, "orderMerchantExternalId": tradeNo, "status": "completed",
		"testMode": payload["mode"] == "test", "currency": "USD", "store": map[string]any{"id": payload["storeId"]},
		"priceSnapshot": map[string]string{"currency": "USD", "subtotal": price},
	}}})
	require.NoError(transport.t, err)
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.responses == nil {
		transport.responses = make(map[string][]byte)
	}
	transport.responses[orderID] = body
}

func (transport *walletPancakeInquiryTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Host != "api.waffo.ai" || request.URL.Path != "/v1/graphql" {
		next := transport.next
		if next == nil {
			next = http.DefaultTransport
		}
		return next.RoundTrip(request)
	}
	var query struct {
		Variables map[string]string `json:"variables"`
	}
	if err := common.DecodeJson(request.Body, &query); err != nil {
		return nil, err
	}
	transport.mu.Lock()
	body := transport.responses[query.Variables["id"]]
	transport.mu.Unlock()
	if body == nil {
		return nil, fmt.Errorf("missing Pancake inquiry fixture for %s", query.Variables["id"])
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
}

func TestWalletPancakeQueriesMerchantOrderBeforeSettlement(t *testing.T) {
	for _, scenario := range []string{
		"discount and tax", "zero charged", "other environment", "missing environment",
		"other order", "other external order", "other store", "other currency", "not completed", "missing order",
		"query errors", "empty response", "null response", "nil response", "malformed response", "credential rejected", "rejected with data", "server error with data", "lost response",
	} {
		t.Run(scenario, func(t *testing.T) {
			router, platformKeys := walletWebhookFixture(t)
			merchantKeys, err := waffoutils.GenerateKeyPair()
			require.NoError(t, err)
			setting.WaffoPancakeMerchantID = "MER_AbCdEfGhIjKlMnOpQrStUv"
			setting.WaffoPancakePrivateKey = merchantKeys.PrivateKey
			order := walletWebhookOrder(t, model.PaymentProviderWaffoPancake, "pancake-inquiry-original-order")
			charged := "90.00"
			if scenario == "zero charged" {
				charged = "0"
			}
			price := map[string]any{"currency": "USD", "subtotal": "100.00", "taxAmount": "10.00", "total": "110.00"}
			remoteOrder := map[string]any{"id": "ORD_fixture", "orderMerchantExternalId": order.TradeNo, "status": "completed", "testMode": true, "currency": "USD", "priceSnapshot": price, "store": map[string]string{"id": "store_fixture"}}
			response := map[string]any{"data": map[string]any{"onetimeOrder": remoteOrder}}
			switch scenario {
			case "other environment":
				remoteOrder["testMode"] = false
			case "missing environment":
				delete(remoteOrder, "testMode")
			case "other order":
				remoteOrder["id"] = "ORD_other"
			case "other external order":
				remoteOrder["orderMerchantExternalId"] = "another-local-order"
			case "other store":
				remoteOrder["store"] = map[string]string{"id": "another-store"}
			case "other currency":
				remoteOrder["currency"] = "EUR"
			case "not completed":
				remoteOrder["status"] = "pending"
			case "missing order":
				response["data"] = map[string]any{"onetimeOrder": nil}
			case "query errors":
				response["errors"] = []map[string]string{{"message": "not authorized"}}
			}
			body, err := common.Marshal(response)
			require.NoError(t, err)
			switch scenario {
			case "empty response":
				body = nil
			case "null response":
				body = []byte("null")
			case "malformed response":
				body = []byte("{")
			}
			request := walletWebhookRequest(t, platformKeys, model.PaymentProviderWaffoPancake, order.TradeNo, charged, true)
			oldClient := http.DefaultClient
			t.Cleanup(func() { http.DefaultClient = oldClient })
			queries := 0
			recovered := false
			http.DefaultClient = &http.Client{Transport: walletCheckoutTransport(func(req *http.Request) (*http.Response, error) {
				queries++
				assert.Equal(t, "https://api.waffo.ai/v1/graphql", req.URL.String())
				assert.Equal(t, http.MethodPost, req.Method)
				assert.Equal(t, setting.WaffoPancakeMerchantID, req.Header.Get("X-Merchant-Id"))
				assert.Empty(t, req.Header.Get("X-Idempotency-Key"), "read queries must not reuse the checkout action cache")
				raw, err := io.ReadAll(req.Body)
				if !assert.NoError(t, err) {
					return nil, err
				}
				hash := sha256.Sum256(raw)
				canonical := "POST\n/v1/graphql\n" + req.Header.Get("X-Timestamp") + "\n" + base64.StdEncoding.EncodeToString(hash[:])
				assert.True(t, waffoutils.Verify(canonical, req.Header.Get("X-Signature"), merchantKeys.PublicKey), "the installed SDK must sign the actual query body")
				var query struct {
					Query     string            `json:"query"`
					Variables map[string]string `json:"variables"`
				}
				assert.NoError(t, common.Unmarshal(raw, &query))
				assert.Contains(t, query.Query, "onetimeOrder")
				assert.Contains(t, query.Query, "orderMerchantExternalId")
				assert.Contains(t, query.Query, "testMode")
				assert.Equal(t, "ORD_fixture", query.Variables["id"])
				if recovered {
					body = []byte(`{"data":{"onetimeOrder":{"id":"ORD_fixture","orderMerchantExternalId":"pancake-inquiry-original-order","status":"completed","testMode":true,"currency":"USD","store":{"id":"store_fixture"},"priceSnapshot":{"currency":"USD","subtotal":"100.00","taxAmount":"10.00","total":"110.00"}}}}`)
				} else if scenario == "lost response" {
					return nil, io.ErrUnexpectedEOF
				} else if scenario == "nil response" {
					return nil, nil
				} else if scenario == "rejected with data" {
					return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
				} else if scenario == "server error with data" {
					return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
				} else if scenario == "credential rejected" {
					return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(`{"errors":[{"message":"credential rejected"}]}`)), Header: make(http.Header)}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
			})}
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			valid := scenario == "discount and tax" || scenario == "zero charged"
			wantStatus := http.StatusInternalServerError
			if valid {
				wantStatus = http.StatusOK
			}
			assert.Equal(t, wantStatus, recorder.Code, recorder.Body.String())
			assert.Equal(t, 1, queries)
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			var facts int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			if !valid {
				assert.Equal(t, -10, buyer.Quota)
				assert.Equal(t, 7, inviter.AffQuota)
				assert.Zero(t, facts)
				stored, err := model.GetTopUpByTradeNoWithError(order.TradeNo)
				require.NoError(t, err)
				assert.Equal(t, common.TopUpStatusPending, stored.Status)
				assert.Zero(t, stored.CompleteTime)
			}
			// Corrected provider data or restored credentials retry the original
			// order. A known SQL success remains recoverable without the API.
			recovered = true
			for range 2 {
				retry := httptest.NewRecorder()
				router.ServeHTTP(retry, walletWebhookRequest(t, platformKeys, model.PaymentProviderWaffoPancake, order.TradeNo, charged, true))
				assert.Equal(t, http.StatusOK, retry.Code, retry.Body.String())
			}
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			assert.Equal(t, 990, buyer.Quota)
			assert.Equal(t, 107, inviter.AffQuota)
			assert.EqualValues(t, 1, facts)
			wantQueries := 2
			if valid {
				wantQueries = 1
			}
			assert.Equal(t, wantQueries, queries)
		})
	}
}

func TestWalletReferralPancakePreservesStoreEnvironmentAndBuyerBinding(t *testing.T) {
	for _, scenario := range []string{"other store", "other buyer", "missing buyer", "missing local order", "other environment", "test signature for production", "production signature for test", "valid production", "missing environment"} {
		t.Run(scenario, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			productionKeys, err := waffoutils.GenerateKeyPair()
			require.NoError(t, err)
			t.Setenv("WAFFO_WEBHOOK_PROD_PUBLIC_KEY", productionKeys.PublicKey)
			order := walletWebhookOrder(t, model.PaymentProviderWaffoPancake, "pancake-bound-order")
			data := map[string]any{"orderId": "ORD_fixture", "orderMerchantExternalId": order.TradeNo, "merchantProvidedBuyerIdentity": "new-api-user-902", "amount": "90.00", "currency": "USD"}
			payload := map[string]any{"id": "evt_bound_order", "eventType": "order.completed", "mode": "test", "storeId": "store_fixture", "data": data}
			wantHTTP := http.StatusOK
			switch scenario {
			case "other store":
				payload["storeId"] = "other_store"
				wantHTTP = http.StatusUnauthorized
			case "other buyer":
				data["merchantProvidedBuyerIdentity"] = "new-api-user-901"
			case "missing buyer":
				delete(data, "merchantProvidedBuyerIdentity")
			case "missing local order":
				data["orderMerchantExternalId"] = "unknown_order"
			case "test signature for production":
				payload["mode"] = "prod"
				wantHTTP = http.StatusUnauthorized
			case "production signature for test":
				keys = productionKeys
				wantHTTP = http.StatusUnauthorized
			case "valid production":
				payload["mode"] = "prod"
				keys = productionKeys
			case "missing environment":
				delete(payload, "mode")
				wantHTTP = http.StatusUnauthorized
			}
			request := signedWalletWebhookRequest(t, keys, model.PaymentProviderWaffoPancake, payload)
			if scenario == "other environment" || payload["mode"] == "prod" {
				request.URL.Path = "/waffo_pancake/prod"
			}
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			assert.Equal(t, wantHTTP, recorder.Code)
			var invitee model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			stored, err := model.GetTopUpByTradeNoWithError(order.TradeNo)
			require.NoError(t, err)
			var facts int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			if scenario == "valid production" {
				assert.Equal(t, 990, invitee.Quota)
				assert.Equal(t, common.TopUpStatusSuccess, stored.Status)
				assert.NotZero(t, stored.CompleteTime)
				assert.EqualValues(t, 1, facts)
			} else {
				assert.Equal(t, -10, invitee.Quota)
				assert.Equal(t, common.TopUpStatusPending, stored.Status)
				assert.Zero(t, stored.CompleteTime)
				assert.Zero(t, facts)
			}
		})
	}
}

func TestWalletCheckoutDisplaySnapshotPreservesPricingAndCapacity(t *testing.T) {
	for _, provider := range []string{model.PaymentProviderEpay, model.PaymentProviderWaffo, model.PaymentProviderWaffoPancake} {
		for _, display := range []struct {
			before, after                  string
			quota                          int
			money                          float64
			quotaPerUnit, nextQuotaPerUnit float64
			amount, normalized             int64
		}{
			{operation_setting.QuotaDisplayTypeTokens, operation_setting.QuotaDisplayTypeUSD, 100, 10, 10, 10, 100, 10},
			{operation_setting.QuotaDisplayTypeUSD, operation_setting.QuotaDisplayTypeTokens, 1000, 100, 10, 10, 100, 100},
			{operation_setting.QuotaDisplayTypeUSD, operation_setting.QuotaDisplayTypeUSD, 1000, 100, 10, 100, 100, 100},
			{operation_setting.QuotaDisplayTypeTokens, operation_setting.QuotaDisplayTypeTokens, 100, 10, 10, 100, 100, 10},
			{operation_setting.QuotaDisplayTypeTokens, operation_setting.QuotaDisplayTypeTokens, 110, 100, 1.1, 1.1, 110, 100},
		} {
			for _, capacity := range []string{"exact_capacity", "exceeds_capacity"} {
				t.Run(fmt.Sprintf("%s/%s/%g_to_%g/%s", provider, display.before, display.quotaPerUnit, display.nextQuotaPerUnit, capacity), func(t *testing.T) {
					router, keys := walletCheckoutFixture(t)
					oldOptions := common.OptionMap
					common.OptionMap = make(map[string]string)
					t.Cleanup(func() { common.OptionMap = oldOptions })
					operation_setting.GetGeneralSetting().QuotaDisplayType = display.before
					common.QuotaPerUnit = display.quotaPerUnit
					initialQuota := common.MaxWalletQuota - display.quota
					if capacity == "exceeds_capacity" {
						initialQuota++
					}
					require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 902).Update("quota", initialQuota).Error)
					changed := false
					const callbackName = "test:checkout_display_change"
					require.NoError(t, model.DB.Callback().Query().After("gorm:query").Register(callbackName, func(tx *gorm.DB) {
						if tx.Statement.Table == "users" && !changed {
							changed = true
							// Run the real option persistence/runtime update after the first
							// user read, before pricing and order creation.
							assert.NoError(t, model.UpdateOptionsBulk(map[string]string{
								"general_setting.quota_display_type": display.after,
								"QuotaPerUnit":                       strconv.FormatFloat(display.nextQuotaPerUnit, 'f', -1, 64),
								"Price":                              "2", "WaffoUnitPrice": "2", "WaffoPancakeUnitPrice": "2",
							}))
						}
					}))
					t.Cleanup(func() { assert.NoError(t, model.DB.Callback().Query().Remove(callbackName)) })
					oldClient := http.DefaultClient
					oldWaffoPrice, oldWaffoMin := setting.WaffoUnitPrice, setting.WaffoMinTopUp
					t.Cleanup(func() {
						http.DefaultClient = oldClient
						setting.WaffoUnitPrice, setting.WaffoMinTopUp = oldWaffoPrice, oldWaffoMin
					})
					setting.WaffoUnitPrice, setting.WaffoMinTopUp = 1, 1
					var externalRequests atomic.Int32
					var checkoutAmount atomic.Value
					var checkoutExternalID atomic.Value
					http.DefaultClient = &http.Client{Transport: walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
						externalRequests.Add(1)
						if request.URL.Path == "/v1/graphql" {
							// Preserve the provider's original checkout snapshot even
							// after local display/rate settings change during the request.
							response, err := common.Marshal(map[string]any{"data": map[string]any{"onetimeOrder": map[string]any{
								"id": "ORD_fixture", "orderMerchantExternalId": checkoutExternalID.Load(), "status": "completed", "testMode": true, "currency": "USD",
								"store": map[string]string{"id": "store_fixture"}, "priceSnapshot": map[string]any{"currency": "USD", "subtotal": checkoutAmount.Load()},
							}}})
							if err != nil {
								return nil, err
							}
							return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(response))}, nil
						}
						body := "{\"data\":{\"token\":\"fixture\",\"expiresAt\":\"2099-01-01T00:00:00Z\"}}"
						if request.URL.Path == "/v1/actions/checkout/create-session" {
							var payload map[string]any
							if err := common.DecodeJson(request.Body, &payload); err != nil {
								return nil, err
							}
							price, ok := payload["priceSnapshot"].(map[string]any)
							if !ok {
								return nil, errors.New("missing checkout price snapshot")
							}
							checkoutAmount.Store(price["amount"])
							checkoutExternalID.Store(payload["orderMerchantExternalId"])
							assert.Equal(t, "USD", payload["currency"])
							assert.Equal(t, setting.WaffoPancakeProductID, payload["productId"])
							assert.NotEqual(t, "client-chosen-order", payload["orderMerchantExternalId"])
							body = "{\"data\":{\"sessionId\":\"ses_fixture\",\"checkoutUrl\":\"https://checkout.example.invalid/fixture\",\"expiresAt\":\"2099-01-01T00:00:00Z\"}}"
						}
						return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
					})}
					handler, body := RequestEpay, fmt.Sprintf("{\"amount\":%d,\"payment_method\":\"alipay\"}", display.amount)
					if provider == model.PaymentProviderWaffo {
						handler, body = RequestWaffoPay, fmt.Sprintf("{\"amount\":%d}", display.amount)
						// Waffo owns its transport. Fail local SDK validation to keep the
						// permanent test offline after the frozen order has been created.
						setting.WaffoPrivateKey = "invalid-local-fixture-key"
					} else if provider == model.PaymentProviderWaffoPancake {
						handler = RequestWaffoPancakePay
						// Client-supplied checkout identities, currency and prices cannot
						// replace the original server-generated order and quote.
						body = fmt.Sprintf(`{"amount":%d,"orderMerchantExternalId":"client-chosen-order","productId":"PROD_client","currency":"EUR","priceSnapshot":{"amount":"0"}}`, display.amount)
					}
					router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, handler)
					request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(body))
					request.Header.Set("Content-Type", "application/json")
					recorder := httptest.NewRecorder()
					router.ServeHTTP(recorder, request)
					require.True(t, changed)
					require.Equal(t, display.after, operation_setting.GetQuotaDisplayType())
					require.Equal(t, display.nextQuotaPerUnit, common.QuotaPerUnit)
					var orders []model.TopUp
					require.NoError(t, model.DB.Find(&orders).Error)
					if capacity == "exceeds_capacity" {
						assert.Contains(t, recorder.Body.String(), "Top-up quota limit exceeded")
						assert.Empty(t, orders)
						assert.Zero(t, externalRequests.Load())
						return
					}
					require.Len(t, orders, 1)
					order := orders[0]
					assert.InDelta(t, display.money, order.Money, 0.000001)
					assert.Equal(t, display.normalized, order.Amount)
					require.NotNil(t, order.CreditedQuota)
					assert.Equal(t, display.quota, *order.CreditedQuota)
					if provider == model.PaymentProviderWaffo {
						assert.Equal(t, common.TopUpStatusFailed, order.Status)
						assert.Zero(t, externalRequests.Load())
						return
					}
					if provider == model.PaymentProviderEpay {
						var response struct{ Data map[string]string }
						require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
						assert.Equal(t, fmt.Sprintf("%.2f", display.money), response.Data["money"])
					} else {
						assert.Equal(t, fmt.Sprintf("%.2f", display.money), checkoutAmount.Load())
						assert.Equal(t, order.TradeNo, checkoutExternalID.Load())
						assert.EqualValues(t, 2, externalRequests.Load())
					}
					for range 2 {
						callback := httptest.NewRecorder()
						router.ServeHTTP(callback, walletWebhookRequest(t, keys, provider, order.TradeNo, fmt.Sprintf("%.2f", display.money), true))
						assert.Equal(t, http.StatusOK, callback.Code)
					}
					var invitee, inviter model.User
					require.NoError(t, model.DB.First(&invitee, 902).Error)
					require.NoError(t, model.DB.First(&inviter, 901).Error)
					assert.Equal(t, common.MaxWalletQuota, invitee.Quota)
					assert.Equal(t, 7+display.quota/10, inviter.AffQuota)
					assert.Equal(t, 11+display.quota/10, inviter.AffHistoryQuota)
					var facts []model.ReferralRebate
					require.NoError(t, model.DB.Find(&facts).Error)
					require.Len(t, facts, 1)
					assert.EqualValues(t, display.quota, facts[0].CreditedQuota)
					assert.EqualValues(t, display.quota/10, facts[0].RewardQuota)
				})
			}
		}
	}
}

// A failed BeginTx happens before the subscription lookup can distinguish a
// wallet order. Legitimate wallet and subscription sources remain retryable
// until dispatch can resolve the order; unrelated sources retain their ACK.
func TestWalletStripeDispatchTransactionFailureRemainsRetryable(t *testing.T) {
	for _, eventType := range []string{"checkout.session.completed", "checkout.session.async_payment_succeeded"} {
		for _, source := range []struct {
			name, mode, paymentLink, account string
			wallet                           bool
		}{
			{name: "wallet", mode: "payment", wallet: true},
			{name: "subscription", mode: "subscription"},
			{name: "payment_link", mode: "payment", paymentLink: "plink_other"},
			{name: "connected_account", mode: "payment", account: "acct_other"},
		} {
			t.Run(eventType+"/"+source.name, func(t *testing.T) {
				router, keys := walletWebhookFixture(t)
				order := walletWebhookOrder(t, model.PaymentProviderStripe, "stripe-dispatch-outage")
				healthy := model.DB
				unavailable, err := gorm.Open(healthy.Dialector, &gorm.Config{})
				require.NoError(t, err)
				sqlDB, err := unavailable.DB()
				require.NoError(t, err)
				// Close only an independent pool owned by this test. The real
				// driver now fails BeginTx; the original fixture remains usable.
				require.NoError(t, sqlDB.Close())
				payload := map[string]any{
					"id": "evt_dispatch_outage", "object": "event", "type": eventType,
					"account": source.account,
					"data": map[string]any{"object": map[string]any{
						"mode": source.mode, "payment_link": source.paymentLink,
						"status": "complete", "payment_status": "paid",
						"id": "cs_" + order.TradeNo, "customer": "cus_fixture",
						"currency": "usd", "amount_total": 10000,
					}},
				}
				model.DB = unavailable
				t.Cleanup(func() { model.DB = healthy })
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, payload))
				model.DB = healthy
				wantStatus := http.StatusOK
				if source.wallet || source.mode == "subscription" {
					wantStatus = http.StatusInternalServerError
				}
				assert.Equal(t, wantStatus, recorder.Code)
				require.NoError(t, model.DB.First(order, order.Id).Error)
				assert.Equal(t, common.TopUpStatusPending, order.Status)
				assert.Zero(t, order.CompleteTime)
				var user, inviter model.User
				require.NoError(t, model.DB.First(&user, 902).Error)
				require.NoError(t, model.DB.First(&inviter, 901).Error)
				assert.Equal(t, -10, user.Quota)
				assert.Equal(t, 7, inviter.AffQuota)
				assert.Equal(t, 11, inviter.AffHistoryQuota)
				var facts int64
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
				assert.Zero(t, facts)

				for range 2 {
					recorder = httptest.NewRecorder()
					router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, payload))
					require.Equal(t, http.StatusOK, recorder.Code)
				}
				require.NoError(t, model.DB.First(order, order.Id).Error)
				require.NoError(t, model.DB.First(&user, 902).Error)
				require.NoError(t, model.DB.First(&inviter, 901).Error)
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
				if source.wallet {
					assert.Equal(t, common.TopUpStatusSuccess, order.Status)
					assert.Positive(t, order.CompleteTime)
					assert.Equal(t, 990, user.Quota)
					assert.Equal(t, 107, inviter.AffQuota)
					assert.Equal(t, 111, inviter.AffHistoryQuota)
					assert.EqualValues(t, 1, facts)
				} else {
					assert.Equal(t, common.TopUpStatusPending, order.Status)
					assert.Zero(t, order.CompleteTime)
					assert.Equal(t, -10, user.Quota)
					assert.Equal(t, 7, inviter.AffQuota)
					assert.Equal(t, 11, inviter.AffHistoryQuota)
					assert.Zero(t, facts)
				}
			})
		}
	}
}

func TestWalletSharedSubscriptionCallbacksPreserveRetryableFailures(t *testing.T) {
	for _, source := range []struct {
		name, provider, eventType string
		faults                    []string
	}{
		{"stripe_completed", model.PaymentProviderStripe, "checkout.session.completed", []string{"begin", "lookup", "order_write", "commit_reply_lost", "wrong_provider", "invalid_status", "purchase_limit"}},
		{"stripe_async", model.PaymentProviderStripe, "checkout.session.async_payment_succeeded", []string{"begin", "lookup", "order_write", "commit_reply_lost"}},
		{"stripe_expired", model.PaymentProviderStripe, "checkout.session.expired", []string{"begin", "lookup", "order_write", "commit_reply_lost"}},
		{"creem_paid", model.PaymentProviderCreem, "checkout.completed", []string{"lookup"}},
		{"pancake_paid", model.PaymentProviderWaffoPancake, "order.completed", []string{"locked_lookup"}},
	} {
		for _, fault := range source.faults {
			t.Run(source.name+"/"+fault, func(t *testing.T) {
				router, keys := walletWebhookFixture(t)
				healthy := model.DB
				sqlDB, err := healthy.DB()
				require.NoError(t, err)
				sqlDB.SetMaxOpenConns(2)
				require.NoError(t, healthy.AutoMigrate(&model.SubscriptionPlan{}, &model.UserSubscription{}))
				plan := model.SubscriptionPlan{Id: 906, Title: "Subscription callback recovery fixture", PriceAmount: 100, Enabled: true, DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1}
				businessRejection := fault == "wrong_provider" || fault == "invalid_status" || fault == "purchase_limit"
				if fault == "purchase_limit" {
					plan.MaxPurchasePerUser = 1
					require.NoError(t, healthy.Create(&model.UserSubscription{UserId: 902, PlanId: plan.Id, Status: "active", Source: "order"}).Error)
				}
				require.NoError(t, healthy.Create(&plan).Error)
				model.InvalidateSubscriptionPlanCache(plan.Id)
				t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(plan.Id) })
				order := model.SubscriptionOrder{UserId: 902, PlanId: plan.Id, Money: 100, TradeNo: "subscription-original-event", PaymentMethod: source.provider, PaymentProvider: source.provider, Status: common.TopUpStatusPending}
				if source.provider == model.PaymentProviderWaffoPancake {
					order.TradeNo = "WAFFO_PANCAKE_SUB-original-event"
				} else if source.provider == model.PaymentProviderStripe {
					order.TradeNo = stripeTradeNo("cs_subscription_original")
				}
				if fault == "wrong_provider" {
					order.PaymentProvider, order.PaymentMethod = model.PaymentProviderCreem, model.PaymentMethodCreem
				} else if fault == "invalid_status" {
					order.Status = common.TopUpStatusFailed
				}
				require.NoError(t, order.Insert())
				initialStatus := order.Status
				object := map[string]any{"id": "cs_subscription_original", "object": "checkout.session", "mode": "subscription", "payment_link": nil, "status": "complete", "payment_status": "paid", "client_reference_id": order.TradeNo, "amount_total": 10000, "currency": "usd"}
				if source.eventType == "checkout.session.expired" {
					object["status"], object["payment_status"] = "expired", "unpaid"
				}
				payload := map[string]any{"id": "evt_subscription_original", "object": "event", "type": source.eventType, "data": map[string]any{"object": object}}
				if source.provider == model.PaymentProviderCreem {
					payload = map[string]any{"id": "evt_subscription_original", "eventType": source.eventType, "object": map[string]any{"request_id": order.TradeNo, "order": map[string]any{"id": "ord_subscription_original", "amount": 10000, "status": "paid", "type": "recurring", "currency": "USD"}}}
				} else if source.provider == model.PaymentProviderWaffoPancake {
					payload = map[string]any{"id": "evt_subscription_original", "eventType": source.eventType, "mode": "test", "storeId": "store_fixture", "data": map[string]any{"orderId": "ORD_fixture", "orderMerchantExternalId": order.TradeNo, "merchantProvidedBuyerIdentity": "new-api-user-902", "amount": "100.00", "currency": "USD"}}
				}
				original := signedWalletWebhookRequest(t, keys, source.provider, payload)
				body, err := io.ReadAll(original.Body)
				require.NoError(t, err)
				injected, subscriptionReads := false, 0
				const callbackName = "test:subscription_callback_failure"
				processor := healthy.Callback().Query()
				anchor := "gorm:query"
				if fault == "order_write" {
					processor, anchor = healthy.Callback().Update(), "gorm:update"
				}
				if fault == "lookup" || fault == "locked_lookup" || fault == "order_write" {
					require.NoError(t, processor.Before(anchor).Register(callbackName, func(tx *gorm.DB) {
						if injected || tx.Statement.Table != "subscription_orders" {
							return
						}
						subscriptionReads++
						if fault == "locked_lookup" && subscriptionReads == 1 {
							return // The Pancake resolver succeeds before the locked read fails.
						}
						injected = true
						cause := errors.New("isolated subscription database failure")
						if source.provider == model.PaymentProviderStripe {
							// The production DB translator wraps a public message
							// alongside the original, retryable cause.
							cause = errors.Join(common.NewMessage("Database error, please contact the administrator"), cause)
						}
						tx.AddError(cause)
					}))
					t.Cleanup(func() { assert.NoError(t, processor.Remove(callbackName)) })
				} else if fault == "begin" {
					unavailable, err := gorm.Open(healthy.Dialector, &gorm.Config{})
					require.NoError(t, err)
					closedPool, err := unavailable.DB()
					require.NoError(t, err)
					require.NoError(t, closedPool.Close())
					model.DB = unavailable // The real SQL driver rejects BeginTx.
				} else if fault == "commit_reply_lost" {
					wrapped := healthy.Session(&gorm.Session{NewDB: true})
					wrapped.Statement = &gorm.Statement{DB: wrapped, Context: t.Context(), ConnPool: walletSettlementCommitPool{ConnPool: healthy.Statement.ConnPool, orderTable: "subscription_orders", afterSettlement: func() error {
						injected = true
						return errors.New("isolated committed subscription acknowledgement lost")
					}}}
					model.DB = wrapped
				}
				t.Cleanup(func() { model.DB = healthy })
				for attempt := range 3 {
					request := original.Clone(t.Context())
					request.Body = io.NopCloser(bytes.NewReader(body))
					response := httptest.NewRecorder()
					router.ServeHTTP(response, request)
					model.DB = healthy
					wantHTTP := http.StatusOK
					if attempt == 0 && !businessRejection {
						wantHTTP = http.StatusInternalServerError
						if fault != "begin" {
							require.True(t, injected, "the real subscription transaction must reach the fault boundary")
						}
					}
					assert.Equal(t, wantHTTP, response.Code, response.Body.String())
					assert.NotContains(t, response.Body.String(), "isolated")
					require.NoError(t, healthy.First(&order, order.Id).Error)
					var subscriptions, topups, rebates int64
					require.NoError(t, healthy.Model(&model.UserSubscription{}).Count(&subscriptions).Error)
					require.NoError(t, healthy.Model(&model.TopUp{}).Count(&topups).Error)
					require.NoError(t, healthy.Model(&model.ReferralRebate{}).Count(&rebates).Error)
					settled := !businessRejection && (attempt > 0 || fault == "commit_reply_lost")
					wantStatus, wantSubscriptions, wantTopups := initialStatus, int64(0), int64(0)
					if fault == "purchase_limit" {
						wantSubscriptions = 1
					}
					if settled {
						wantStatus, wantSubscriptions, wantTopups = common.TopUpStatusSuccess, 1, 1
						if source.eventType == "checkout.session.expired" {
							wantStatus, wantSubscriptions, wantTopups = common.TopUpStatusExpired, 0, 0
						}
						assert.Positive(t, order.CompleteTime)
					} else {
						assert.Zero(t, order.CompleteTime)
					}
					assert.Equal(t, wantStatus, order.Status)
					assert.Equal(t, wantSubscriptions, subscriptions)
					assert.Equal(t, wantTopups, topups)
					assert.Zero(t, rebates)
					var buyer, inviter model.User
					require.NoError(t, healthy.First(&buyer, 902).Error)
					require.NoError(t, healthy.First(&inviter, 901).Error)
					assert.Equal(t, -10, buyer.Quota)
					assert.Zero(t, inviter.Quota)
					assert.Equal(t, 7, inviter.AffQuota)
					assert.Equal(t, 11, inviter.AffHistoryQuota)
				}
			})
		}
	}
}

func TestWalletTerminalNotificationsRetryDatabaseFailures(t *testing.T) {
	for _, tc := range []struct {
		name, provider, eventType, wantStatus string
		faults                                []string
	}{
		{"stripe_expired", model.PaymentProviderStripe, "checkout.session.expired", common.TopUpStatusExpired, []string{"subscription_lookup", "order_lookup", "order_update"}},
		{"stripe_async_failed", model.PaymentProviderStripe, "checkout.session.async_payment_failed", common.TopUpStatusFailed, []string{"order_lookup", "order_update"}},
		{"waffo_closed", model.PaymentProviderWaffo, "PAYMENT_NOTIFICATION", common.TopUpStatusFailed, []string{"order_lookup", "order_update"}},
	} {
		for _, fault := range tc.faults {
			t.Run(tc.name+"/"+fault, func(t *testing.T) {
				router, keys := walletWebhookFixture(t)
				order := walletWebhookOrder(t, tc.provider, "terminal-retry")
				payload := map[string]any{"id": "evt_terminal", "object": "event", "type": tc.eventType, "data": map[string]any{"object": map[string]any{"mode": "payment", "status": "complete", "payment_status": "unpaid", "payment_link": nil, "id": "cs_" + order.TradeNo}}}
				if tc.name == "stripe_expired" {
					payload["data"].(map[string]any)["object"].(map[string]any)["status"] = "expired"
				}
				if tc.provider == model.PaymentProviderWaffo {
					payload = map[string]any{"eventType": tc.eventType, "result": map[string]any{"merchantOrderId": order.TradeNo, "orderStatus": "ORDER_CLOSE"}}
				}
				faultTable := "top_ups"
				if fault == "subscription_lookup" {
					faultTable = "subscription_orders"
				}
				callback := func(tx *gorm.DB) {
					if tx.Statement.Table == faultTable {
						tx.AddError(errors.New("injected terminal notification database outage"))
					}
				}
				const callbackName = "test:terminal_notification_outage"
				processor := model.DB.Callback().Query()
				callbackAnchor := "gorm:query"
				if fault == "order_update" {
					processor = model.DB.Callback().Update()
					callbackAnchor = "gorm:update"
				}
				require.NoError(t, processor.Before(callbackAnchor).Register(callbackName, callback))
				t.Cleanup(func() { assert.NoError(t, processor.Remove(callbackName)) })
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, tc.provider, payload))
				if tc.provider == model.PaymentProviderWaffo {
					assert.Equal(t, http.StatusOK, recorder.Code)
					assert.JSONEq(t, "{\"message\":\"failed\"}", recorder.Body.String())
					assert.True(t, waffoutils.Verify(recorder.Body.String(), recorder.Header().Get("X-SIGNATURE"), keys.PublicKey))
				} else {
					assert.Equal(t, http.StatusInternalServerError, recorder.Code)
				}
				require.NoError(t, processor.Remove(callbackName))
				require.NoError(t, model.DB.First(&order, order.Id).Error)
				assert.Equal(t, common.TopUpStatusPending, order.Status)
				require.NotNil(t, order.CreditedQuota)
				assert.Equal(t, 1000, *order.CreditedQuota)
				assert.Zero(t, order.CompleteTime)
				for range 2 {
					recorder = httptest.NewRecorder()
					router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, tc.provider, payload))
					assert.Equal(t, http.StatusOK, recorder.Code)
					if tc.provider == model.PaymentProviderWaffo {
						assert.JSONEq(t, "{\"message\":\"success\"}", recorder.Body.String())
					}
				}
				require.NoError(t, model.DB.First(&order, order.Id).Error)
				assert.Equal(t, tc.wantStatus, order.Status)
				assert.Zero(t, order.CompleteTime)
				assert.ErrorContains(t, model.ManualCompleteTopUp(order.TradeNo, "127.0.0.1", model.TopUpSettlementOperator{ID: 999, Username: "manual_fixture_admin", Role: common.RoleAdminUser, AuthMethod: "session", RequestID: "manual-fixture-request"}), "Order is not pending payment and cannot be completed")
				var user model.User
				require.NoError(t, model.DB.First(&user, 902).Error)
				assert.Equal(t, -10, user.Quota)
				var facts int64
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
				assert.Zero(t, facts)
			})
		}
	}
}

func TestWalletTerminalNotificationsAcknowledgeUnrelatedAndFinalOrders(t *testing.T) {
	for _, tc := range []struct {
		name, provider, eventType string
	}{
		{"stripe_expired", model.PaymentProviderStripe, "checkout.session.expired"},
		{"stripe_async_failed", model.PaymentProviderStripe, "checkout.session.async_payment_failed"},
		{"waffo_closed", model.PaymentProviderWaffo, "PAYMENT_NOTIFICATION"},
	} {
		for _, state := range []string{"unknown_order", "other_provider", "expired", "failed", "paid", "manually_completed"} {
			t.Run(tc.name+"/"+state, func(t *testing.T) {
				router, keys := walletWebhookFixture(t)
				provider := tc.provider
				if state == "other_provider" {
					provider = model.PaymentProviderCreem
				}
				order := walletWebhookOrder(t, provider, "terminal-ack")
				wantQuota, wantFacts := -10, int64(0)
				switch state {
				case "expired":
					require.NoError(t, model.UpdatePendingTopUpStatus(order.TradeNo, provider, common.TopUpStatusExpired))
				case "failed":
					require.NoError(t, model.UpdatePendingTopUpStatus(order.TradeNo, provider, common.TopUpStatusFailed))
				case "paid":
					recorder := httptest.NewRecorder()
					router.ServeHTTP(recorder, walletWebhookRequest(t, keys, provider, order.TradeNo, "9000", true))
					require.Equal(t, http.StatusOK, recorder.Code)
					wantQuota, wantFacts = 990, 1
				case "manually_completed":
					require.NoError(t, model.ManualCompleteTopUp(order.TradeNo, "127.0.0.1", model.TopUpSettlementOperator{ID: 999, Username: "manual_fixture_admin", Role: common.RoleAdminUser, AuthMethod: "session", RequestID: "manual-fixture-request"}))
					wantQuota, wantFacts = 990, 1
				}
				require.NoError(t, model.DB.First(order, order.Id).Error)
				before := *order
				tradeNo := order.TradeNo
				if state == "unknown_order" {
					tradeNo = "absent-terminal-order"
				}
				payload := map[string]any{"id": "evt_terminal_ack", "object": "event", "type": tc.eventType, "data": map[string]any{"object": map[string]any{"mode": "payment", "status": "complete", "payment_status": "unpaid", "payment_link": nil, "id": "cs_" + tradeNo}}}
				if tc.name == "stripe_expired" {
					payload["data"].(map[string]any)["object"].(map[string]any)["status"] = "expired"
				}
				if tc.provider == model.PaymentProviderWaffo {
					payload = map[string]any{"eventType": tc.eventType, "result": map[string]any{"merchantOrderId": tradeNo, "orderStatus": "ORDER_CLOSE"}}
				}
				for range 2 {
					recorder := httptest.NewRecorder()
					router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, tc.provider, payload))
					assert.Equal(t, http.StatusOK, recorder.Code)
					if tc.provider == model.PaymentProviderWaffo {
						assert.JSONEq(t, "{\"message\":\"success\"}", recorder.Body.String())
						assert.True(t, waffoutils.Verify(recorder.Body.String(), recorder.Header().Get("X-SIGNATURE"), keys.PublicKey))
					}
				}
				require.NoError(t, model.DB.First(order, order.Id).Error)
				assert.Equal(t, before, *order)
				var user model.User
				require.NoError(t, model.DB.First(&user, 902).Error)
				assert.Equal(t, wantQuota, user.Quota)
				var facts int64
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
				assert.Equal(t, wantFacts, facts)
			})
		}
	}
}

func TestWalletExpirySharedHelperPreservesSubscriptionCallers(t *testing.T) {
	for _, caller := range []string{"stripe_subscription", "epay_checkout_rejection"} {
		for _, fault := range []string{"none", "lookup", "update"} {
			t.Run(caller+"/"+fault, func(t *testing.T) {
				router, keys := walletWebhookFixture(t)
				if caller == "stripe_subscription" {
					order := model.SubscriptionOrder{UserId: 902, PlanId: 904, TradeNo: stripeTradeNo("cs_subscription_expiry"), PaymentProvider: model.PaymentProviderStripe, PaymentMethod: model.PaymentMethodStripe, Status: common.TopUpStatusPending}
					require.NoError(t, model.DB.Create(&order).Error)
				} else {
					require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}))
					// The payment SDK rejects ambiguous signed parameters. This
					// exercises the existing local checkout-failure expiry branch.
					plan := model.SubscriptionPlan{Id: 904, Title: "Plan&out_trade_no=other", PriceAmount: 100, Enabled: true}
					require.NoError(t, model.DB.Create(&plan).Error)
					model.InvalidateSubscriptionPlanCache(plan.Id)
					t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(plan.Id) })
					router.POST("/subscription-checkout", func(c *gin.Context) { c.Set("id", 902) }, SubscriptionRequestEpay)
				}
				const callbackName = "test:shared_subscription_expiry_outage"
				processor := model.DB.Callback().Query()
				callbackAnchor := "gorm:query"
				if fault == "update" {
					processor = model.DB.Callback().Update()
					callbackAnchor = "gorm:update"
				}
				faultCount := 0
				if fault != "none" {
					require.NoError(t, processor.Before(callbackAnchor).Register(callbackName, func(tx *gorm.DB) {
						if tx.Statement.Table == "subscription_orders" {
							faultCount++
							tx.AddError(errors.New("injected shared subscription expiry outage"))
						}
					}))
				}
				recorder := httptest.NewRecorder()
				if caller == "stripe_subscription" {
					payload := map[string]any{"id": "evt_subscription_expiry", "object": "event", "type": "checkout.session.expired", "data": map[string]any{"object": map[string]any{"mode": "subscription", "status": "expired", "payment_status": "unpaid", "id": "cs_subscription_expiry"}}}
					router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, model.PaymentProviderStripe, payload))
					assert.Empty(t, recorder.Body.String())
				} else {
					request := httptest.NewRequest(http.MethodPost, "/subscription-checkout", strings.NewReader("{\"plan_id\":904,\"payment_method\":\"alipay\"}"))
					request.Header.Set("Content-Type", "application/json")
					router.ServeHTTP(recorder, request)
					assert.Contains(t, recorder.Body.String(), "Failed to start payment")
				}
				wantHTTP := http.StatusOK
				if caller == "stripe_subscription" && fault != "none" {
					wantHTTP = http.StatusInternalServerError
				}
				assert.Equal(t, wantHTTP, recorder.Code)
				if fault != "none" {
					require.NoError(t, processor.Remove(callbackName))
					assert.Positive(t, faultCount)
				}
				var orders []model.SubscriptionOrder
				require.NoError(t, model.DB.Find(&orders).Error)
				require.Len(t, orders, 1)
				if fault == "none" {
					assert.Equal(t, common.TopUpStatusExpired, orders[0].Status)
					assert.Positive(t, orders[0].CompleteTime)
				} else {
					assert.Equal(t, common.TopUpStatusPending, orders[0].Status)
					assert.Zero(t, orders[0].CompleteTime)
				}
				var topUps, rebates int64
				require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&topUps).Error)
				assert.Zero(t, topUps)
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
				assert.Zero(t, rebates)
				var user model.User
				require.NoError(t, model.DB.First(&user, 902).Error)
				assert.Equal(t, -10, user.Quota)
			})
		}
	}
}

type walletWebhookCredentialChangeReader struct {
	io.Reader
	beforeRead func()
}

func (reader *walletWebhookCredentialChangeReader) Read(p []byte) (int, error) {
	if reader.beforeRead != nil {
		change := reader.beforeRead
		reader.beforeRead = nil
		change()
	}
	return reader.Reader.Read(p)
}

func TestWalletWebhookCredentialRemovalDuringBodyRead(t *testing.T) {
	for _, tc := range []struct {
		name, provider, option string
		handler                gin.HandlerFunc
		creemTestMode          bool
	}{
		{"stripe", model.PaymentProviderStripe, "StripeWebhookSecret", StripeWebhook, false},
		{"creem_production", model.PaymentProviderCreem, "CreemWebhookSecret", CreemWebhook, false},
		{"creem_test", model.PaymentProviderCreem, "CreemWebhookSecret", CreemWebhook, true},
		{"epay", model.PaymentProviderEpay, "EpayKey", EpayNotify, false},
		{"waffo", model.PaymentProviderWaffo, "WaffoPublicCert", WaffoWebhook, false},
		{"waffo_pancake", model.PaymentProviderWaffoPancake, "WaffoPancakeMerchantID", WaffoPancakeWebhook, false},
	} {
		for _, surface := range []string{"handler_only", "default_512kb", "disabled_body_limit"} {
			for _, removed := range []string{"", "   "} {
				label := "empty"
				if removed != "" {
					label = "whitespace"
				}
				t.Run(tc.name+"/"+surface+"/"+label, func(t *testing.T) {
					_, keys := walletWebhookFixture(t)
					setting.CreemTestMode = tc.creemTestMode
					order := walletWebhookOrder(t, tc.provider, "credential-transition")
					request := walletWebhookRequest(t, keys, tc.provider, order.TradeNo, "9000", true)
					body, err := io.ReadAll(request.Body)
					require.NoError(t, err)
					switch tc.provider {
					case model.PaymentProviderStripe:
						signed := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{Payload: body, Secret: removed})
						request.Header.Set("Stripe-Signature", signed.Header)
					case model.PaymentProviderCreem:
						request.Header.Set(CreemSignatureHeader, generateCreemSignature(string(body), removed))
					case model.PaymentProviderEpay:
						params, err := url.ParseQuery(string(body))
						require.NoError(t, err)
						var signed []string
						for _, key := range []string{"money", "name", "out_trade_no", "pid", "trade_status", "type"} {
							signed = append(signed, key+"="+params.Get(key))
						}
						params.Set("sign", epay.MD5String(strings.Join(signed, "&"), removed))
						body = []byte(params.Encode())
					case model.PaymentProviderWaffo:
						request.Header.Set("X-SIGNATURE", "invalid")
					case model.PaymentProviderWaffoPancake:
						request.Header.Set("X-Waffo-Signature", "t=1,v1=invalid")
					}
					common.OptionMapRWMutex.Lock()
					optionsWereNil := common.OptionMap == nil
					if optionsWereNil {
						common.OptionMap = make(map[string]string)
					}
					oldOption, existed := common.OptionMap[tc.option]
					common.OptionMapRWMutex.Unlock()
					t.Cleanup(func() {
						common.OptionMapRWMutex.Lock()
						defer common.OptionMapRWMutex.Unlock()
						if optionsWereNil {
							common.OptionMap = nil
						} else if existed {
							common.OptionMap[tc.option] = oldOption
						} else {
							delete(common.OptionMap, tc.option)
						}
					})
					request.Body = io.NopCloser(&walletWebhookCredentialChangeReader{Reader: bytes.NewReader(body), beforeRead: func() {
						// Deterministically run the real runtime option setter at the
						// first read; default middleware reads before the handler gate.
						require.NoError(t, model.UpdateOption(tc.option, removed))
					}})
					request.ContentLength = int64(len(body))
					oldLimit := constant.AnonymousRequestBodyLimitKB
					t.Cleanup(func() { constant.AnonymousRequestBodyLimitKB = oldLimit })
					constant.AnonymousRequestBodyLimitKB = 0
					router := gin.New()
					path := "/" + tc.provider
					if tc.provider == model.PaymentProviderWaffoPancake {
						path += "/:env"
					}
					if surface == "handler_only" {
						router.POST(path, tc.handler)
					} else {
						if surface == "default_512kb" {
							constant.AnonymousRequestBodyLimitKB = 512
						}
						router.POST(path, middleware.AnonymousRequestBodyLimit(), tc.handler)
					}
					recorder := httptest.NewRecorder()
					router.ServeHTTP(recorder, request)
					if tc.provider == model.PaymentProviderEpay {
						assert.Equal(t, "fail", recorder.Body.String())
					} else {
						assert.GreaterOrEqual(t, recorder.Code, http.StatusBadRequest)
					}
					var user, inviter model.User
					require.NoError(t, model.DB.First(&user, 902).Error)
					require.NoError(t, model.DB.First(&inviter, 901).Error)
					assert.Equal(t, -10, user.Quota)
					assert.Equal(t, 7, inviter.AffQuota)
					assert.Equal(t, 11, inviter.AffHistoryQuota)
					require.NoError(t, model.DB.First(order, order.Id).Error)
					assert.Equal(t, common.TopUpStatusPending, order.Status)
					assert.Zero(t, order.CompleteTime)
					require.NotNil(t, order.CreditedQuota)
					assert.Equal(t, 1000, *order.CreditedQuota)
					var facts int64
					require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
					assert.Zero(t, facts)
					t.Logf("surface=%s limit_kb=%d HTTP=%d quota=%d order_status=%s referral_facts=%d", surface, constant.AnonymousRequestBodyLimitKB, recorder.Code, user.Quota, order.Status, facts)
				})
			}
		}
	}
}

func stripeCheckoutFixtureLink(marker string) (string, error) {
	common.OptionMapRWMutex.RLock()
	config := stripeCheckoutConfigLocked()
	common.OptionMapRWMutex.RUnlock()
	checkout, err := config.createTopUpSession(marker, "", "", 1, "https://fixture.invalid/success", "https://fixture.invalid/cancel")
	if err != nil {
		return "", err
	}
	return checkout.URL, nil
}

func TestWalletStripeConcurrentCheckoutsKeepClientCredentialsIsolated(t *testing.T) {
	originalBackend, originalKey := stripe.GetBackend(stripe.APIBackend), stripe.Key
	originalSecret, originalPriceID := setting.StripeApiSecret, setting.StripePriceId
	t.Cleanup(func() {
		stripe.SetBackend(stripe.APIBackend, originalBackend)
		stripe.Key = originalKey
		setting.StripeApiSecret, setting.StripePriceId = originalSecret, originalPriceID
	})
	setting.StripeApiSecret = "sk_test_wallet_checkout"
	setting.StripePriceId = "price_wallet_checkout"
	stripe.Key = "sk_test_unrelated_client"
	seen := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		seen <- request.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"id\":\"cs_client_fixture\",\"url\":\"https://checkout.stripe.test/wallet\"}"))
	}))
	defer server.Close()
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(server.URL), HTTPClient: server.Client(), MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false)}))
	type checkoutResult struct {
		url string
		err error
	}
	start := make(chan struct{})
	results := make(chan checkoutResult, 2)
	for i := range 2 {
		go func() {
			<-start
			checkoutURL, err := stripeCheckoutFixtureLink(fmt.Sprintf("concurrent-wallet-%d", i))
			results <- checkoutResult{url: checkoutURL, err: err}
		}()
	}
	close(start)
	completed := []checkoutResult{<-results, <-results}
	for _, result := range completed {
		require.NoError(t, result.err)
		assert.Equal(t, "https://checkout.stripe.test/wallet", result.url)
		assert.Equal(t, "Bearer "+setting.StripeApiSecret, <-seen)
	}
	assert.Equal(t, "sk_test_unrelated_client", stripe.Key)
}

func TestWalletTopUpQueriesRejectCancelledAndInvalidPagination(t *testing.T) {
	router, _ := walletWebhookFixture(t)
	walletWebhookOrder(t, model.PaymentProviderStripe, "query-owned-1")
	walletWebhookOrder(t, model.PaymentProviderStripe, "query-owned-2")
	other := &model.TopUp{UserId: 901, Amount: 100, Money: 100, TradeNo: "query-other-1", PaymentMethod: model.PaymentMethodStripe, PaymentProvider: model.PaymentProviderStripe, Status: common.TopUpStatusPending}
	require.NoError(t, other.Insert())
	router.GET("/history/user", func(c *gin.Context) { c.Set("id", 902) }, GetUserTopUps)
	router.GET("/history/admin", GetAllTopUps)
	for _, route := range []struct {
		name, path, keyword, wantTrade string
		wantTotal                      int
	}{
		{"user", "/history/user", "", "query-owned-1", 2},
		{"user_search", "/history/user", "query%", "query-owned-1", 2},
		{"admin", "/history/admin", "", "query-owned-2", 3},
		{"admin_search", "/history/admin", "query-owned%", "query-owned-1", 2},
	} {
		t.Run(route.name, func(t *testing.T) {
			for _, query := range []string{"p=-1&page_size=1", "p=1&page_size=-1", "p=1&ps=-1", "p=1&size=-1", "p=2147483649&page_size=100", "p=9223372036854775807&page_size=100", "cancel_before_request", "cancel_after_count"} {
				t.Run(query, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					if query == "cancel_before_request" {
						cancel()
					}
					if query == "cancel_after_count" {
						require.NoError(t, model.DB.Callback().Query().After("gorm:query").Register("test:topup_cancel_after_count", func(tx *gorm.DB) {
							if tx.Statement.Table == "top_ups" && strings.Contains(strings.ToLower(tx.Statement.SQL.String()), "count(") {
								cancel()
							}
						}))
						defer func() { require.NoError(t, model.DB.Callback().Query().Remove("test:topup_cancel_after_count")) }()
					}
					request := httptest.NewRequest(http.MethodGet, route.path+"?"+query+"&keyword="+url.QueryEscape(route.keyword), nil).WithContext(ctx)
					recorder := httptest.NewRecorder()
					router.ServeHTTP(recorder, request)
					var response struct{ Success bool }
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
					assert.False(t, response.Success, recorder.Body.String())
					assert.NotContains(t, recorder.Body.String(), "query-owned-")
					assert.NotContains(t, recorder.Body.String(), "query-other-")
				})
			}
			// A subsequent request must still use the connection successfully;
			// aliases retain ordinary pagination, search and user isolation.
			for _, sizeName := range []string{"page_size", "ps", "size"} {
				recorder := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodGet, route.path+"?p=2&"+sizeName+"=1&keyword="+url.QueryEscape(route.keyword), nil)
				router.ServeHTTP(recorder, request)
				var response struct {
					Success bool
					Data    struct {
						Total int
						Items []model.TopUp
					}
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
				require.True(t, response.Success, recorder.Body.String())
				assert.Equal(t, route.wantTotal, response.Data.Total)
				require.Len(t, response.Data.Items, 1)
				assert.Equal(t, route.wantTrade, response.Data.Items[0].TradeNo)
				if strings.HasPrefix(route.name, "user") {
					assert.Equal(t, 902, response.Data.Items[0].UserId)
				}
			}
		})
	}
}

func TestWalletTopUpQueriesPropagatePanics(t *testing.T) {
	router, _ := walletWebhookFixture(t)
	order := walletWebhookOrder(t, model.PaymentProviderStripe, "panic-history-order")
	router.GET("/history/user", middleware.PanicRecover(), func(c *gin.Context) { c.Set("id", 902) }, GetUserTopUps)
	router.GET("/history/admin", middleware.PanicRecover(), GetAllTopUps)
	var recoveryLog bytes.Buffer
	previousWriter := common.ErrorLogWriter
	common.ErrorLogWriter = &recoveryLog
	t.Cleanup(func() { common.ErrorLogWriter = previousWriter })
	for _, path := range []string{"/history/user", "/history/admin", "/history/user?keyword=panic-history-order", "/history/admin?keyword=panic-history-order"} {
		for _, stage := range []string{"count", "rows"} {
			t.Run(path+"/"+stage, func(t *testing.T) {
				recoveryLog.Reset()
				injected := false
				require.NoError(t, model.DB.Callback().Query().After("gorm:query").Register("test:topup_history_panic", func(tx *gorm.DB) {
					countQuery := strings.Contains(strings.ToLower(tx.Statement.SQL.String()), "count(")
					if !injected && tx.Statement.Table == "top_ups" && countQuery == (stage == "count") {
						injected = true
						panic("isolated-query-panic-sensitive-value")
					}
				}))
				defer func() { require.NoError(t, model.DB.Callback().Query().Remove("test:topup_history_panic")) }()
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
				require.True(t, injected, "the actual count or row query must reach the fault boundary")
				assert.Equal(t, http.StatusInternalServerError, recorder.Code)
				var response struct{ Success bool }
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
				assert.False(t, response.Success, "a rolled-back incomplete query must not be a successful empty or partial history")
				assert.NotContains(t, recorder.Body.String(), order.TradeNo)
				assert.NotContains(t, recorder.Body.String(), "isolated-query-panic-sensitive-value")
				require.NotEmpty(t, recorder.Header().Get(common.RequestIdKey))
				assert.Contains(t, recoveryLog.String(), recorder.Header().Get(common.RequestIdKey))
				assert.Contains(t, recoveryLog.String(), "panic_type=string")
				assert.NotContains(t, recoveryLog.String(), "isolated-query-panic-sensitive-value")

				// The real one-connection pool must be released by rollback. A
				// subsequent request reads the original order and exact total.
				next := httptest.NewRecorder()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				router.ServeHTTP(next, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
				var history struct {
					Success bool
					Data    struct {
						Total int
						Items []model.TopUp
					}
				}
				require.NoError(t, common.Unmarshal(next.Body.Bytes(), &history))
				require.True(t, history.Success, next.Body.String())
				assert.Equal(t, 1, history.Data.Total)
				require.Len(t, history.Data.Items, 1)
				assert.Equal(t, order.TradeNo, history.Data.Items[0].TradeNo)
				assert.Equal(t, common.TopUpStatusPending, history.Data.Items[0].Status)
			})
		}
	}
	var invitee, inviter model.User
	require.NoError(t, model.DB.First(&invitee, 902).Error)
	require.NoError(t, model.DB.First(&inviter, 901).Error)
	assert.Equal(t, -10, invitee.Quota)
	assert.Equal(t, 7, inviter.AffQuota)
	assert.Equal(t, 11, inviter.AffHistoryQuota)
	var rebateCount int64
	require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebateCount).Error)
	assert.Zero(t, rebateCount)
}

// Fail only the post-commit Redis finalization command before it reaches Redis.
// Capture/fencing, SQL commits, retries and the eventual Lua execution stay real.
type walletFinishFailureHook struct {
	fail    atomic.Bool
	blocked atomic.Int32
}

func (hook *walletFinishFailureHook) BeforeProcess(ctx context.Context, cmd redis.Cmder) (context.Context, error) {
	if hook.fail.Load() && cmd.Name() == "eval" && len(cmd.Args()) > 1 {
		if script, ok := cmd.Args()[1].(string); ok && strings.Contains(script, "local marker = redis.call(") {
			hook.blocked.Add(1)
			return ctx, errors.New("isolated post-commit Redis command not executed")
		}
	}
	return ctx, nil
}

func (*walletFinishFailureHook) AfterProcess(context.Context, redis.Cmder) error { return nil }
func (*walletFinishFailureHook) BeforeProcessPipeline(ctx context.Context, _ []redis.Cmder) (context.Context, error) {
	return ctx, nil
}
func (*walletFinishFailureHook) AfterProcessPipeline(context.Context, []redis.Cmder) error {
	return nil
}

func TestWalletSettlementResponsibilityRespectsAuditVisibility(t *testing.T) {
	router, keys := walletWebhookFixture(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}, &model.CasbinRule{}, &model.AuthzRole{}))
	previousMaster := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() { common.IsMasterNode = previousMaster })
	require.NoError(t, authz.Init(model.DB))
	require.NoError(t, model.EnsureLegacyAccessTokenRetireAt(time.Now().Unix()))
	sessions := make(map[int]string)
	for _, user := range []model.User{
		{Id: 903, Username: "settlement_root_actor", Role: common.RoleRootUser},
		{Id: 904, Username: "settlement_admin_actor", Role: common.RoleAdminUser},
		{Id: 905, Username: "billing_only_viewer", Role: common.RoleAdminUser},
		{Id: 906, Username: "audit_granted_viewer", Role: common.RoleAdminUser},
		{Id: 907, Username: "root_viewer", Role: common.RoleRootUser},
	} {
		user.Status, user.AuthVersion, user.Group = common.UserStatusEnabled, 1, "default"
		user.AffCode = fmt.Sprintf("visibility-%d", user.Id)
		require.NoError(t, model.DB.Create(&user).Error)
		_, sessions[user.Id] = createAccessTokenTestSession(t, user.Id, fmt.Sprintf("settlement-visibility-%d", user.Id))
	}
	require.NoError(t, authz.SetUserPermissions(906, authz.PermissionsMap{authz.ResourceAudit: {authz.ActionRead: true}}))
	router.POST("/api/user/topup/complete", middleware.AdminAuth(), AdminCompleteTopUp)
	router.GET("/api/user/topup", middleware.AdminAuth(), GetAllTopUps)
	originals := make(map[string]*model.TopUpSettlementAudit)
	for _, actorID := range []int{903, 904} {
		order := walletWebhookOrder(t, model.PaymentProviderEpay, fmt.Sprintf("visibility-manual-%d", actorID))
		response := accessTokenRequest(router, http.MethodPost, "/api/user/topup/complete", sessions[actorID], "", fmt.Sprintf(`{"trade_no":%q}`, order.TradeNo))
		require.Contains(t, response.Body.String(), `"success":true`)
		require.NoError(t, model.DB.First(order, order.Id).Error)
		snapshot, err := order.GetSettlementAudit()
		require.NoError(t, err)
		require.NotNil(t, snapshot)
		require.NotNil(t, snapshot.Operator)
		originals[order.TradeNo] = snapshot
	}
	// Actor visibility uses the frozen role, even after the account is demoted.
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 903).Update("role", common.RoleAdminUser).Error)
	payment := walletWebhookOrder(t, model.PaymentProviderEpay, "visibility-payment")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, walletWebhookRequest(t, keys, model.PaymentProviderEpay, payment.TradeNo, "100", true))
	require.Equal(t, "success", response.Body.String())
	legacy := walletWebhookOrder(t, model.PaymentProviderEpay, "visibility-legacy")
	require.NoError(t, model.DB.Model(legacy).Update("status", common.TopUpStatusSuccess).Error)
	for _, scenario := range []struct {
		name              string
		viewer            int
		scopes            []string
		legacy            bool
		seeAdmin, seeRoot bool
	}{
		{name: "session_without_audit", viewer: 905},
		{name: "own_operator_without_audit", viewer: 904},
		{name: "session_with_audit", viewer: 906, seeAdmin: true},
		{name: "scoped_pat_without_audit_scope", viewer: 906, scopes: []string{"billing:read"}},
		{name: "scoped_pat_without_user_grant", viewer: 905, scopes: []string{"billing:read", "audit:read"}},
		{name: "scoped_pat_with_audit", viewer: 906, scopes: []string{"billing:read", "audit:read"}, seeAdmin: true},
		{name: "root_session", viewer: 907, seeAdmin: true, seeRoot: true},
		{name: "root_scoped_pat_without_audit_scope", viewer: 907, scopes: []string{"billing:read"}},
		{name: "root_scoped_pat_with_audit", viewer: 907, scopes: []string{"billing:read", "audit:read"}, seeAdmin: true, seeRoot: true},
		{name: "legacy_pat_with_audit", viewer: 906, legacy: true, seeAdmin: true},
		{name: "legacy_pat_without_user_grant", viewer: 905, legacy: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			credential := sessions[scenario.viewer]
			if scenario.scopes != nil {
				credential, _ = createScopedAccessToken(t, scenario.viewer, time.Now().Unix()+3600, scenario.scopes...)
			}
			if scenario.legacy {
				credential = fmt.Sprintf("legacy-visibility-%d", scenario.viewer)
				require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", scenario.viewer).Update("access_token", credential).Error)
			}
			for _, path := range []string{"/api/user/topup", "/api/user/topup?keyword=" + url.QueryEscape("visibility-%")} {
				response := accessTokenRequest(router, http.MethodGet, path, credential, "", "")
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				var result struct {
					Success bool
					Data    struct {
						Items []struct {
							TradeNo    string `json:"trade_no"`
							Settlement *struct {
								Source           string                         `json:"source"`
								Operator         *model.TopUpSettlementOperator `json:"operator"`
								OperatorRedacted bool                           `json:"operator_redacted"`
							} `json:"settlement"`
						}
					}
				}
				require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
				require.True(t, result.Success, response.Body.String())
				require.Len(t, result.Data.Items, 4, "billing history remains available without audit-detail permission")
				for _, item := range result.Data.Items {
					if item.TradeNo == legacy.TradeNo {
						assert.Nil(t, item.Settlement, "historical unknown source must remain distinct from redacted responsibility")
						continue
					}
					require.NotNil(t, item.Settlement)
					if item.TradeNo == payment.TradeNo {
						assert.Equal(t, "payment", item.Settlement.Source)
						assert.Nil(t, item.Settlement.Operator)
						assert.False(t, item.Settlement.OperatorRedacted)
						continue
					}
					original := originals[item.TradeNo]
					require.NotNil(t, original)
					assert.Equal(t, "manual", item.Settlement.Source)
					visible := scenario.seeAdmin
					if original.Operator.Role == common.RoleRootUser {
						visible = scenario.seeRoot
					}
					assert.Equal(t, !visible, item.Settlement.OperatorRedacted)
					if visible {
						assert.Equal(t, original.Operator, item.Settlement.Operator)
					} else {
						assert.Nil(t, item.Settlement.Operator, "billing:read cannot bypass audit permissions or root-actor visibility")
						assert.NotContains(t, response.Body.String(), original.Operator.Username)
						assert.NotContains(t, response.Body.String(), original.Operator.RequestID)
					}
				}
				assert.NotContains(t, response.Body.String(), `"settlement_audit":`)
			}
		})
	}
	for tradeNo, original := range originals {
		var order model.TopUp
		require.NoError(t, model.DB.Where("trade_no = ?", tradeNo).First(&order).Error)
		snapshot, err := order.GetSettlementAudit()
		require.NoError(t, err)
		assert.Equal(t, original, snapshot, "redaction changes only the response, never the authoritative responsibility")
	}
}

func TestWalletSettlementResponsibilitySurvivesLogFailure(t *testing.T) {
	for _, scenario := range []string{"manual_session", "manual_access_token", "payment_first", "manual_first_cache_failure"} {
		t.Run(scenario, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}, &model.CasbinRule{}, &model.AuthzRole{}))
			previousMaster := common.IsMasterNode
			common.IsMasterNode = true
			t.Cleanup(func() { common.IsMasterNode = previousMaster })
			require.NoError(t, authz.Init(model.DB))
			require.NoError(t, authz.SetUserPermissions(903, authz.PermissionsMap{authz.ResourceAudit: {authz.ActionRead: true}}))
			require.NoError(t, model.DB.Create(&model.User{Id: 903, Username: "settlement_admin", AffCode: "w903", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, AuthVersion: 1, Group: "default"}).Error)
			_, credential := createAccessTokenTestSession(t, 903, "settlement-responsibility")
			authMethod := "session"
			if scenario == "manual_access_token" {
				credential, _ = createScopedAccessToken(t, 903, time.Now().Unix()+3600, "billing:write", "billing:read", "audit:read")
				authMethod = "access_token"
			}
			const route = "/api/user/topup/complete"
			router.POST(route, middleware.AdminAuth(), AdminCompleteTopUp)
			router.GET("/api/user/topup", middleware.AdminAuth(), GetAllTopUps)
			router.GET("/api/user/topup/self", middleware.UserAuth(), GetUserTopUps)
			order := walletWebhookOrder(t, model.PaymentProviderEpay, "settlement-"+scenario)
			require.NoError(t, model.DB.Model(order).Update("create_time", time.Now().Add(-45*24*time.Hour).Unix()).Error)
			dialect := string(common.MainDatabaseType())
			logDB, _ := newAuditTestDatabase(t, dialect, os.Getenv("TEST_"+strings.ToUpper(dialect)+"_DSN"))
			require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.AuditLog{}))
			logConnection, err := logDB.DB()
			require.NoError(t, err)
			mainConnection, err := model.DB.DB()
			require.NoError(t, err)
			require.NotSame(t, mainConnection, logConnection, "fail only the independently configured log database")
			model.LOG_DB = logDB
			require.NoError(t, logConnection.Close())
			require.NoError(t, mainConnection.PingContext(t.Context()))
			var client *redis.Client
			var hook *walletFinishFailureHook
			if scenario == "manual_first_cache_failure" {
				address := os.Getenv("NEW_API_REFERRAL_REDIS_ADDR")
				if address == "" {
					t.Skip("set NEW_API_REFERRAL_REDIS_ADDR to a disposable isolated Redis instance")
				}
				client = redis.NewClient(&redis.Options{Addr: address, DB: 13, MaxRetries: -1})
				require.NoError(t, client.Ping(t.Context()).Err())
				owned := []string{"user:902", "wallet:user:fill:{user:902}", "auth:user:fence:{user:902}", "auth:user:version:{user:902}", "user:903", "wallet:user:fill:{user:903}", "auth:user:fence:{user:903}", "auth:user:version:{user:903}", "auth:session:" + common.GenerateHMACWithKey([]byte("user-session-cache-v1:"+common.SessionSecret), "settlement-responsibility"), "auth:session:" + common.GenerateHMACWithKey([]byte("user-session-cache-v1:"+common.SessionSecret), "settlement-self-reader")}
				exists, err := client.Exists(t.Context(), owned...).Result()
				require.NoError(t, err)
				require.Zero(t, exists, "do not overwrite another Redis fixture")
				previousClient, previousRedis := common.RDB, common.RedisEnabled
				common.RDB, common.RedisEnabled = client, true
				t.Cleanup(func() {
					common.RDB, common.RedisEnabled = previousClient, previousRedis
					assert.NoError(t, client.Del(context.Background(), owned...).Err())
					assert.NoError(t, client.Close())
				})
				cache, err := model.GetUserCache(902)
				require.NoError(t, err)
				require.Equal(t, -10, cache.Quota)
				hook = &walletFinishFailureHook{}
				hook.fail.Store(true)
				client.AddHook(hook)
			}
			if scenario == "payment_first" {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, walletWebhookRequest(t, keys, model.PaymentProviderEpay, order.TradeNo, "100", true))
				require.Equal(t, "success", response.Body.String())
			}
			firstRequestID := ""
			var firstSnapshot string
			for attempt := range 2 {
				response := accessTokenRequest(router, http.MethodPost, route, credential, "", fmt.Sprintf(`{"trade_no":%q,"operator_id":999,"api_key":"untrusted-body-secret"}`, order.TradeNo))
				require.Equal(t, http.StatusOK, response.Code)
				wantSuccess := hook == nil || attempt > 0
				assert.Contains(t, response.Body.String(), fmt.Sprintf(`"success":%t`, wantSuccess))
				if attempt == 0 {
					firstRequestID = response.Header().Get(common.RequestIdKey)
				}
				require.NotEmpty(t, firstRequestID)
				var row map[string]any
				require.NoError(t, model.DB.Table("top_ups").Where("id = ?", order.Id).Take(&row).Error)
				stored := row["settlement_audit"]
				if !assert.NotNil(t, stored, "committed funds must retain their first settlement source and responsible operator in the main database") {
					return
				}
				encoded := fmt.Sprint(stored)
				if value, ok := stored.([]byte); ok {
					encoded = string(value)
				}
				var snapshot struct {
					Source   string `json:"source"`
					Operator *struct {
						ID         int    `json:"id"`
						Username   string `json:"username"`
						Role       int    `json:"role"`
						AuthMethod string `json:"auth_method"`
						RequestID  string `json:"request_id"`
					} `json:"operator"`
				}
				require.NoError(t, common.UnmarshalJsonStr(encoded, &snapshot))
				if scenario == "payment_first" {
					assert.Equal(t, "payment", snapshot.Source)
					assert.Nil(t, snapshot.Operator, "a later manual retry cannot claim responsibility for a payment callback")
				} else {
					assert.Equal(t, "manual", snapshot.Source)
					require.NotNil(t, snapshot.Operator)
					assert.Equal(t, 903, snapshot.Operator.ID)
					assert.Equal(t, "settlement_admin", snapshot.Operator.Username)
					assert.Equal(t, common.RoleAdminUser, snapshot.Operator.Role)
					assert.Equal(t, authMethod, snapshot.Operator.AuthMethod)
					assert.Equal(t, firstRequestID, snapshot.Operator.RequestID)
				}
				if attempt == 0 {
					firstSnapshot = encoded
				} else {
					assert.Equal(t, firstSnapshot, encoded, "retry must not replace the original financial responsibility")
				}
				assert.NotContains(t, encoded, credential)
				assert.NotContains(t, encoded, "untrusted-body-secret")
				var invitee, inviter model.User
				require.NoError(t, model.DB.First(&invitee, 902).Error)
				require.NoError(t, model.DB.First(&inviter, 901).Error)
				assert.Equal(t, 990, invitee.Quota)
				assert.Equal(t, 107, inviter.AffQuota)
				var facts []model.ReferralRebate
				require.NoError(t, model.DB.Find(&facts).Error)
				require.Len(t, facts, 1)
				assert.EqualValues(t, 100, facts[0].RewardQuota)
				if hook != nil {
					cached, err := client.HGet(t.Context(), "user:902", "Quota").Int()
					require.NoError(t, err)
					if attempt == 0 {
						assert.Equal(t, -10, cached)
					} else {
						assert.Equal(t, 990, cached)
					}
					hook.fail.Store(false)
				}
			}
			for _, path := range []string{"/api/user/topup", "/api/user/topup?keyword=" + order.TradeNo} {
				response := accessTokenRequest(router, http.MethodGet, path, credential, "", "")
				assert.Contains(t, response.Body.String(), `"settlement":`, "an operator can query responsibility while the log database is unavailable")
				assert.Contains(t, response.Body.String(), firstSnapshot)
			}
			require.NoError(t, model.DB.First(order, order.Id).Error)
			encoded, err := common.Marshal(order)
			require.NoError(t, err)
			assert.NotContains(t, string(encoded), "settlement_audit", "ordinary TopUp serialization must not expose administrator metadata")
			assert.NotContains(t, string(encoded), firstRequestID)
			// Old orders remain searchable to administrators. For the self endpoint's
			// normal 30-day window, also verify an actually visible settled order.
			require.NoError(t, model.DB.Model(order).Update("create_time", time.Now().Unix()).Error)
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 902).Updates(map[string]any{"role": common.RoleCommonUser, "auth_version": 1, "group": "default"}).Error)
			_, userCredential := createAccessTokenTestSession(t, 902, "settlement-self-reader")
			for _, path := range []string{"/api/user/topup/self", "/api/user/topup/self?keyword=" + order.TradeNo} {
				response := accessTokenRequest(router, http.MethodGet, path, userCredential, "", "")
				assert.Contains(t, response.Body.String(), order.TradeNo)
				assert.NotContains(t, response.Body.String(), `"settlement":`)
				assert.NotContains(t, response.Body.String(), `"settlement_audit":`)
				assert.NotContains(t, response.Body.String(), "settlement_admin")
				assert.NotContains(t, response.Body.String(), firstRequestID)
			}
			denied := accessTokenRequest(router, http.MethodGet, "/api/user/topup", userCredential, "", "")
			assert.Equal(t, http.StatusForbidden, denied.Code)
			writeOnly, _ := createScopedAccessToken(t, 903, time.Now().Unix()+3600, "billing:write")
			denied = accessTokenRequest(router, http.MethodGet, "/api/user/topup", writeOnly, "", "")
			assert.Equal(t, http.StatusForbidden, denied.Code)
		})
	}
}

// This fixture interrupts only a transaction that actually updated an order.
// Auth/session writes cannot accidentally trigger the post-settlement failure.
type walletSettlementCommitPool struct {
	gorm.ConnPool
	afterSettlement func() error
	orderTable      string
}

func (pool walletSettlementCommitPool) BeginTx(ctx context.Context, options *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := pool.ConnPool.(gorm.TxBeginner).BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	orderTable := pool.orderTable
	if orderTable == "" {
		orderTable = "top_ups"
	}
	return &walletSettlementCommitTx{Tx: tx, afterSettlement: pool.afterSettlement, orderTable: orderTable}, nil
}

type walletSettlementCommitTx struct {
	*sql.Tx
	afterSettlement func() error
	orderTable      string
	settled         bool
}

func (tx *walletSettlementCommitTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	result, err := tx.Tx.ExecContext(ctx, query, args...)
	if err == nil && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "UPDATE ") && strings.Contains(query, tx.orderTable) && strings.Contains(query, "status") {
		tx.settled = true
	}
	return result, err
}

func (tx *walletSettlementCommitTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.settled {
		return tx.afterSettlement()
	}
	return nil
}

func TestWalletSettlementResponsibilitySurvivesProcessExit(t *testing.T) {
	if dsn := os.Getenv("NEW_API_SETTLEMENT_CRASH_WORKER_DSN"); dsn != "" {
		kind := os.Getenv("NEW_API_PAYMENT_TEST_DIALECT")
		var dialector gorm.Dialector
		switch kind {
		case "mysql":
			require.Contains(t, dsn, "/newapi_audit_")
			dialector = mysql.Open(dsn)
		case "postgres":
			require.Contains(t, dsn, "/newapi_audit_")
			dialector = postgres.Open(dsn)
		case "sqlite":
			require.Contains(t, dsn, "TestWalletSettlementResponsibilitySurvivesProcessExit")
			dialector = sqlite.Open(dsn)
		default:
			t.Fatalf("unexpected isolated worker dialect %q", kind)
		}
		db, err := gorm.Open(dialector, &gorm.Config{})
		require.NoError(t, err)
		model.DB, model.LOG_DB = db, db
		common.SetDatabaseTypes(common.DatabaseType(kind), common.DatabaseType(kind))
		common.RedisEnabled, common.QuotaPerUnit = false, 10
		confirmPaymentComplianceForTest(t)
		_, credential := createAccessTokenTestSession(t, 903, "settlement-crash-worker")
		wrapped := db.Session(&gorm.Session{NewDB: true})
		wrapped.Statement = &gorm.Statement{DB: wrapped, Context: t.Context(), ConnPool: walletSettlementCommitPool{ConnPool: db.Statement.ConnPool, afterSettlement: func() error {
			// Real SQL commit has returned. Exit before ManualCompleteTopUp can
			// return or any handler defer can write the request audit.
			os.Exit(97)
			return nil
		}}}
		model.DB = wrapped
		router := gin.New()
		router.Use(middleware.RequestId())
		router.POST("/api/user/topup/complete", middleware.AdminAuth(), AdminCompleteTopUp)
		response := accessTokenRequest(router, http.MethodPost, "/api/user/topup/complete", credential, "", `{"trade_no":"settlement-process-exit"}`)
		t.Fatalf("settlement worker did not exit after SQL commit: %s", response.Body.String())
	}
	router, _ := walletWebhookFixture(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}))
	require.NoError(t, model.DB.Create(&model.User{Id: 903, Username: "original_admin", AffCode: "w903", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, AuthVersion: 1, Group: "default"}).Error)
	require.NoError(t, model.DB.Create(&model.User{Id: 904, Username: "retry_admin", AffCode: "w904", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, AuthVersion: 1, Group: "default"}).Error)
	order := walletWebhookOrder(t, model.PaymentProviderEpay, "settlement-process-exit")
	var dsn string
	switch dialector := model.DB.Dialector.(type) {
	case *mysql.Dialector:
		dsn = dialector.DSN
	case *postgres.Dialector:
		dsn = dialector.DSN
	case *sqlite.Dialector:
		dsn = dialector.DSN
	default:
		t.Fatalf("unexpected test database %T", dialector)
	}
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWalletSettlementResponsibilitySurvivesProcessExit$", "-test.count=1")
	command.Env = append(os.Environ(), "NEW_API_SETTLEMENT_CRASH_WORKER_DSN="+dsn, "NEW_API_PAYMENT_TEST_DIALECT="+string(common.MainDatabaseType()))
	output, err := command.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", output)
	require.Equal(t, 97, exit.ExitCode(), "%s", output)
	require.NoError(t, model.DB.First(order, order.Id).Error)
	require.Equal(t, common.TopUpStatusSuccess, order.Status)
	snapshot, err := order.GetSettlementAudit()
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	require.NotNil(t, snapshot.Operator)
	assert.Equal(t, "manual", snapshot.Source)
	assert.Equal(t, 903, snapshot.Operator.ID)
	assert.Equal(t, "original_admin", snapshot.Operator.Username)
	assert.NotEmpty(t, snapshot.Operator.RequestID)
	var count int64
	require.NoError(t, model.LOG_DB.Model(&model.AuditLog{}).Where("action = ?", "user.topup_complete").Count(&count).Error)
	assert.Zero(t, count, "the process exited before best-effort request auditing")
	original := *order.SettlementAudit
	_, credential := createAccessTokenTestSession(t, 904, "settlement-crash-retry")
	router.POST("/api/user/topup/complete", middleware.AdminAuth(), AdminCompleteTopUp)
	for range 2 {
		response := accessTokenRequest(router, http.MethodPost, "/api/user/topup/complete", credential, "", `{"trade_no":"settlement-process-exit"}`)
		assert.Contains(t, response.Body.String(), `"success":true`)
	}
	require.NoError(t, model.DB.First(order, order.Id).Error)
	require.NotNil(t, order.SettlementAudit)
	assert.Equal(t, original, *order.SettlementAudit, "a later administrator cannot replace the first settlement operator")
	var invitee, inviter model.User
	require.NoError(t, model.DB.First(&invitee, 902).Error)
	require.NoError(t, model.DB.First(&inviter, 901).Error)
	assert.Equal(t, 990, invitee.Quota)
	assert.Equal(t, 107, inviter.AffQuota)
	require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&count).Error)
	assert.EqualValues(t, 1, count)
}

func TestWalletSettlementResponsibilityKeepsConcurrentWinner(t *testing.T) {
	for _, manualFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual_first_%t", manualFirst), func(t *testing.T) {
			_, keys := walletWebhookFixture(t)
			require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}))
			require.NoError(t, model.DB.Create(&model.User{Id: 903, Username: "concurrent_admin", AffCode: "w903", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, AuthVersion: 1, Group: "default"}).Error)
			_, credential := createAccessTokenTestSession(t, 903, "settlement-concurrent")
			order := walletWebhookOrder(t, model.PaymentProviderEpay, "settlement-concurrent")
			reached, release, contender := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var unblock sync.Once
			t.Cleanup(func() { unblock.Do(func() { close(release) }) })
			var first atomic.Bool
			require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("test:hold_first_settlement", func(tx *gorm.DB) {
				if tx.Statement.Table == "top_ups" && first.CompareAndSwap(false, true) {
					close(reached)
					select {
					case <-release:
					case <-t.Context().Done():
						tx.AddError(t.Context().Err())
					}
				}
			}))
			t.Cleanup(func() { _ = model.DB.Callback().Update().Remove("test:hold_first_settlement") })
			router := gin.New()
			router.Use(middleware.RequestId(), func(c *gin.Context) {
				if c.GetHeader("X-Test-Contender") == "true" {
					close(contender)
				}
				c.Next()
			})
			router.POST("/epay", EpayNotify)
			router.POST("/api/user/topup/complete", middleware.AdminAuth(), AdminCompleteTopUp)
			manual := httptest.NewRequest(http.MethodPost, "/api/user/topup/complete", strings.NewReader(`{"trade_no":"settlement-concurrent"}`))
			manual.Header.Set("Content-Type", "application/json")
			manual.Header.Set("Authorization", "Bearer "+credential)
			payment := walletWebhookRequest(t, keys, model.PaymentProviderEpay, order.TradeNo, "100", true)
			firstRequest, secondRequest := payment, manual
			if manualFirst {
				firstRequest, secondRequest = manual, payment
			}
			secondRequest.Header.Set("X-Test-Contender", "true")
			responses := make(chan *httptest.ResponseRecorder, 2)
			go func() {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, firstRequest)
				responses <- response
			}()
			select {
			case <-reached:
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			}
			go func() {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, secondRequest)
				responses <- response
			}()
			select {
			case <-contender:
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			}
			unblock.Do(func() { close(release) })
			for range 2 {
				response := <-responses
				assert.Equal(t, http.StatusOK, response.Code)
				assert.NotContains(t, response.Body.String(), "false")
				assert.NotContains(t, response.Body.String(), "fail")
			}
			require.NoError(t, model.DB.First(order, order.Id).Error)
			settlement, err := order.GetSettlementAudit()
			require.NoError(t, err)
			require.NotNil(t, settlement)
			if manualFirst {
				assert.Equal(t, "manual", settlement.Source)
				require.NotNil(t, settlement.Operator)
				assert.Equal(t, 903, settlement.Operator.ID)
			} else {
				assert.Equal(t, "payment", settlement.Source)
				assert.Nil(t, settlement.Operator)
			}
			var invitee, inviter model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, 990, invitee.Quota)
			assert.Equal(t, 107, inviter.AffQuota)
			var count int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&count).Error)
			assert.EqualValues(t, 1, count)
		})
	}
}

func TestWalletSettlementResponsibilityAtomicFailureAndLegacy(t *testing.T) {
	for _, scenario := range []string{"order_write_failure", "commit_reply_lost", "legacy_success", "invalid_operator"} {
		t.Run(scenario, func(t *testing.T) {
			router, _ := walletWebhookFixture(t)
			require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}))
			require.NoError(t, model.DB.Create(&model.User{Id: 903, Username: "settlement_admin", AffCode: "w903", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, AuthVersion: 1, Group: "default"}).Error)
			_, credential := createAccessTokenTestSession(t, 903, "settlement-atomicity")
			router.POST("/api/user/topup/complete", middleware.AdminAuth(), AdminCompleteTopUp)
			router.GET("/api/user/topup", middleware.AdminAuth(), GetAllTopUps)
			order := walletWebhookOrder(t, model.PaymentProviderEpay, "settlement-"+scenario)
			if scenario == "legacy_success" {
				require.NoError(t, model.DB.Model(order).Updates(map[string]any{"status": common.TopUpStatusSuccess, "credited_quota": nil}).Error)
			}
			if scenario == "invalid_operator" {
				err := model.ManualCompleteTopUp(order.TradeNo, "127.0.0.1", model.TopUpSettlementOperator{})
				require.Error(t, err)
			}
			healthy := model.DB
			if scenario == "order_write_failure" {
				require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("test:reject_settlement_record", func(tx *gorm.DB) {
					if tx.Statement.Table == "top_ups" {
						tx.AddError(errors.New("isolated settlement row write rejected"))
					}
				}))
				t.Cleanup(func() { _ = healthy.Callback().Update().Remove("test:reject_settlement_record") })
			}
			if scenario == "commit_reply_lost" {
				wrapped := healthy.Session(&gorm.Session{NewDB: true})
				wrapped.Statement = &gorm.Statement{DB: wrapped, Context: t.Context(), ConnPool: walletSettlementCommitPool{ConnPool: healthy.Statement.ConnPool, afterSettlement: func() error {
					return errors.New("isolated committed transaction acknowledgement lost")
				}}}
				model.DB = wrapped
				t.Cleanup(func() { model.DB = healthy })
			}
			response := accessTokenRequest(router, http.MethodPost, "/api/user/topup/complete", credential, "", fmt.Sprintf(`{"trade_no":%q}`, order.TradeNo))
			assert.Contains(t, response.Body.String(), fmt.Sprintf(`"success":%t`, scenario != "order_write_failure"))
			model.DB = healthy
			require.NoError(t, model.DB.First(order, order.Id).Error)
			var invitee, inviter model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			var facts int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			if scenario == "order_write_failure" || scenario == "legacy_success" {
				assert.Nil(t, order.SettlementAudit)
				assert.Equal(t, -10, invitee.Quota)
				assert.Equal(t, 7, inviter.AffQuota)
				assert.Zero(t, facts)
				if scenario == "order_write_failure" {
					assert.Equal(t, common.TopUpStatusPending, order.Status)
				} else {
					assert.Nil(t, order.CreditedQuota)
					response = accessTokenRequest(router, http.MethodGet, "/api/user/topup?keyword="+order.TradeNo, credential, "", "")
					assert.Contains(t, response.Body.String(), `"settlement":null`)
				}
			} else {
				assert.Equal(t, 990, invitee.Quota)
				assert.Equal(t, 107, inviter.AffQuota)
				assert.EqualValues(t, 1, facts)
				snapshot, err := order.GetSettlementAudit()
				require.NoError(t, err)
				require.NotNil(t, snapshot)
				assert.Equal(t, response.Header().Get(common.RequestIdKey), snapshot.Operator.RequestID)
				var audit model.AuditLog
				require.NoError(t, model.LOG_DB.Where("action = ? AND request_id = ?", "user.topup_complete", snapshot.Operator.RequestID).First(&audit).Error)
				assert.Equal(t, snapshot.Operator.ID, audit.UserId)
				assert.Equal(t, snapshot.Operator.RequestID, audit.RequestId)
				require.NoError(t, model.DB.Model(order).Update("settlement_audit", "{damaged").Error)
				response = accessTokenRequest(router, http.MethodGet, "/api/user/topup", credential, "", "")
				assert.Contains(t, response.Body.String(), `"success":false`)
				assert.Contains(t, response.Body.String(), "Database error, please contact the administrator")
			}
		})
	}
}

func TestWalletManualCompletionAuditBindsOrderAndRequestResult(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		rejected  bool
		cacheFail bool
		pat       bool
	}{
		{name: "session_success_and_replay"},
		{name: "access_token_success_and_replay", pat: true},
		{name: "terminal_order_rejected", rejected: true},
		{name: "committed_cache_failure_and_retry", cacheFail: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			address := os.Getenv("NEW_API_REFERRAL_REDIS_ADDR")
			if scenario.cacheFail && address == "" {
				t.Skip("set NEW_API_REFERRAL_REDIS_ADDR to a disposable isolated Redis instance")
			}
			router, _ := walletWebhookFixture(t)
			require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}, &model.AuditLog{}))
			require.NoError(t, model.DB.Create(&model.User{Id: 903, Username: "manual_order_admin", AffCode: "w903", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, AuthVersion: 1, Group: "default"}).Error)
			_, credential := createAccessTokenTestSession(t, 903, "manual-order-audit")
			authMethod := "session"
			if scenario.pat {
				credential, _ = createScopedAccessToken(t, 903, time.Now().Unix()+3600, "billing:write")
				authMethod = "access_token"
			}
			const route = "/api/user/topup/complete"
			router.POST(route, middleware.AdminAuth(), AdminCompleteTopUp)
			order := walletWebhookOrder(t, model.PaymentProviderStripe, "audit-"+scenario.name)
			if scenario.rejected {
				require.NoError(t, model.UpdatePendingTopUpStatus(order.TradeNo, model.PaymentProviderStripe, common.TopUpStatusFailed))
			}
			var client *redis.Client
			var hook *walletFinishFailureHook
			if scenario.cacheFail {
				client = redis.NewClient(&redis.Options{Addr: address, DB: 13, MaxRetries: -1})
				require.NoError(t, client.Ping(t.Context()).Err())
				// Only this fixture's wallet, administrator and session keys are owned.
				keys := []string{
					"user:902", "wallet:user:fill:{user:902}", "auth:user:fence:{user:902}", "auth:user:version:{user:902}",
					"user:903", "wallet:user:fill:{user:903}", "auth:user:fence:{user:903}", "auth:user:version:{user:903}",
					"auth:session:" + common.GenerateHMACWithKey([]byte("user-session-cache-v1:"+common.SessionSecret), "manual-order-audit"),
				}
				count, err := client.Exists(t.Context(), keys...).Result()
				require.NoError(t, err)
				require.Zero(t, count, "never overwrite another Redis fixture")
				oldClient, oldRedis := common.RDB, common.RedisEnabled
				common.RDB, common.RedisEnabled = client, true
				t.Cleanup(func() {
					common.RDB, common.RedisEnabled = oldClient, oldRedis
					assert.NoError(t, client.Del(context.Background(), keys...).Err())
					assert.NoError(t, client.Close())
				})
				cache, err := model.GetUserCache(902)
				require.NoError(t, err)
				require.Equal(t, -10, cache.Quota)
				hook = &walletFinishFailureHook{}
				hook.fail.Store(true)
				client.AddHook(hook)
			}
			for attempt := range 3 {
				body := fmt.Sprintf(`{"trade_no":%q,"api_key":"must-not-log-body","user_id":902}`, order.TradeNo)
				response := accessTokenRequest(router, http.MethodPost, route+"?state=must-not-log-query", credential, "", body)
				wantSuccess := !scenario.rejected && (!scenario.cacheFail || attempt > 0)
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				assert.Contains(t, response.Body.String(), fmt.Sprintf(`"success":%t`, wantSuccess))
				var entries []model.AuditLog
				require.NoError(t, model.LOG_DB.Where("action = ?", "user.topup_complete").Order("id").Find(&entries).Error)
				require.Len(t, entries, attempt+1, "one operation audit per request, including retries")
				entry := entries[attempt]
				assert.Equal(t, 903, entry.UserId)
				assert.Equal(t, "manual_order_admin", entry.Username)
				assert.Equal(t, common.RoleAdminUser, entry.ActorRole)
				assert.Equal(t, model.AuditCategoryOperation, entry.Category)
				assert.Equal(t, authMethod, entry.AuthMethod)
				assert.Equal(t, wantSuccess, entry.Success)
				assert.Equal(t, http.StatusOK, entry.Status)
				assert.Equal(t, route, entry.Route)
				assert.NotEmpty(t, entry.RequestId)
				require.NotNil(t, entry.Other.Op)
				params, err := common.Marshal(entry.Other.Op.Params)
				require.NoError(t, err)
				assert.JSONEq(t, fmt.Sprintf(`{"trade_no":%q}`, order.TradeNo), string(params))
				require.NotNil(t, entry.Other.AdminInfo)
				assert.Equal(t, 903, entry.Other.AdminInfo.AdminID)
				require.NotNil(t, entry.Other.AuditInfo)
				assert.Equal(t, wantSuccess, entry.Other.AuditInfo.Success)
				encoded, err := common.Marshal(entries)
				require.NoError(t, err)
				for _, secret := range []string{credential, "must-not-log-body", "must-not-log-query"} {
					assert.NotContains(t, string(encoded), secret)
				}
				var invitee, inviter model.User
				require.NoError(t, model.DB.First(&invitee, 902).Error)
				require.NoError(t, model.DB.First(&inviter, 901).Error)
				require.NoError(t, model.DB.First(order, order.Id).Error)
				var facts []model.ReferralRebate
				require.NoError(t, model.DB.Find(&facts).Error)
				if scenario.rejected {
					assert.Equal(t, common.TopUpStatusFailed, order.Status)
					assert.Equal(t, -10, invitee.Quota)
					assert.Equal(t, 7, inviter.AffQuota)
					assert.Equal(t, 11, inviter.AffHistoryQuota)
					assert.Empty(t, facts)
				} else {
					assert.Equal(t, common.TopUpStatusSuccess, order.Status)
					assert.Equal(t, 990, invitee.Quota)
					assert.Equal(t, 107, inviter.AffQuota)
					assert.Equal(t, 111, inviter.AffHistoryQuota)
					require.Len(t, facts, 1)
					assert.EqualValues(t, 1000, facts[0].CreditedQuota)
					assert.EqualValues(t, 100, facts[0].RewardQuota)
				}
				if scenario.cacheFail {
					cached, err := client.HGet(t.Context(), "user:902", "Quota").Int()
					require.NoError(t, err)
					marker, err := client.HExists(t.Context(), "user:902", fmt.Sprintf("WalletCredit:topup:%d", order.Id)).Result()
					require.NoError(t, err)
					assert.Equal(t, attempt == 0, marker)
					if attempt == 0 {
						assert.Equal(t, -10, cached)
					} else {
						assert.Equal(t, 990, cached)
					}
					hook.fail.Store(false)
				}
			}
			if scenario.cacheFail {
				assert.EqualValues(t, 1, hook.blocked.Load())
			}
		})
	}
}

func TestWalletCallbacksRetryPostCommitCacheFailure(t *testing.T) {
	address := os.Getenv("NEW_API_REFERRAL_REDIS_ADDR")
	if address == "" {
		t.Skip("set NEW_API_REFERRAL_REDIS_ADDR to a disposable isolated Redis instance")
	}
	for _, entry := range []string{model.PaymentProviderEpay, model.PaymentProviderStripe, model.PaymentProviderCreem, model.PaymentProviderWaffo, model.PaymentProviderWaffoPancake, "manual"} {
		t.Run(entry, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			provider := entry
			if entry == "manual" {
				provider = model.PaymentProviderStripe
			}
			order := walletWebhookOrder(t, provider, "post-commit-cache-"+entry)
			paidAmount := "90"
			if provider == model.PaymentProviderEpay {
				paidAmount = "100"
			}
			client := redis.NewClient(&redis.Options{Addr: address, DB: 13, MaxRetries: -1})
			require.NoError(t, client.Ping(t.Context()).Err())
			cacheKey, fillKey := "user:902", "wallet:user:fill:{user:902}"
			ownedKeys := []string{cacheKey, fillKey, "auth:user:fence:{user:902}", "auth:user:version:{user:902}"}
			count, err := client.Exists(t.Context(), ownedKeys...).Result()
			require.NoError(t, err)
			require.Zero(t, count, "never overwrite another Redis fixture")
			oldClient, oldRedis := common.RDB, common.RedisEnabled
			common.RDB, common.RedisEnabled = client, true
			t.Cleanup(func() {
				common.RDB, common.RedisEnabled = oldClient, oldRedis
				assert.NoError(t, client.Del(context.Background(), ownedKeys...).Err())
				assert.NoError(t, client.Close())
			})
			cache, err := model.GetUserCache(902)
			require.NoError(t, err)
			require.Equal(t, -10, cache.Quota)
			hook := &walletFinishFailureHook{}
			hook.fail.Store(true)
			client.AddHook(hook)
			for attempt := range 3 {
				request := walletWebhookRequest(t, keys, provider, order.TradeNo, paidAmount, true)
				if entry == "manual" {
					request = httptest.NewRequest(http.MethodPost, "/manual", strings.NewReader(fmt.Sprintf(`{"trade_no":%q}`, order.TradeNo)))
					request.Header.Set("Content-Type", "application/json")
				}
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				wantSuccess := attempt > 0
				switch entry {
				case model.PaymentProviderEpay:
					if wantSuccess {
						assert.Equal(t, "success", response.Body.String())
					} else {
						assert.Equal(t, "fail", response.Body.String())
					}
				case model.PaymentProviderWaffo:
					if wantSuccess {
						assert.JSONEq(t, `{"message":"success"}`, response.Body.String())
					} else {
						assert.JSONEq(t, `{"message":"failed"}`, response.Body.String())
					}
					assert.True(t, waffoutils.Verify(response.Body.String(), response.Header().Get("X-SIGNATURE"), keys.PublicKey))
				case "manual":
					assert.Contains(t, response.Body.String(), fmt.Sprintf(`"success":%t`, wantSuccess))
				default:
					if wantSuccess {
						assert.Equal(t, http.StatusOK, response.Code)
					} else {
						assert.Equal(t, http.StatusInternalServerError, response.Code)
					}
				}
				var invitee, inviter model.User
				require.NoError(t, model.DB.First(&invitee, 902).Error)
				require.NoError(t, model.DB.First(&inviter, 901).Error)
				require.NoError(t, model.DB.First(order, order.Id).Error)
				assert.Equal(t, common.TopUpStatusSuccess, order.Status)
				assert.Equal(t, 990, invitee.Quota)
				assert.Equal(t, 107, inviter.AffQuota)
				assert.Equal(t, 111, inviter.AffHistoryQuota)
				var facts int64
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
				assert.EqualValues(t, 1, facts)
				cached, err := client.HGet(t.Context(), cacheKey, "Quota").Int()
				require.NoError(t, err)
				if wantSuccess {
					assert.Equal(t, 990, cached)
				} else {
					assert.Equal(t, -10, cached)
				}
				hook.fail.Store(false)
			}
			assert.EqualValues(t, 1, hook.blocked.Load())
			marker, err := client.HExists(t.Context(), cacheKey, fmt.Sprintf("WalletCredit:topup:%d", order.Id)).Result()
			require.NoError(t, err)
			assert.False(t, marker)
		})
	}
}

func TestWalletStripeProductQuantityQuoteAndFrozenCredit(t *testing.T) {
	oldServer := system_setting.ServerAddress
	system_setting.ServerAddress = "https://console.example.invalid/gateway/"
	t.Cleanup(func() { system_setting.ServerAddress = oldServer })
	for _, scenario := range []struct {
		display         string
		ratio, discount float64
	}{
		{operation_setting.QuotaDisplayTypeUSD, 1, 1},
		{operation_setting.QuotaDisplayTypeCNY, 0.5, 0.25},
		{operation_setting.QuotaDisplayTypeTokens, 2, 0.5},
	} {
		t.Run(scenario.display, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			oldPrice, oldPromotion := setting.StripeUnitPrice, setting.StripePromotionCodesEnabled
			oldOptions, oldBackend := common.OptionMap, stripe.GetBackend(stripe.APIBackend)
			setting.StripeUnitPrice, setting.StripePromotionCodesEnabled = 2.5, true
			common.OptionMap = make(map[string]string)
			common.QuotaPerUnit = 500000
			operation_setting.GetGeneralSetting().QuotaDisplayType = scenario.display
			operation_setting.GetPaymentSetting().AmountDiscount = map[int]float64{1: scenario.discount}
			require.NoError(t, common.UpdateTopupGroupRatioByJSONString(fmt.Sprintf(`{"default":%g}`, scenario.ratio)))
			t.Cleanup(func() {
				setting.StripeUnitPrice, setting.StripePromotionCodesEnabled = oldPrice, oldPromotion
				common.OptionMap = oldOptions
				stripe.SetBackend(stripe.APIBackend, oldBackend)
			})
			credit := int(500000 * scenario.ratio)
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 902).Update("quota", common.MaxWalletQuota-credit).Error)
			router.POST("/quote", func(c *gin.Context) { c.Set("id", 902) }, RequestStripeAmount)
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestStripePay)
			quote := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/quote", strings.NewReader(`{"amount":1}`))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(quote, request)
			assert.JSONEq(t, `{"message":"success","data":"2.50"}`, quote.Body.String(), "quantity is priced independently of wallet display, local group credit and preset discount")
			changed := false
			require.NoError(t, model.DB.Callback().Query().After("gorm:query").Register("test:stripe_unit_change", func(tx *gorm.DB) {
				if tx.Statement.Table == "users" && len(tx.Statement.Selects) == 1 && tx.Statement.Selects[0] == "quota" && !changed {
					changed = true
					assert.NoError(t, model.UpdateOption("QuotaPerUnit", "1000000"))
				}
			}))
			t.Cleanup(func() { assert.NoError(t, model.DB.Callback().Query().Remove("test:stripe_unit_change")) })
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				if err := request.ParseForm(); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, "1", request.Form.Get("line_items[0][quantity]"))
				assert.Equal(t, "https://console.example.invalid/gateway/usage-logs", request.Form.Get("success_url"))
				assert.Equal(t, "https://console.example.invalid/gateway/wallet", request.Form.Get("cancel_url"))
				assert.Equal(t, "price_fixture", request.Form.Get("line_items[0][price]"))
				assert.Equal(t, "line_items", request.Form.Get("expand[0]"))
				assert.Equal(t, "true", request.Form.Get("allow_promotion_codes"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"id":"cs_quantity_fixture","object":"checkout.session","mode":"payment","status":"open","livemode":false,"metadata":{"new_api_wallet_order":%q},"line_items":{"data":[{"price":{"id":"price_fixture"},"quantity":1,"amount_total":0}]},"url":"https://checkout.example.invalid/quantity"}`, request.Form.Get("metadata[new_api_wallet_order]"))
			}))
			defer server.Close()
			stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(server.URL), HTTPClient: server.Client(), MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false)}))
			recorder := httptest.NewRecorder()
			request = httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":1,"payment_method":"stripe"}`))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(recorder, request)
			require.Contains(t, recorder.Body.String(), `"message":"success"`)
			require.True(t, changed)
			assert.EqualValues(t, 1, requests.Load())
			var orders []model.TopUp
			require.NoError(t, model.DB.Find(&orders).Error)
			require.Len(t, orders, 1)
			assert.EqualValues(t, 1, orders[0].Amount)
			var checkout struct {
				Data struct {
					OrderID string `json:"order_id"`
				}
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &checkout))
			assert.Equal(t, orders[0].TradeNo, checkout.Data.OrderID)
			assert.Equal(t, scenario.ratio, orders[0].Money, "preserve the historical Stripe wallet credit basis")
			require.NotNil(t, orders[0].CreditedQuota)
			assert.Equal(t, credit, *orders[0].CreditedQuota)
			for range 2 {
				callback := httptest.NewRecorder()
				router.ServeHTTP(callback, stripeCheckoutPaymentRequest(t, keys, "cs_quantity_fixture", "", 250))
				assert.Equal(t, http.StatusOK, callback.Code)
			}
			var invitee, inviter model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, common.MaxWalletQuota, invitee.Quota)
			assert.Equal(t, 7+credit/10, inviter.AffQuota)
			var facts []model.ReferralRebate
			require.NoError(t, model.DB.Find(&facts).Error)
			require.Len(t, facts, 1)
			assert.EqualValues(t, credit, facts[0].CreditedQuota)
			assert.EqualValues(t, credit/10, facts[0].RewardQuota)
		})
	}
}

func TestWalletCheckoutRequiresWebhookCredentialBeforeCreatingOrder(t *testing.T) {
	for _, channel := range []struct {
		name, provider string
		creemTestMode  bool
	}{
		{name: "stripe", provider: model.PaymentProviderStripe},
		{name: "creem_production", provider: model.PaymentProviderCreem},
		{name: "creem_test", provider: model.PaymentProviderCreem, creemTestMode: true},
	} {
		for _, credential := range []struct {
			name, value string
			configured  bool
		}{
			{name: "missing"},
			{name: "whitespace", value: " \t\n"},
			{name: "configured", value: "whsec_wallet_fixture", configured: true},
		} {
			t.Run(channel.name+"/"+credential.name, func(t *testing.T) {
				router, keys := walletCheckoutFixture(t)
				oldBackend, oldTransport := stripe.GetBackend(stripe.APIBackend), http.DefaultTransport
				t.Cleanup(func() {
					stripe.SetBackend(stripe.APIBackend, oldBackend)
					http.DefaultTransport = oldTransport
				})
				var requests atomic.Int32
				transport := walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
					requests.Add(1)
					response := "{\"id\":\"checkout_fixture\",\"url\":\"https://checkout.example.invalid/fixture\",\"checkout_url\":\"https://checkout.example.invalid/fixture\"}"
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response))}, nil
				})
				http.DefaultTransport = transport
				stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
					HTTPClient: &http.Client{Transport: transport}, MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false),
				}))
				handler, body := RequestStripePay, "{\"amount\":100,\"payment_method\":\"stripe\"}"
				if channel.provider == model.PaymentProviderStripe {
					setting.StripeWebhookSecret = credential.value
				} else {
					setting.CreemWebhookSecret, setting.CreemTestMode = credential.value, channel.creemTestMode
					setting.CreemProducts = "[{\"productId\":\"fixture\",\"price\":100,\"currency\":\"USD\",\"quota\":1000}]"
					handler, body = RequestCreemPay, "{\"product_id\":\"fixture\",\"payment_method\":\"creem\"}"
				}
				router.GET("/topup-info", GetTopUpInfo)
				infoRecorder := httptest.NewRecorder()
				router.ServeHTTP(infoRecorder, httptest.NewRequest(http.MethodGet, "/topup-info", nil))
				var info struct{ Data map[string]any }
				require.NoError(t, common.Unmarshal(infoRecorder.Body.Bytes(), &info))
				assert.Equal(t, credential.configured, info.Data["enable_"+channel.provider+"_topup"])

				router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, handler)
				request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				require.Equal(t, http.StatusOK, recorder.Code)
				var orders []model.TopUp
				require.NoError(t, model.DB.Find(&orders).Error)
				if !credential.configured {
					assert.Contains(t, recorder.Body.String(), "webhook is not configured")
					assert.NotContains(t, recorder.Body.String(), "https://checkout.example.invalid/fixture")
					assert.Zero(t, requests.Load(), "missing verification configuration must fail before any provider request")
					assert.Empty(t, orders, "no unprocessable pending checkout may be created")
				} else {
					require.Contains(t, recorder.Body.String(), "\"message\":\"success\"")
					require.Contains(t, recorder.Body.String(), "https://checkout.example.invalid/fixture")
					require.EqualValues(t, 1, requests.Load())
					require.Len(t, orders, 1)
					require.NotNil(t, orders[0].CreditedQuota)
					require.Equal(t, 1000, *orders[0].CreditedQuota)
					for range 2 {
						callback := httptest.NewRecorder()
						if channel.provider == model.PaymentProviderStripe {
							router.ServeHTTP(callback, stripeCheckoutPaymentRequest(t, keys, "checkout_fixture", "", 10000))
						} else {
							router.ServeHTTP(callback, walletWebhookRequest(t, keys, channel.provider, orders[0].TradeNo, "10000", true))
						}
						require.Equal(t, http.StatusOK, callback.Code)
					}
					require.NoError(t, model.DB.First(&orders[0], orders[0].Id).Error)
					assert.Equal(t, common.TopUpStatusSuccess, orders[0].Status)
				}
				var user, inviter model.User
				require.NoError(t, model.DB.First(&user, 902).Error)
				require.NoError(t, model.DB.First(&inviter, 901).Error)
				var facts int64
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
				if credential.configured {
					assert.Equal(t, 990, user.Quota)
					assert.Equal(t, 107, inviter.AffQuota)
					assert.Equal(t, 111, inviter.AffHistoryQuota)
					assert.EqualValues(t, 1, facts)
				} else {
					assert.Equal(t, -10, user.Quota)
					assert.Equal(t, 7, inviter.AffQuota)
					assert.Equal(t, 11, inviter.AffHistoryQuota)
					assert.Zero(t, facts)
				}
			})
		}
	}
}

func TestWalletStripeQuoteUsesCheckoutCreditRounding(t *testing.T) {
	for _, remaining := range []int{2833330, 2833329} {
		t.Run(fmt.Sprint(remaining), func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			oldPrice, oldBackend := setting.StripeUnitPrice, stripe.GetBackend(stripe.APIBackend)
			setting.StripeUnitPrice = 2.5
			t.Cleanup(func() { setting.StripeUnitPrice = oldPrice; stripe.SetBackend(stripe.APIBackend, oldBackend) })
			common.QuotaPerUnit = 500000
			require.NoError(t, common.UpdateTopupGroupRatioByJSONString("{\"default\":0.333333}"))
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 902).Update("quota", common.MaxWalletQuota-remaining).Error)
			router.POST("/quote", func(c *gin.Context) { c.Set("id", 902) }, RequestStripeAmount)
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestStripePay)
			var externalRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				externalRequests.Add(1)
				if err := request.ParseForm(); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, "17", request.Form.Get("line_items[0][quantity]"))
				assert.Equal(t, "price_fixture", request.Form.Get("line_items[0][price]"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, "{\"id\":\"cs_rounding_fixture\",\"url\":\"https://checkout.example.invalid/rounding\"}")
			}))
			defer server.Close()
			stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(server.URL), HTTPClient: server.Client(), MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false)}))
			quote := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/quote", strings.NewReader("{\"amount\":17}"))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(quote, request)
			checkout := httptest.NewRecorder()
			request = httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader("{\"amount\":17,\"payment_method\":\"stripe\"}"))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(checkout, request)
			var orders []model.TopUp
			require.NoError(t, model.DB.Find(&orders).Error)
			if remaining == 2833329 {
				assert.Contains(t, quote.Body.String(), "Top-up quota limit exceeded")
				assert.Contains(t, checkout.Body.String(), "Top-up quota limit exceeded")
				assert.Zero(t, externalRequests.Load())
				assert.Empty(t, orders)
				return
			}
			assert.JSONEq(t, "{\"message\":\"success\",\"data\":\"42.50\"}", quote.Body.String(), "a quote must accept the same frozen credit that checkout uses")
			require.Contains(t, checkout.Body.String(), "\"message\":\"success\"")
			require.EqualValues(t, 1, externalRequests.Load())
			require.Len(t, orders, 1)
			require.NotNil(t, orders[0].CreditedQuota)
			assert.Equal(t, 2833330, *orders[0].CreditedQuota, "preserve the existing Stripe float multiplication and final integer rounding")
			for range 2 {
				callback := httptest.NewRecorder()
				router.ServeHTTP(callback, stripeCheckoutPaymentRequest(t, keys, "cs_rounding_fixture", "", 4250))
				assert.Equal(t, http.StatusOK, callback.Code)
			}
			var invitee, inviter model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, common.MaxWalletQuota, invitee.Quota)
			assert.Equal(t, 283340, inviter.AffQuota)
			var facts []model.ReferralRebate
			require.NoError(t, model.DB.Find(&facts).Error)
			require.Len(t, facts, 1)
			assert.EqualValues(t, 2833330, facts[0].CreditedQuota)
			assert.EqualValues(t, 283333, facts[0].RewardQuota)
			t.Logf("quote=%s frozen_credit=%d wallet=%d rebate=%d facts=%d", quote.Body.String(), *orders[0].CreditedQuota, invitee.Quota, facts[0].RewardQuota, len(facts))
		})
	}
}

func TestWalletStripeRejectsNonFiniteCreditBeforeCheckout(t *testing.T) {
	router, _ := walletCheckoutFixture(t)
	oldBackend := stripe.GetBackend(stripe.APIBackend)
	t.Cleanup(func() { stripe.SetBackend(stripe.APIBackend, oldBackend) })
	var externalRequests atomic.Int32
	transport := walletCheckoutTransport(func(*http.Request) (*http.Response, error) {
		externalRequests.Add(1)
		return nil, errors.New("unexpected provider request for invalid credit")
	})
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{HTTPClient: &http.Client{Transport: transport}, MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false)}))
	require.NoError(t, common.UpdateTopupGroupRatioByJSONString("{\"default\":1e308}"))
	common.QuotaPerUnit = 500000
	router.POST("/quote", func(c *gin.Context) { c.Set("id", 902) }, RequestStripeAmount)
	router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestStripePay)
	for _, path := range []string{"/quote", "/checkout"} {
		t.Run(path, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{\"amount\":17,\"payment_method\":\"stripe\"}"))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			if assert.NotPanics(t, func() { router.ServeHTTP(response, request) }) {
				assert.Equal(t, http.StatusOK, response.Code)
				assert.Contains(t, response.Body.String(), "Top-up quota exceeds the range the system can represent")
			}
			var orders int64
			require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&orders).Error)
			assert.Zero(t, orders)
			assert.Zero(t, externalRequests.Load())
		})
	}
}

// Quote endpoints must not reject the one-cent boundary accepted by the
// checkout endpoints. Provider-specific quantities and credit remain unchanged.
func TestWalletEpayTokenMinimumMustFitWallet(t *testing.T) {
	router, _ := walletCheckoutFixture(t)
	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeTokens
	router.POST("/quote", func(c *gin.Context) { c.Set("id", 902) }, RequestAmount)
	router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestEpay)
	for _, tc := range []struct {
		quotaPerUnit float64
		message      string
		orders       int64
	}{
		{1e16, "error", 0},
		{common.MaxWalletQuota, "success", 1},
	} {
		common.QuotaPerUnit = tc.quotaPerUnit
		for _, path := range []string{"/quote", "/checkout"} {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"amount":9007199254740991,"payment_method":"alipay"}`)))
			var result struct{ Message string }
			require.NoError(t, common.Unmarshal(w.Body.Bytes(), &result))
			assert.Equal(t, tc.message, result.Message, path)
		}
		var orders int64
		require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&orders).Error)
		assert.Equal(t, tc.orders, orders)
	}
}

func TestWalletCheckoutMinimumChargeQuoteMatchesCheckout(t *testing.T) {
	for _, provider := range []string{model.PaymentProviderEpay, model.PaymentProviderStripe, model.PaymentProviderWaffo, model.PaymentProviderWaffoPancake} {
		t.Run(provider, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			oldStripePrice, oldWaffoPrice := setting.StripeUnitPrice, setting.WaffoUnitPrice
			oldWaffoMin := setting.WaffoMinTopUp
			t.Cleanup(func() {
				setting.StripeUnitPrice, setting.WaffoUnitPrice = oldStripePrice, oldWaffoPrice
				setting.WaffoMinTopUp = oldWaffoMin
			})
			setting.WaffoMinTopUp = 1
			handler := RequestAmount
			switch provider {
			case model.PaymentProviderStripe:
				handler = RequestStripeAmount
			case model.PaymentProviderWaffo:
				handler = RequestWaffoAmount
			case model.PaymentProviderWaffoPancake:
				handler = RequestWaffoPancakeAmount
			}
			router.POST("/quote", func(c *gin.Context) { c.Set("id", 902) }, handler)
			for _, price := range []float64{0.009, 0.01} {
				operation_setting.Price, setting.StripeUnitPrice = price, price
				setting.WaffoUnitPrice, setting.WaffoPancakeUnitPrice = price, price
				request := httptest.NewRequest(http.MethodPost, "/quote", strings.NewReader(`{"amount":1}`))
				request.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				if price < 0.01 {
					assert.Contains(t, recorder.Body.String(), `"message":"error"`)
				} else {
					assert.JSONEq(t, `{"message":"success","data":"0.01"}`, recorder.Body.String())
				}
			}
			var count int64
			require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&count).Error)
			assert.Zero(t, count, "quoting cannot create a payment order")
			t.Run("finite_price_overflow", func(t *testing.T) {
				oldOptions, oldClient := common.OptionMap, http.DefaultClient
				oldWaffoKey := setting.WaffoPrivateKey
				common.OptionMap = make(map[string]string)
				t.Cleanup(func() {
					common.OptionMap, http.DefaultClient = oldOptions, oldClient
					setting.WaffoPrivateKey = oldWaffoKey
					operation_setting.Price, setting.StripeUnitPrice, setting.WaffoUnitPrice, setting.WaffoPancakeUnitPrice = 0.01, 0.01, 0.01, 0.01
				})
				key, checkout := "Price", RequestEpay
				paths := []string{"/quote", "/overflow-checkout"}
				if provider == model.PaymentProviderStripe {
					key = "StripeUnitPrice"
					// StripeUnitPrice is a display quote; checkout uses the configured product quantity.
					paths = paths[:1]
				} else if provider == model.PaymentProviderWaffo {
					key, checkout = "WaffoUnitPrice", RequestWaffoPay
					// The SDK owns its transport. This offline guard only applies
					// if the regression reaches construction after creating an order.
					setting.WaffoPrivateKey = "invalid-local-fixture-key"
				} else if provider == model.PaymentProviderWaffoPancake {
					key, checkout = "WaffoPancakeUnitPrice", RequestWaffoPancakePay
				}
				// The configuration itself is finite and permitted; only the
				// amount * price result is outside the payment representation.
				require.NoError(t, model.UpdateOption(key, "1e308"))
				var externalRequests atomic.Int32
				http.DefaultClient = &http.Client{Transport: walletCheckoutTransport(func(*http.Request) (*http.Response, error) {
					externalRequests.Add(1)
					return nil, errors.New("unexpected external request for overflowing payment")
				})}
				router.POST("/overflow-checkout", func(c *gin.Context) { c.Set("id", 902) }, checkout)
				for _, path := range paths {
					request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"amount":100,"payment_method":"alipay"}`))
					request.Header.Set("Content-Type", "application/json")
					response := httptest.NewRecorder()
					assert.NotPanics(t, func() { router.ServeHTTP(response, request) })
					assert.Contains(t, response.Body.String(), `"message":"error"`)
					assert.Contains(t, response.Body.String(), "Invalid top-up amount")
				}
				require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&count).Error)
				assert.Zero(t, count)
				assert.Zero(t, externalRequests.Load())
			})
			if provider != model.PaymentProviderEpay {
				return
			}
			// Epay prepares/signs checkout locally. Verify the same minimum through
			// its actual checkout and callback without making an external payment.
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestEpay)
			request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":1,"payment_method":"alipay"}`))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			assert.Contains(t, recorder.Body.String(), `"message":"success"`)
			var order model.TopUp
			require.NoError(t, model.DB.First(&order).Error)
			assert.Equal(t, 0.01, order.Money)
			require.NotNil(t, order.CreditedQuota)
			assert.Equal(t, 10, *order.CreditedQuota)
			for range 2 {
				recorder = httptest.NewRecorder()
				router.ServeHTTP(recorder, walletWebhookRequest(t, keys, provider, order.TradeNo, "0.01", true))
				assert.Equal(t, "success", recorder.Body.String())
			}
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Zero(t, buyer.Quota)
			assert.Equal(t, 8, inviter.AffQuota)
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&count).Error)
			assert.EqualValues(t, 1, count)
		})
	}
}

func TestWalletWaffoFrozenMerchantGuardsSignedNotifications(t *testing.T) {
	for _, tc := range []struct {
		name          string
		merchant      string
		orderStatus   string
		legacy        bool
		lookupFailure bool
		wantStatus    string
		wantMessage   string
	}{
		{name: "different_merchant_paid", merchant: "merchant_other", orderStatus: "PAY_SUCCESS", wantStatus: common.TopUpStatusPending, wantMessage: "failed"},
		{name: "different_merchant_closed", merchant: "merchant_other", orderStatus: "ORDER_CLOSE", wantStatus: common.TopUpStatusPending, wantMessage: "failed"},
		{name: "frozen_merchant_after_config_change", merchant: "merchant_at_checkout", orderStatus: "PAY_SUCCESS", wantStatus: common.TopUpStatusSuccess, wantMessage: "success"},
		{name: "frozen_merchant_close_after_config_change", merchant: "merchant_at_checkout", orderStatus: "ORDER_CLOSE", wantStatus: common.TopUpStatusFailed, wantMessage: "success"},
		{name: "legacy_without_snapshot", merchant: "merchant_at_checkout", orderStatus: "PAY_SUCCESS", legacy: true, wantStatus: common.TopUpStatusSuccess, wantMessage: "success"},
		{name: "notification_without_merchant", orderStatus: "PAY_SUCCESS", wantStatus: common.TopUpStatusSuccess, wantMessage: "success"},
		{name: "lookup_failure_is_retryable", merchant: "merchant_at_checkout", orderStatus: "PAY_SUCCESS", lookupFailure: true, wantStatus: common.TopUpStatusPending, wantMessage: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			oldMerchant := setting.WaffoMerchantId
			setting.WaffoMerchantId = "merchant_after_config_change"
			t.Cleanup(func() { setting.WaffoMerchantId = oldMerchant })
			order := walletWebhookOrder(t, model.PaymentProviderWaffo, "merchant_bound_order")
			if !tc.legacy {
				require.NoError(t, model.DB.Model(order).Update("waffo_merchant_id", "merchant_at_checkout").Error)
			}
			result := map[string]any{"merchantOrderId": order.TradeNo, "paymentRequestId": order.TradeNo, "orderStatus": tc.orderStatus, "orderAmount": "90.00", "orderCurrency": "USD"}
			if tc.merchant != "" {
				result["merchantInfo"] = map[string]any{"merchantId": tc.merchant}
			}
			payload := map[string]any{"eventType": "PAYMENT_NOTIFICATION", "result": result}
			callbackName := "test:waffo_merchant_lookup_failure"
			if tc.lookupFailure {
				require.NoError(t, model.DB.Callback().Query().Before("gorm:query").Register(callbackName, func(tx *gorm.DB) {
					if tx.Statement.Table == "top_ups" {
						tx.AddError(errors.New("injected topup merchant lookup outage"))
					}
				}))
			}
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, model.PaymentProviderWaffo, payload))
			if tc.lookupFailure {
				require.NoError(t, model.DB.Callback().Query().Remove(callbackName))
			}
			assert.Equal(t, http.StatusOK, recorder.Code)
			assert.JSONEq(t, fmt.Sprintf(`{"message":%q}`, tc.wantMessage), recorder.Body.String())
			assert.True(t, waffoutils.Verify(recorder.Body.String(), recorder.Header().Get("X-SIGNATURE"), keys.PublicKey))
			var persisted model.TopUp
			require.NoError(t, model.DB.First(&persisted, order.Id).Error)
			assert.Equal(t, tc.wantStatus, persisted.Status)
			if !tc.legacy {
				require.NotNil(t, persisted.WaffoMerchantID)
				assert.Equal(t, "merchant_at_checkout", *persisted.WaffoMerchantID)
			}
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			var facts int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			if tc.wantStatus == common.TopUpStatusSuccess {
				assert.Equal(t, 990, buyer.Quota)
				assert.Equal(t, 107, inviter.AffQuota)
				assert.EqualValues(t, 1, facts)
			} else {
				assert.Equal(t, -10, buyer.Quota)
				assert.Equal(t, 7, inviter.AffQuota)
				assert.Zero(t, facts)
			}
			// Retrying an accepted order or a failed lookup must not credit twice.
			if tc.wantStatus == common.TopUpStatusSuccess || tc.lookupFailure {
				for range 2 {
					recorder = httptest.NewRecorder()
					router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, model.PaymentProviderWaffo, payload))
					assert.JSONEq(t, `{"message":"success"}`, recorder.Body.String())
				}
				require.NoError(t, model.DB.First(&buyer, 902).Error)
				require.NoError(t, model.DB.First(&inviter, 901).Error)
				assert.Equal(t, 990, buyer.Quota)
				assert.Equal(t, 107, inviter.AffQuota)
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
				assert.EqualValues(t, 1, facts)
			}
			encoded, err := common.Marshal(persisted)
			require.NoError(t, err)
			assert.NotContains(t, string(encoded), "merchant_at_checkout", "the private settlement snapshot must not be added to public topup records")
		})
	}
}

// Creem's documented checkout OrderEntity requires amount but makes
// amount_paid optional (docs.creem.io/api-reference/endpoint/get-checkout).
// Exercise the actual signed HTTP handler and assert
// durable principal/rebate facts; a valid amount alone never proves payment.
func TestWalletCreemOptionalPaidAmountPreservesDocumentedCheckout(t *testing.T) {
	for _, tc := range []struct {
		name             string
		amounts          map[string]any
		checkoutFields   map[string]any
		eventType        string
		status           string
		invalidSignature bool
		wantSuccess      bool
	}{
		{name: "documented_order_amount", amounts: map[string]any{"amount": 9000}, wantSuccess: true},
		{name: "one_wallet_unit", amounts: map[string]any{"amount": 9000}, checkoutFields: map[string]any{"units": 1}, wantSuccess: true},
		{name: "multiple_wallet_units", amounts: map[string]any{"amount": 9000}, checkoutFields: map[string]any{"units": 2}},
		{name: "zero_wallet_units", amounts: map[string]any{"amount": 9000}, checkoutFields: map[string]any{"units": 0}},
		{name: "non_checkout_resource", amounts: map[string]any{"amount": 9000}, checkoutFields: map[string]any{"object": "subscription"}},
		{name: "non_order_resource", amounts: map[string]any{"amount": 9000, "object": "refund"}},
		{name: "product_reference", amounts: map[string]any{"amount": 9000}, checkoutFields: map[string]any{"product": "prod_documented"}, wantSuccess: true},
		{name: "customer_reference", amounts: map[string]any{"amount_paid": 9000}, checkoutFields: map[string]any{"customer": "cust_documented"}, wantSuccess: true},
		{name: "numeric_metadata", amounts: map[string]any{"amount_paid": 0}, checkoutFields: map[string]any{"metadata": map[string]any{"visitCount": 42}}, wantSuccess: true},
		{name: "unrelated_subscription_event", eventType: "subscription.active", checkoutFields: map[string]any{"object": "subscription", "product": "prod_documented", "metadata": map[string]any{"visitCount": 42}}},
		{name: "unrelated_event_with_order_reference", eventType: "refund.created", checkoutFields: map[string]any{"object": "refund", "order": "ord_documented"}},
		{name: "conflicting_product_reference", amounts: map[string]any{"amount_paid": 9000}, checkoutFields: map[string]any{"product": "prod_different"}},
		{name: "conflicting_expanded_product", amounts: map[string]any{"amount_paid": 9000}, checkoutFields: map[string]any{"product": map[string]any{"id": "prod_documented", "billing_type": "recurring"}}},
		{name: "one_time_order_with_subscription", amounts: map[string]any{"amount_paid": 9000}, checkoutFields: map[string]any{"subscription": "sub_fixture"}},
		{name: "checkout_still_processing", amounts: map[string]any{"amount_paid": 9000}, checkoutFields: map[string]any{"status": "processing"}},
		{name: "existing_paid_amount", amounts: map[string]any{"amount_paid": 9000}, wantSuccess: true},
		{name: "whole_cents_in_exponent_notation", amounts: map[string]any{"amount_paid": json.Number("9e3")}, wantSuccess: true},
		{name: "whole_units_and_expanded_product_price", amounts: map[string]any{"amount": json.Number("9000.00"), "tax_amount": json.Number("2.5e1")}, checkoutFields: map[string]any{"units": json.Number("1.0"), "product": map[string]any{"id": "prod_documented", "price": json.Number("9000.0")}}, wantSuccess: true},
		{name: "fraction_below_float_precision", amounts: map[string]any{"amount_paid": json.Number("9000.000000000000001")}},
		{name: "numeric_string_is_not_an_amount", amounts: map[string]any{"amount_paid": "9000"}},
		{name: "explicit_free_paid_order", amounts: map[string]any{"amount": 0}, wantSuccess: true},
		{name: "paid_amount_zero_with_discount", amounts: map[string]any{"amount": 9000, "amount_paid": 0}, wantSuccess: true},
		{name: "missing_both_amounts"},
		{name: "null_both_amounts", amounts: map[string]any{"amount": nil, "amount_paid": nil}},
		{name: "negative_order_amount", amounts: map[string]any{"amount": -1}},
		{name: "negative_paid_amount_does_not_fall_back", amounts: map[string]any{"amount": 9000, "amount_paid": -1}},
		{name: "malformed_paid_amount_does_not_fall_back", amounts: map[string]any{"amount": 9000, "amount_paid": "invalid"}},
		{name: "fractional_paid_amount_does_not_fall_back", amounts: map[string]any{"amount": 9000, "amount_paid": 0.5}},
		{name: "overflow_paid_amount_does_not_fall_back", amounts: map[string]any{"amount": 9000, "amount_paid": json.Number("9223372036854775808")}},
		{name: "malformed_order_amount", amounts: map[string]any{"amount": "invalid"}},
		{name: "fractional_order_amount", amounts: map[string]any{"amount": 0.5}},
		{name: "overflow_order_amount", amounts: map[string]any{"amount": json.Number("9223372036854775808")}},
		{name: "unpaid_order_amount", amounts: map[string]any{"amount": 9000}, status: "pending"},
		{name: "invalid_signature", amounts: map[string]any{"amount": 9000}, invalidSignature: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			topUp := walletWebhookOrder(t, model.PaymentProviderCreem, "creem-optional-amount-paid")
			order := map[string]any{
				"id": "ord_documented", "mode": "test", "object": "order", "product": "prod_documented",
				"currency": "USD", "status": "paid", "type": "onetime",
				"created_at": "2026-10-20T00:00:00Z", "updated_at": "2026-10-20T00:00:00Z",
			}
			if tc.status != "" {
				order["status"] = tc.status
			}
			for key, value := range tc.amounts {
				order[key] = value
			}
			payload := map[string]any{
				"id": "evt_documented_optional_amount_paid", "eventType": "checkout.completed", "created_at": time.Now().UnixMilli(),
				"object": map[string]any{
					"id": "ch_documented", "mode": "test", "object": "checkout", "status": "completed", "request_id": topUp.TradeNo, "order": order,
					"customer": map[string]any{"email": "receipt@example.invalid"},
					"product": map[string]any{
						"id": "prod_documented", "mode": "test", "object": "product", "name": "Wallet credits", "description": "Wallet credits",
						"price": 9000, "currency": "USD", "billing_type": "onetime", "billing_period": "once", "status": "active", "tax_mode": "inclusive", "tax_category": "saas",
						"created_at": "2026-10-20T00:00:00Z", "updated_at": "2026-10-20T00:00:00Z",
					},
				},
			}
			if tc.eventType != "" {
				payload["eventType"] = tc.eventType
				payload["object"] = tc.checkoutFields
			} else {
				maps.Copy(payload["object"].(map[string]any), tc.checkoutFields)
			}
			request := signedWalletWebhookRequest(t, keys, model.PaymentProviderCreem, payload)
			if tc.invalidSignature {
				request.Header.Set(CreemSignatureHeader, "invalid")
			}
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			if tc.wantSuccess {
				require.Equal(t, http.StatusOK, recorder.Code)
				require.NoError(t, model.DB.First(topUp, topUp.Id).Error)
				require.Equal(t, common.TopUpStatusSuccess, topUp.Status, "the webhook itself must complete the order")
				audit, err := topUp.GetSettlementAudit()
				require.NoError(t, err)
				require.NotNil(t, audit)
				assert.Equal(t, "payment", audit.Source)
				// The optional amount is validation/logging only. It must neither
				// reprice the frozen 1000 quota nor change the 100 quota rebate.
				common.QuotaPerUnit = 20
				replay := httptest.NewRecorder()
				router.ServeHTTP(replay, signedWalletWebhookRequest(t, keys, model.PaymentProviderCreem, payload))
				assert.Equal(t, http.StatusOK, replay.Code)
				require.NoError(t, model.ManualCompleteTopUp(topUp.TradeNo, "127.0.0.1", model.TopUpSettlementOperator{ID: 999, Username: "manual_fixture_admin", Role: common.RoleAdminUser, AuthMethod: "session", RequestID: "manual-fixture-request"}))
			} else if tc.status == "pending" || tc.eventType != "" {
				assert.Equal(t, http.StatusOK, recorder.Code)
			} else {
				assert.GreaterOrEqual(t, recorder.Code, http.StatusBadRequest)
			}
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			require.NoError(t, model.DB.First(topUp, topUp.Id).Error)
			var facts []model.ReferralRebate
			require.NoError(t, model.DB.Find(&facts).Error)
			if tc.wantSuccess {
				assert.Equal(t, 990, buyer.Quota)
				assert.Equal(t, 107, inviter.AffQuota)
				assert.Equal(t, 111, inviter.AffHistoryQuota)
				assert.Equal(t, common.TopUpStatusSuccess, topUp.Status)
				assert.Empty(t, buyer.Email, "settling a receipt must not bind an account email")
				require.Len(t, facts, 1)
				assert.EqualValues(t, 1000, facts[0].CreditedQuota)
				assert.EqualValues(t, 100, facts[0].RewardQuota)
			} else {
				assert.Equal(t, -10, buyer.Quota)
				assert.Equal(t, 7, inviter.AffQuota)
				assert.Equal(t, 11, inviter.AffHistoryQuota)
				assert.Equal(t, common.TopUpStatusPending, topUp.Status)
				assert.Zero(t, topUp.CompleteTime)
				assert.Empty(t, facts)
			}
		})
	}

	t.Run("subscription_dispatch_unchanged", func(t *testing.T) {
		router, keys := walletWebhookFixture(t)
		sqlDB, err := model.DB.DB()
		require.NoError(t, err)
		sqlDB.SetMaxOpenConns(2)
		require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}, &model.UserSubscription{}))
		plan := model.SubscriptionPlan{Id: 904, Title: "Creem dispatch fixture", CreemProductId: "prod_subscription", PriceAmount: 100, Enabled: true, DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1}
		require.NoError(t, model.DB.Create(&plan).Error)
		model.InvalidateSubscriptionPlanCache(plan.Id)
		t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(plan.Id) })
		_, err = model.GetSubscriptionPlanById(plan.Id)
		require.NoError(t, err)
		oldTransport := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = oldTransport })
		http.DefaultTransport = walletCheckoutTransport(func(r *http.Request) (*http.Response, error) {
			var req CreemCheckoutRequest
			require.NoError(t, common.DecodeJson(r.Body, &req))
			require.Equal(t, plan.CreemProductId, req.ProductId)
			body := fmt.Sprintf(`{"request_id":%q,"product":{"id":"prod_subscription","billing_type":"recurring","currency":"USD","price":10000},"checkout_url":"https://checkout.example.invalid/plan"}`, req.RequestId)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		router.POST("/subscription-pay", func(c *gin.Context) { c.Set("id", 902) }, SubscriptionRequestCreemPay)
		created := httptest.NewRecorder()
		router.ServeHTTP(created, httptest.NewRequest(http.MethodPost, "/subscription-pay", strings.NewReader(`{"plan_id":904}`)))
		var order model.SubscriptionOrder
		require.NoError(t, model.DB.First(&order).Error)
		require.JSONEq(t, fmt.Sprintf(`{"message":"success","data":{"order_id":%q,"checkout_url":"https://checkout.example.invalid/plan"}}`, order.TradeNo), created.Body.String())
		payload := map[string]any{"id": "evt_subscription", "eventType": "checkout.completed", "object": map[string]any{
			"request_id": order.TradeNo, "order": map[string]any{"id": "ord_subscription", "amount": 9000, "status": "paid", "type": "recurring", "currency": "USD"},
			"product": "prod_subscription", "customer": map[string]any{"id": "cust_receipt", "external_id": "not-part-of-stored-receipt"},
			"subscription": map[string]any{"id": "sub_receipt", "metadata": map[string]any{"internal": "not-part-of-stored-receipt"}},
			"metadata":     map[string]any{"sequence": json.Number("9007199254740993")},
		}}
		for range 2 {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, signedWalletWebhookRequest(t, keys, model.PaymentProviderCreem, payload))
			require.Equal(t, http.StatusOK, recorder.Code)
		}
		require.NoError(t, model.DB.First(&order, order.Id).Error)
		assert.Equal(t, common.TopUpStatusSuccess, order.Status)
		var receipt struct {
			Object struct {
				Product      json.RawMessage            `json:"product"`
				Customer     map[string]json.RawMessage `json:"customer"`
				Metadata     map[string]json.RawMessage `json:"metadata"`
				Subscription json.RawMessage            `json:"subscription"`
				Units        json.RawMessage            `json:"units"`
			} `json:"object"`
		}
		require.NoError(t, common.UnmarshalJsonStr(order.ProviderPayload, &receipt))
		assert.JSONEq(t, `"prod_subscription"`, string(receipt.Object.Product))
		assert.JSONEq(t, `"cust_receipt"`, string(receipt.Object.Customer["id"]))
		assert.NotContains(t, receipt.Object.Customer, "external_id")
		assert.Nil(t, receipt.Object.Subscription)
		assert.JSONEq(t, "0", string(receipt.Object.Units), "keep the legacy subscription receipt when units are omitted")
		assert.Equal(t, "9007199254740993", string(receipt.Object.Metadata["sequence"]))
		var subscriptions, rebates int64
		require.NoError(t, model.DB.Model(&model.UserSubscription{}).Count(&subscriptions).Error)
		assert.EqualValues(t, 1, subscriptions)
		require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
		assert.Zero(t, rebates)
		var buyer, inviter model.User
		require.NoError(t, model.DB.First(&buyer, 902).Error)
		require.NoError(t, model.DB.First(&inviter, 901).Error)
		assert.Equal(t, -10, buyer.Quota)
		assert.Equal(t, 7, inviter.AffQuota)
	})
}

func TestWalletDisplayOptionFailedSavePreservesCheckoutUnits(t *testing.T) {
	for _, option := range []struct{ key, initial, replacement string }{
		{"general_setting.quota_display_type", "USD", "TOKENS"},
		{"DisplayInCurrencyEnabled", "true", "false"},
	} {
		t.Run(option.key, func(t *testing.T) {
			router, _ := walletCheckoutFixture(t)
			require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}))
			oldOptions := common.OptionMap
			common.OptionMap = make(map[string]string)
			t.Cleanup(func() { common.OptionMap = oldOptions })
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 901).Updates(map[string]any{"role": common.RoleRootUser, "auth_version": 1, "group": "default"}).Error)
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 902).Updates(map[string]any{"role": common.RoleCommonUser, "auth_version": 1, "group": "default"}).Error)
			_, rootToken := createAccessTokenTestSession(t, 901, "display-units-root")
			_, userToken := createAccessTokenTestSession(t, 902, "display-units-user")
			router.PUT("/api/option/", middleware.RootAuth(), UpdateOption)
			router.POST("/api/user/amount", middleware.DisableCache(), middleware.UserAuth(), RequestAmount)
			router.POST("/api/user/pay", middleware.DisableCache(), middleware.UserAuth(), RequestEpay)
			initialBody, err := common.Marshal(map[string]string{"key": option.key, "value": option.initial})
			require.NoError(t, err)
			initial := accessTokenRequest(router, http.MethodPut, "/api/option/", rootToken, "", string(initialBody))
			require.Contains(t, initial.Body.String(), `"success":true`)
			before := accessTokenRequest(router, http.MethodPost, "/api/user/amount", userToken, "", `{"amount":100}`)
			require.Contains(t, before.Body.String(), `"data":"100.00"`)

			switch common.MainDatabaseType() {
			case common.DatabaseTypeSQLite:
				require.NoError(t, model.DB.Exec("CREATE TRIGGER wallet_display_failure BEFORE UPDATE ON options BEGIN SELECT RAISE(FAIL, 'wallet display write rejected'); END").Error)
			case common.DatabaseTypeMySQL:
				require.NoError(t, model.DB.Exec("CREATE TRIGGER wallet_display_failure BEFORE UPDATE ON options FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'wallet display write rejected'").Error)
			case common.DatabaseTypePostgreSQL:
				require.NoError(t, model.DB.Exec("CREATE FUNCTION wallet_display_failure() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'wallet display write rejected'; END; $$ LANGUAGE plpgsql").Error)
				require.NoError(t, model.DB.Exec("CREATE TRIGGER wallet_display_failure BEFORE UPDATE ON options FOR EACH ROW EXECUTE PROCEDURE wallet_display_failure()").Error)
			default:
				require.FailNow(t, "wallet display test requires SQLite, MySQL, or PostgreSQL")
			}
			failures := 0
			require.NoError(t, model.DB.Callback().Update().After("gorm:update").Register("fixture:wallet_display_failed_write", func(tx *gorm.DB) {
				if tx.Statement.Table == "options" && tx.Error != nil {
					failures++
					assert.ErrorContains(t, tx.Error, "wallet display write rejected")
				}
			}))
			t.Cleanup(func() { _ = model.DB.Callback().Update().Remove("fixture:wallet_display_failed_write") })
			replacementBody, err := common.Marshal(map[string]string{"key": option.key, "value": option.replacement})
			require.NoError(t, err)
			failed := accessTokenRequest(router, http.MethodPut, "/api/option/", rootToken, "", string(replacementBody))
			require.Equal(t, 1, failures, "the authenticated save must reach the real failing SQL trigger")
			require.NoError(t, model.DB.Callback().Update().Remove("fixture:wallet_display_failed_write"))
			dropTrigger := "DROP TRIGGER wallet_display_failure"
			if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
				dropTrigger += " ON options"
			}
			require.NoError(t, model.DB.Exec(dropTrigger).Error)

			var stored model.Option
			require.NoError(t, model.DB.Where(&model.Option{Key: option.key}).First(&stored).Error)
			quote := accessTokenRequest(router, http.MethodPost, "/api/user/amount", userToken, "", `{"amount":100}`)
			checkout := accessTokenRequest(router, http.MethodPost, "/api/user/pay", userToken, "", `{"amount":100,"payment_method":"alipay"}`)
			require.Contains(t, checkout.Body.String(), `"message":"success"`)
			var original model.TopUp
			require.NoError(t, model.DB.First(&original).Error)
			require.NotNil(t, original.CreditedQuota)
			t.Logf("failed save success=%t durable=%q effective=%q quote=%s frozen_money=%v frozen_quota=%d", strings.Contains(failed.Body.String(), `"success":true`), stored.Value, operation_setting.GetQuotaDisplayType(), quote.Body.String(), original.Money, *original.CreditedQuota)
			assert.Contains(t, failed.Body.String(), `"success":false`)
			assert.Equal(t, option.initial, stored.Value)
			assert.Equal(t, option.initial, common.OptionMap[option.key])
			assert.Equal(t, operation_setting.QuotaDisplayTypeUSD, operation_setting.GetQuotaDisplayType())
			assert.Contains(t, quote.Body.String(), `"data":"100.00"`)
			assert.Equal(t, 100.0, original.Money)
			assert.Equal(t, 1000, *original.CreditedQuota)

			// A second-row SQL failure must also roll back the first display
			// representation. Both statements run against the real database.
			updates, completedWrites := 0, 0
			require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("fixture:second_display_write", func(tx *gorm.DB) {
				if tx.Statement.Table == "options" {
					updates++
					if updates == 2 {
						row, ok := tx.Statement.Dest.(*model.Option)
						require.True(t, ok)
						tx.Statement.AddClause(clause.Where{Exprs: []clause.Expression{clause.Eq{Column: clause.Column{Name: "key"}, Value: row.Key}}})
						tx.Statement.AddClause(clause.Set{{Column: clause.Column{Name: "fixture_missing_display_column"}, Value: "fail"}})
					}
				}
			}))
			require.NoError(t, model.DB.Callback().Update().After("gorm:update").Register("fixture:display_completed_write", func(tx *gorm.DB) {
				if tx.Statement.Table == "options" && tx.Error == nil && tx.RowsAffected == 1 {
					completedWrites++
				}
			}))
			secondFailed := accessTokenRequest(router, http.MethodPut, "/api/option/", rootToken, "", string(replacementBody))
			require.NoError(t, model.DB.Callback().Update().Remove("fixture:second_display_write"))
			require.NoError(t, model.DB.Callback().Update().Remove("fixture:display_completed_write"))
			assert.Equal(t, 2, updates)
			assert.Equal(t, 1, completedWrites, "the first actual SQL write must finish before the second SQL failure")
			assert.Contains(t, secondFailed.Body.String(), `"success":false`)
			assert.Contains(t, secondFailed.Body.String(), "fixture_missing_display_column")
			for key, want := range map[string]string{"general_setting.quota_display_type": "USD", "DisplayInCurrencyEnabled": "true"} {
				var durable model.Option
				require.NoError(t, model.DB.Where(&model.Option{Key: key}).First(&durable).Error)
				assert.Equal(t, want, durable.Value)
				assert.Equal(t, want, common.OptionMap[key])
			}
			quote = accessTokenRequest(router, http.MethodPost, "/api/user/amount", userToken, "", `{"amount":100}`)
			assert.Contains(t, quote.Body.String(), `"data":"100.00"`)
			assert.Equal(t, operation_setting.QuotaDisplayTypeUSD, operation_setting.GetQuotaDisplayType())

			// The same intended save is safe to retry after SQL recovers. Its
			// changed input unit applies to new orders, never the frozen original.
			retried := accessTokenRequest(router, http.MethodPut, "/api/option/", rootToken, "", string(replacementBody))
			require.Contains(t, retried.Body.String(), `"success":true`)
			require.NoError(t, model.DB.Where(&model.Option{Key: option.key}).First(&stored).Error)
			assert.Equal(t, option.replacement, stored.Value)
			assert.Equal(t, operation_setting.QuotaDisplayTypeTokens, operation_setting.GetQuotaDisplayType())
			quote = accessTokenRequest(router, http.MethodPost, "/api/user/amount", userToken, "", `{"amount":100}`)
			assert.Contains(t, quote.Body.String(), `"data":"10.00"`)
			checkout = accessTokenRequest(router, http.MethodPost, "/api/user/pay", userToken, "", `{"amount":100,"payment_method":"alipay"}`)
			require.Contains(t, checkout.Body.String(), `"message":"success"`)
			var orders []model.TopUp
			require.NoError(t, model.DB.Order("id").Find(&orders).Error)
			require.Len(t, orders, 2)
			assert.Equal(t, original.TradeNo, orders[0].TradeNo)
			assert.Equal(t, original.Money, orders[0].Money)
			assert.Equal(t, *original.CreditedQuota, *orders[0].CreditedQuota)
			assert.NotEqual(t, original.TradeNo, orders[1].TradeNo)
			assert.Equal(t, 10.0, orders[1].Money)
			require.NotNil(t, orders[1].CreditedQuota)
			assert.Equal(t, 100, *orders[1].CreditedQuota)
			for _, order := range orders {
				assert.Equal(t, common.TopUpStatusPending, order.Status)
				assert.Zero(t, order.CompleteTime)
			}
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, -10, buyer.Quota)
			assert.Equal(t, 7, inviter.AffQuota)
			assert.Equal(t, 11, inviter.AffHistoryQuota)
			var rebates int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
			assert.Zero(t, rebates)
		})
	}
}

func TestWalletPaymentMethodRejectedSavePreservesPendingOrder(t *testing.T) {
	for _, scenario := range []struct {
		name, value string
		valid       bool
	}{
		{"invalid_json", `[`, false},
		{"wrong_value_type", `{"type":"alipay"}`, false},
		{"explicit_empty", `[]`, true},
		{"explicit_null", `null`, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}))
			oldOptions := common.OptionMap
			common.OptionMap = make(map[string]string)
			t.Cleanup(func() { common.OptionMap = oldOptions })
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 901).Updates(map[string]any{"role": common.RoleRootUser, "auth_version": 1, "group": "default"}).Error)
			_, rootToken := createAccessTokenTestSession(t, 901, "payment-method-root")
			router.PUT("/api/option/", middleware.RootAuth(), UpdateOption)
			initialMethods := `[{"type":"alipay"}]`
			initialBody, err := common.Marshal(map[string]string{"key": "PayMethods", "value": initialMethods})
			require.NoError(t, err)
			initial := accessTokenRequest(router, http.MethodPut, "/api/option/", rootToken, "", string(initialBody))
			require.Contains(t, initial.Body.String(), `"success":true`)
			original := walletWebhookOrder(t, model.PaymentProviderEpay, "payment-method-original")
			body, err := common.Marshal(map[string]string{"key": "PayMethods", "value": scenario.value})
			require.NoError(t, err)
			response := accessTokenRequest(router, http.MethodPut, "/api/option/", rootToken, "", string(body))
			assert.Contains(t, response.Body.String(), fmt.Sprintf(`"success":%t`, scenario.valid))
			var stored model.Option
			require.NoError(t, model.DB.Where(&model.Option{Key: "PayMethods"}).First(&stored).Error)
			wantedMethods := initialMethods
			if scenario.valid {
				wantedMethods = scenario.value
				router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestEpay)
				request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":21,"payment_method":"alipay"}`))
				request.Header.Set("Content-Type", "application/json")
				denied := httptest.NewRecorder()
				router.ServeHTTP(denied, request)
				require.Contains(t, denied.Body.String(), "Payment method does not exist")
			}
			t.Logf("attempt=%s durable=%q effective=%s", scenario.name, stored.Value, operation_setting.PayMethods2JsonString())
			assert.Equal(t, wantedMethods, stored.Value)
			assert.Equal(t, wantedMethods, common.OptionMap["PayMethods"])
			assert.JSONEq(t, wantedMethods, operation_setting.PayMethods2JsonString())
			for range 2 {
				notification := httptest.NewRecorder()
				router.ServeHTTP(notification, walletWebhookRequest(t, keys, model.PaymentProviderEpay, original.TradeNo, "100.00", true))
				assert.Equal(t, "success", notification.Body.String())
			}
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, 990, buyer.Quota)
			assert.Equal(t, 107, inviter.AffQuota)
			assert.Equal(t, 111, inviter.AffHistoryQuota)
			// Restore an explicitly disabled channel, or repeat the unchanged
			// valid configuration after a rejected save, then replay the same order.
			restored := accessTokenRequest(router, http.MethodPut, "/api/option/", rootToken, "", string(initialBody))
			require.Contains(t, restored.Body.String(), `"success":true`)
			for range 2 {
				notification := httptest.NewRecorder()
				router.ServeHTTP(notification, walletWebhookRequest(t, keys, model.PaymentProviderEpay, original.TradeNo, "100.00", true))
				assert.Equal(t, "success", notification.Body.String())
			}
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, 990, buyer.Quota)
			assert.Equal(t, 107, inviter.AffQuota)
			assert.Equal(t, 111, inviter.AffHistoryQuota)
			var orders []model.TopUp
			require.NoError(t, model.DB.Find(&orders).Error)
			require.Len(t, orders, 1)
			assert.Equal(t, original.TradeNo, orders[0].TradeNo)
			assert.Equal(t, common.TopUpStatusSuccess, orders[0].Status)
			assert.NotZero(t, orders[0].CompleteTime)
			require.NotNil(t, orders[0].CreditedQuota)
			assert.Equal(t, 1000, *orders[0].CreditedQuota)
			var rebates int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
			assert.EqualValues(t, 1, rebates)
		})
	}
}

func TestWalletPricingFailedSaveRetainsLastValidPrice(t *testing.T) {
	for _, scenario := range []struct {
		name, key, initial, value string
		failWrite                 bool
	}{
		{name: "invalid_json", value: `{"default":0.2`},
		{name: "partially_decodable", value: `{"default":0.2,"vip":"invalid"}`},
		{name: "database_write_fails", value: `{"default":0.2}`, failWrite: true},
		{name: "epay_price_database_write_fails", key: "Price", initial: "2", value: "0.2", failWrite: true},
		{name: "conversion_database_write_fails", key: "QuotaPerUnit", initial: "10", value: "100", failWrite: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			key, initialValue := scenario.key, scenario.initial
			if key == "" {
				key, initialValue = "TopupGroupRatio", `{"default":2}`
			}
			router, keys := walletCheckoutFixture(t)
			require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.AuditLog{}, &model.UserAccessToken{}))
			oldOptions := common.OptionMap
			common.OptionMap = make(map[string]string)
			t.Cleanup(func() { common.OptionMap = oldOptions })
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 901).Updates(map[string]any{"role": common.RoleRootUser, "auth_version": 1, "group": "default"}).Error)
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 902).Updates(map[string]any{"role": common.RoleCommonUser, "auth_version": 1, "group": "default"}).Error)
			_, rootToken := createAccessTokenTestSession(t, 901, "topup-ratio-root")
			_, userToken := createAccessTokenTestSession(t, 902, "topup-ratio-user")
			router.PUT("/api/option/", middleware.RootAuth(), UpdateOption)
			router.POST("/api/user/amount", middleware.DisableCache(), middleware.UserAuth(), RequestAmount)
			router.POST("/api/user/pay", middleware.DisableCache(), middleware.UserAuth(), RequestEpay)
			initialBody, err := common.Marshal(map[string]string{"key": key, "value": initialValue})
			require.NoError(t, err)
			denied := accessTokenRequest(router, http.MethodPut, "/api/option/", userToken, "", string(initialBody))
			require.Equal(t, http.StatusForbidden, denied.Code, denied.Body.String())
			initial := accessTokenRequest(router, http.MethodPut, "/api/option/", rootToken, "", string(initialBody))
			require.Contains(t, initial.Body.String(), `"success":true`)
			wantPrice, wantQuote, wantMoney := 2.0, `"data":"200.00"`, 200.0
			if key == "QuotaPerUnit" {
				wantPrice, wantQuote, wantMoney = 10, `"data":"100.00"`, 100
			}
			before := accessTokenRequest(router, http.MethodPost, "/api/user/amount", userToken, "", `{"amount":100}`)
			require.Contains(t, before.Body.String(), wantQuote)
			var failures atomic.Int32
			if scenario.failWrite {
				require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("fixture:topup_ratio_write_failure", func(tx *gorm.DB) {
					if tx.Statement.Table == "options" {
						failures.Add(1)
						tx.AddError(errors.New("isolated TopupGroupRatio write failure"))
					}
				}))
				t.Cleanup(func() { _ = model.DB.Callback().Update().Remove("fixture:topup_ratio_write_failure") })
			}
			failedBody, err := common.Marshal(map[string]string{"key": key, "value": scenario.value})
			require.NoError(t, err)
			response := accessTokenRequest(router, http.MethodPut, "/api/option/", rootToken, "", string(failedBody))
			if scenario.failWrite {
				require.EqualValues(t, 1, failures.Load())
				require.NoError(t, model.DB.Callback().Update().Remove("fixture:topup_ratio_write_failure"))
			}
			if !scenario.failWrite {
				// Option reloads use this parser directly, so a failed parse must
				// also leave the last complete effective price intact.
				require.Error(t, common.UpdateTopupGroupRatioByJSONString(scenario.value))
				assert.Equal(t, 2.0, common.GetTopupGroupRatio("default"))
			}
			var stored model.Option
			require.NoError(t, model.DB.Where(&model.Option{Key: key}).First(&stored).Error)
			quoted := accessTokenRequest(router, http.MethodPost, "/api/user/amount", userToken, "", `{"amount":100}`)
			checkout := accessTokenRequest(router, http.MethodPost, "/api/user/pay", userToken, "", `{"amount":100,"payment_method":"alipay"}`)
			require.Contains(t, checkout.Body.String(), `"message":"success"`)
			var order model.TopUp
			require.NoError(t, model.DB.First(&order).Error)
			effectivePrice := common.GetTopupGroupRatio("default")
			if key == "Price" {
				effectivePrice = operation_setting.Price
			} else if key == "QuotaPerUnit" {
				effectivePrice = common.QuotaPerUnit
			}
			t.Logf("observed save_response=%s persisted=%q effective_ratio=%v quote=%s order_money=%v credited_quota=%v", response.Body.String(), stored.Value, effectivePrice, quoted.Body.String(), order.Money, *order.CreditedQuota)
			assert.Contains(t, response.Body.String(), `"success":false`, "failed persistence must not claim success")
			assert.Equal(t, initialValue, stored.Value, "failed validation/write must retain durable previous pricing")
			assert.Equal(t, wantPrice, effectivePrice, "failed save must preserve effective pricing")
			assert.Contains(t, quoted.Body.String(), wantQuote)
			assert.Equal(t, wantMoney, order.Money)
			require.Equal(t, 1000, *order.CreditedQuota)
			paid := httptest.NewRecorder()
			router.ServeHTTP(paid, walletWebhookRequest(t, keys, model.PaymentProviderEpay, order.TradeNo, strconv.FormatFloat(order.Money, 'f', 2, 64), true))
			require.Equal(t, "success", paid.Body.String())
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			require.NoError(t, model.DB.First(&order, order.Id).Error)
			t.Logf("after local signed notification: charged=%v wallet=%d inviter_reward=%d status=%s", order.Money, buyer.Quota, inviter.AffQuota, order.Status)
			assert.Equal(t, 990, buyer.Quota)
			assert.Equal(t, 107, inviter.AffQuota)
			assert.Equal(t, common.TopUpStatusSuccess, order.Status)
		})
	}
}

func TestWalletTopupRatioSettingsPreserveDatabaseKeyAndValueContracts(t *testing.T) {
	router, _ := walletCheckoutFixture(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.AuditLog{}))
	previous := common.OptionMap
	common.OptionMap = make(map[string]string)
	t.Cleanup(func() { common.OptionMap = previous })
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 901).Updates(map[string]any{"role": common.RoleRootUser, "auth_version": 1, "group": "default"}).Error)
	_, credential := createAccessTokenTestSession(t, 901, "topup-ratio-settings-root")
	router.PUT("/api/option/", middleware.RootAuth(), UpdateOption)
	const ordinaryKey = "payment-regression-unrelated-option"
	for _, method := range []string{"single", "bulk"} {
		for _, key := range []string{"topupgroupratio", "TopupGroupRatio ", "TópupGroupRatio", "ＴopupGroupRatio"} {
			t.Run(method+"/"+key, func(t *testing.T) {
				require.NoError(t, model.UpdateOption("TopupGroupRatio", `{"default":2}`))
				require.NoError(t, model.UpdateOption(ordinaryKey, "before"))
				var matched model.Option
				lookup := model.DB.Where(&model.Option{Key: key}).First(&matched).Error
				require.True(t, lookup == nil || errors.Is(lookup, gorm.ErrRecordNotFound))
				protected := lookup == nil && matched.Key == "TopupGroupRatio"
				const malformed = `{"default":0.2,"vip":"invalid"}`
				if method == "single" {
					body, err := common.Marshal(map[string]string{"key": key, "value": malformed})
					require.NoError(t, err)
					response := accessTokenRequest(router, http.MethodPut, "/api/option/", credential, "", string(body))
					require.Equal(t, http.StatusOK, response.Code)
					if protected {
						assert.Contains(t, response.Body.String(), `"success":false`)
					} else {
						assert.Contains(t, response.Body.String(), `"success":true`)
					}
				} else {
					err := model.UpdateOptionsBulk(map[string]string{"TopupGroupRatio": `{"default":0.5}`, key: malformed, ordinaryKey: "after"})
					if protected {
						assert.Error(t, err)
					} else {
						require.NoError(t, err)
					}
				}
				var actual, ordinary model.Option
				require.NoError(t, model.DB.Where(&model.Option{Key: "TopupGroupRatio"}).First(&actual).Error)
				require.NoError(t, model.DB.Where(&model.Option{Key: ordinaryKey}).First(&ordinary).Error)
				expected, expectedRatio, expectedOrdinary := `{"default":2}`, 2.0, "before"
				if method == "bulk" && !protected {
					expected, expectedRatio, expectedOrdinary = `{"default":0.5}`, 0.5, "after"
				}
				assert.Equal(t, expected, actual.Value, "database-equivalent aliases cannot bypass recharge validation")
				assert.Equal(t, expectedRatio, common.GetTopupGroupRatio("default"))
				assert.Equal(t, expectedOrdinary, ordinary.Value, "alias rejection must leave the complete bulk write unchanged")
				assert.Equal(t, expectedOrdinary, common.OptionMap[ordinaryKey])
			})
		}
	}
	// This repair preserves the accepted recharge configuration policy. In
	// particular, null and an empty map still select the existing fallback.
	for _, value := range []string{"null", "{}", `{"default":0}`, `{"default":-1}`, `{"default":1.25}`} {
		t.Run("existing_value/"+value, func(t *testing.T) {
			body, err := common.Marshal(map[string]string{"key": "TopupGroupRatio", "value": value})
			require.NoError(t, err)
			response := accessTokenRequest(router, http.MethodPut, "/api/option/", credential, "", string(body))
			require.Contains(t, response.Body.String(), `"success":true`)
			var stored model.Option
			require.NoError(t, model.DB.Where(&model.Option{Key: "TopupGroupRatio"}).First(&stored).Error)
			assert.Equal(t, value, stored.Value)
			assert.JSONEq(t, value, common.TopupGroupRatio2JSONString())
			if value == "null" || value == "{}" {
				assert.Equal(t, 1.0, common.GetTopupGroupRatio("default"))
			}
		})
	}
}

func TestWalletTopupRatioFirstSaveAndHistoricalAliasReload(t *testing.T) {
	router, _ := walletCheckoutFixture(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.AuditLog{}))
	oldOptions := common.OptionMap
	common.OptionMap = make(map[string]string)
	t.Cleanup(func() { common.OptionMap = oldOptions })
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 901).Updates(map[string]any{"role": common.RoleRootUser, "auth_version": 1, "group": "default"}).Error)
	_, token := createAccessTokenTestSession(t, 901, "topup-first-key")
	router.PUT("/api/option/", middleware.RootAuth(), UpdateOption)
	const ordinaryKey = "topup-first-save-unrelated-option"
	for _, key := range []string{"topupgroupratio", "TopupGroupRatio ", "TópupGroupRatio", "ＴopupGroupRatio"} {
		t.Run(key, func(t *testing.T) {
			require.NoError(t, model.DB.Where(map[string]any{"key": []string{"TopupGroupRatio", key}}).Delete(&model.Option{}).Error)
			// Determine this fixture's real column equality independently of
			// the alias guard, then remove the row before the first request.
			require.NoError(t, model.DB.Create(&model.Option{Key: key, Value: `{"default":0.2}`}).Error)
			var matched model.Option
			lookup := model.DB.Where(&model.Option{Key: "TopupGroupRatio"}).First(&matched).Error
			require.True(t, lookup == nil || errors.Is(lookup, gorm.ErrRecordNotFound))
			equivalent := lookup == nil
			require.NoError(t, model.DB.Where(&model.Option{Key: key}).Delete(&model.Option{}).Error)
			body, err := common.Marshal(map[string]string{"key": key, "value": `{"default":0.2}`})
			require.NoError(t, err)
			response := accessTokenRequest(router, http.MethodPut, "/api/option/", token, "", string(body))
			if equivalent {
				assert.Contains(t, response.Body.String(), `"success":false`)
			} else {
				assert.Contains(t, response.Body.String(), `"success":true`)
			}
			var canonicalCount int64
			require.NoError(t, model.DB.Model(&model.Option{}).Where(&model.Option{Key: "TopupGroupRatio"}).Count(&canonicalCount).Error)
			assert.Zero(t, canonicalCount, "a first alias request cannot create an effective recharge configuration")

			// A pre-fix database may already contain the alias. An explicit,
			// valid canonical save must remain effective after normal startup.
			require.NoError(t, model.DB.Where(&model.Option{Key: key}).Delete(&model.Option{}).Error)
			require.NoError(t, model.DB.Create(&model.Option{Key: key, Value: `{"default":0.2}`}).Error)
			canonical, err := common.Marshal(map[string]string{"key": "TopupGroupRatio", "value": `{"default":2}`})
			require.NoError(t, err)
			saved := accessTokenRequest(router, http.MethodPut, "/api/option/", token, "", string(canonical))
			require.Contains(t, saved.Body.String(), `"success":true`)
			var stored model.Option
			require.NoError(t, model.DB.Where(&model.Option{Key: "TopupGroupRatio"}).First(&stored).Error)
			assert.Equal(t, "TopupGroupRatio", stored.Key)
			require.NoError(t, common.UpdateTopupGroupRatioByJSONString(`{"default":1}`))
			model.InitOptionMap()
			assert.Equal(t, 2.0, common.GetTopupGroupRatio("default"))

			// The entire first bulk save must also reject equivalent aliases,
			// regardless of map iteration order, without touching other keys.
			require.NoError(t, model.DB.Where(map[string]any{"key": []string{"TopupGroupRatio", key}}).Delete(&model.Option{}).Error)
			require.NoError(t, model.UpdateOption(ordinaryKey, "before"))
			require.NoError(t, common.UpdateTopupGroupRatioByJSONString(`{"default":1}`))
			err = model.UpdateOptionsBulk(map[string]string{"TopupGroupRatio": `{"default":2}`, key: `{"default":0.2,"vip":"invalid"}`, ordinaryKey: "after"})
			var ordinary model.Option
			require.NoError(t, model.DB.Where(&model.Option{Key: ordinaryKey}).First(&ordinary).Error)
			if equivalent {
				assert.Error(t, err)
				assert.Equal(t, "before", ordinary.Value)
				require.NoError(t, model.DB.Model(&model.Option{}).Where(&model.Option{Key: "TopupGroupRatio"}).Count(&canonicalCount).Error)
				assert.Zero(t, canonicalCount)
				assert.Equal(t, 1.0, common.GetTopupGroupRatio("default"))
			} else {
				require.NoError(t, err)
				assert.Equal(t, "after", ordinary.Value)
				assert.Equal(t, 2.0, common.GetTopupGroupRatio("default"))
			}
		})
	}
}

// Pause after a real commit releases its SQL connection, before the saving
// request can publish its price. This does not mock persistence or settlement.
type walletRatioCommitPool struct {
	gorm.ConnPool
	committed *atomic.Bool
	reached   chan struct{}
	release   chan struct{}
}

func (pool walletRatioCommitPool) BeginTx(ctx context.Context, options *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := pool.ConnPool.(gorm.TxBeginner).BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	return &walletRatioCommitTx{Tx: tx, pool: pool}, nil
}

type walletRatioCommitTx struct {
	*sql.Tx
	pool walletRatioCommitPool
}

func (tx walletRatioCommitTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.pool.committed.CompareAndSwap(false, true) {
		close(tx.pool.reached)
		<-tx.pool.release
	}
	return nil
}

func TestWalletPricingConcurrentSaveAndReloadKeepLatestPrice(t *testing.T) {
	for _, scenario := range []struct{ name, key, initial, latest string }{
		{"ratio/save_after_commit", "TopupGroupRatio", `{"default":0.2}`, `{"default":2}`},
		{"ratio/reload_after_read", "TopupGroupRatio", `{"default":0.2}`, `{"default":2}`},
		{"price/save_after_commit", "Price", "0.2", "2"},
		{"price/reload_after_read", "Price", "0.2", "2"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			oldOptions := common.OptionMap
			common.OptionMap = make(map[string]string)
			t.Cleanup(func() { common.OptionMap = oldOptions })
			require.NoError(t, model.UpdateOption(scenario.key, scenario.initial))
			reached, release := make(chan struct{}), make(chan struct{})
			var workers sync.WaitGroup
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
				workers.Wait()
			}()
			firstDone, laterDone := make(chan error, 1), make(chan error, 1)
			healthy := model.DB
			t.Cleanup(func() { model.DB = healthy })
			laterPreflight := make(chan struct{})
			var laterStarted, laterObserved atomic.Bool
			require.NoError(t, healthy.Callback().Query().After("gorm:after_query").Register("fixture:topup_ratio_preflight", func(tx *gorm.DB) {
				// The first operation is paused. Observe the later save's count
				// preflight whether it queries options or a derived table.
				if !laterStarted.Load() {
					return
				}
				if _, ok := tx.Statement.Dest.(*int64); ok && laterObserved.CompareAndSwap(false, true) {
					close(laterPreflight)
				}
			}))
			t.Cleanup(func() { _ = healthy.Callback().Query().Remove("fixture:topup_ratio_preflight") })
			if strings.HasSuffix(scenario.name, "save_after_commit") {
				wrapped := healthy.Session(&gorm.Session{NewDB: true})
				wrapped.Statement = &gorm.Statement{DB: wrapped, Context: context.Background(), ConnPool: walletRatioCommitPool{
					ConnPool: healthy.Statement.ConnPool, committed: &atomic.Bool{}, reached: reached, release: release,
				}}
				model.DB = wrapped
				workers.Go(func() { firstDone <- model.UpdateOption(scenario.key, scenario.initial) })
			} else {
				var blocked atomic.Bool
				require.NoError(t, model.DB.Callback().Query().After("gorm:after_query").Register("fixture:topup_ratio_reload", func(tx *gorm.DB) {
					if tx.Statement.Table != "options" {
						return
					}
					if _, ok := tx.Statement.Dest.(*[]*model.Option); ok && blocked.CompareAndSwap(false, true) {
						close(reached)
						<-release
					}
				}))
				t.Cleanup(func() { _ = healthy.Callback().Query().Remove("fixture:topup_ratio_reload") })
				// InitOptionMap uses the same database reload as SyncOptions.
				workers.Go(func() { model.InitOptionMap(); firstDone <- nil })
			}
			select {
			case <-reached:
			case <-time.After(5 * time.Second):
				t.Fatal("first operation did not reach the controlled interleaving")
			}
			laterStarted.Store(true)
			workers.Go(func() { laterDone <- model.UpdateOption(scenario.key, scenario.latest) })
			select {
			case <-laterPreflight:
			case <-time.After(5 * time.Second):
				t.Fatal("second save did not reach its database preflight")
			}
			laterFinished := false
			select {
			case err := <-laterDone:
				require.NoError(t, err)
				laterFinished = true
			case <-time.After(time.Second):
				// Correct serialization holds the second save until the first
				// publication finishes. The bound releases that deliberate pause.
			}
			close(release)
			require.NoError(t, <-firstDone)
			if !laterFinished {
				require.NoError(t, <-laterDone)
			}
			model.DB = healthy

			var stored model.Option
			require.NoError(t, model.DB.Where(&model.Option{Key: scenario.key}).First(&stored).Error)
			assert.Equal(t, scenario.latest, stored.Value)
			if scenario.key == "Price" {
				assert.Equal(t, 2.0, operation_setting.Price)
			} else {
				assert.Equal(t, 2.0, common.GetTopupGroupRatio("default"))
			}
			common.OptionMapRWMutex.RLock()
			published := common.OptionMap[scenario.key]
			common.OptionMapRWMutex.RUnlock()
			assert.Equal(t, stored.Value, published)
			router.POST("/ratio-quote", func(c *gin.Context) { c.Set("id", 902); RequestAmount(c) })
			router.POST("/ratio-checkout", func(c *gin.Context) { c.Set("id", 902); RequestEpay(c) })
			quote := httptest.NewRecorder()
			router.ServeHTTP(quote, httptest.NewRequest(http.MethodPost, "/ratio-quote", strings.NewReader(`{"amount":100}`)))
			require.Contains(t, quote.Body.String(), `"data":"200.00"`)
			checkout := httptest.NewRecorder()
			router.ServeHTTP(checkout, httptest.NewRequest(http.MethodPost, "/ratio-checkout", strings.NewReader(`{"amount":100,"payment_method":"alipay"}`)))
			require.Contains(t, checkout.Body.String(), `"message":"success"`)
			var order model.TopUp
			require.NoError(t, model.DB.First(&order).Error)
			assert.Equal(t, 200.0, order.Money)
			require.NotNil(t, order.CreditedQuota)
			assert.Equal(t, 1000, *order.CreditedQuota)
			for range 2 {
				paid := httptest.NewRecorder()
				router.ServeHTTP(paid, walletWebhookRequest(t, keys, model.PaymentProviderEpay, order.TradeNo, "200.00", true))
				require.Equal(t, "success", paid.Body.String())
			}
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			require.NoError(t, model.DB.First(&order, order.Id).Error)
			assert.Equal(t, common.TopUpStatusSuccess, order.Status)
			assert.Equal(t, 990, buyer.Quota)
			assert.Equal(t, 107, inviter.AffQuota)
			assert.Equal(t, 111, inviter.AffHistoryQuota)
			var facts []model.ReferralRebate
			require.NoError(t, model.DB.Find(&facts).Error)
			require.Len(t, facts, 1)
			assert.EqualValues(t, 1000, facts[0].CreditedQuota)
			assert.EqualValues(t, 100, facts[0].RewardQuota)
		})
	}
}

func walletPricingOptionRuntime(t *testing.T, key string) string {
	t.Helper()
	switch key {
	case "TopupGroupRatio":
		return common.TopupGroupRatio2JSONString()
	case "Price":
		return strconv.FormatFloat(operation_setting.Price, 'g', -1, 64)
	case "QuotaPerUnit":
		return strconv.FormatFloat(common.QuotaPerUnit, 'g', -1, 64)
	case "StripeUnitPrice":
		return strconv.FormatFloat(setting.StripeUnitPrice, 'g', -1, 64)
	case "WaffoUnitPrice":
		return strconv.FormatFloat(setting.WaffoUnitPrice, 'g', -1, 64)
	case "WaffoPancakeUnitPrice":
		return strconv.FormatFloat(setting.WaffoPancakeUnitPrice, 'g', -1, 64)
	case "CreemProducts":
		return setting.CreemProducts
	case "payment_setting.amount_discount":
		return common.GetJsonString(operation_setting.GetPaymentSetting().AmountDiscount)
	default:
		t.Fatalf("unsupported wallet pricing key %s", key)
		return ""
	}
}

func TestWalletPricingOptionsPreserveFailedSaveAndValueContracts(t *testing.T) {
	for _, option := range []struct{ key, initial, replacement string }{
		{"TopupGroupRatio", `{"default":2}`, `{"default":0.2}`},
		{"Price", "2", "0.2"}, {"StripeUnitPrice", "2", "0.2"},
		{"QuotaPerUnit", "10", "100"},
		{"WaffoUnitPrice", "2", "0.2"}, {"WaffoPancakeUnitPrice", "2", "0.2"},
		{"CreemProducts", `[{"productId":"fixture","price":100,"quota":1000}]`, `[{"productId":"fixture","price":100,"quota":10000}]`},
		{"payment_setting.amount_discount", `{"100":0.9}`, `{"100":0.1}`},
	} {
		t.Run(option.key, func(t *testing.T) {
			walletCheckoutFixture(t)
			oldOptions := common.OptionMap
			common.OptionMap = make(map[string]string)
			oldStripe, oldWaffo := setting.StripeUnitPrice, setting.WaffoUnitPrice
			t.Cleanup(func() {
				common.OptionMap = oldOptions
				setting.StripeUnitPrice, setting.WaffoUnitPrice = oldStripe, oldWaffo
			})
			require.NoError(t, model.UpdateOption(option.key, option.initial))
			before := walletPricingOptionRuntime(t, option.key)
			for _, firstSave := range []bool{false, true} {
				if firstSave {
					require.NoError(t, model.DB.Where(&model.Option{Key: option.key}).Delete(&model.Option{}).Error)
				}
				var failures atomic.Int32
				failWrite := func(tx *gorm.DB) {
					if tx.Statement.Table == "options" {
						failures.Add(1)
						tx.AddError(errors.New("isolated wallet pricing write failure"))
					}
				}
				if firstSave {
					require.NoError(t, model.DB.Callback().Create().Before("gorm:create").Register("fixture:wallet_price_failure", failWrite))
				} else {
					require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("fixture:wallet_price_failure", failWrite))
				}
				err := model.UpdateOption(option.key, option.replacement)
				if firstSave {
					require.NoError(t, model.DB.Callback().Create().Remove("fixture:wallet_price_failure"))
				} else {
					require.NoError(t, model.DB.Callback().Update().Remove("fixture:wallet_price_failure"))
				}
				require.Error(t, err)
				require.EqualValues(t, 1, failures.Load())
				assert.Equal(t, before, walletPricingOptionRuntime(t, option.key))
				assert.Equal(t, option.initial, common.OptionMap[option.key])
				var stored model.Option
				lookup := model.DB.Where(&model.Option{Key: option.key}).First(&stored).Error
				if firstSave {
					require.ErrorIs(t, lookup, gorm.ErrRecordNotFound)
				} else {
					require.NoError(t, lookup)
					assert.Equal(t, option.initial, stored.Value)
				}
				require.NoError(t, model.UpdateOption(option.key, option.initial))
			}
			alias := strings.ToUpper(option.key)
			var matched model.Option
			equivalent := model.DB.Where(&model.Option{Key: alias}).First(&matched).Error == nil
			aliasErr := model.UpdateOption(alias, option.replacement)
			if equivalent {
				require.Error(t, aliasErr)
			} else {
				require.NoError(t, aliasErr)
			}
			assert.Equal(t, before, walletPricingOptionRuntime(t, option.key))
			var stored model.Option
			require.NoError(t, model.DB.Where(&model.Option{Key: option.key}).First(&stored).Error)
			assert.Equal(t, option.initial, stored.Value)
			if equivalent {
				require.NoError(t, model.DB.Where(&model.Option{Key: option.key}).Delete(&model.Option{}).Error)
				require.NoError(t, model.DB.Create(&model.Option{Key: alias, Value: option.initial}).Error)
				require.NoError(t, model.UpdateOption(option.key, option.replacement))
				require.NoError(t, model.DB.Where(&model.Option{Key: option.key}).First(&stored).Error)
				assert.Equal(t, option.key, stored.Key)
				assert.Equal(t, option.replacement, stored.Value)
			}
			require.NoError(t, model.UpdateOption(option.key, option.initial))
			var invalid, valid []string
			switch option.key {
			case "Price", "StripeUnitPrice", "WaffoUnitPrice", "WaffoPancakeUnitPrice", "QuotaPerUnit":
				invalid = []string{"broken", "NaN", "+Inf", "1e309"}
				valid = []string{"0", "-1", "0.000001", "2.5"}
			case "payment_setting.amount_discount":
				invalid = []string{`{"100":0.1`, `{"100":0.1,"200":"invalid"}`}
				valid = []string{"null", "{}", `{"100":0,"200":-1,"300":0.85}`}
			}
			for _, value := range invalid {
				require.Error(t, model.UpdateOption(option.key, value))
				assert.Equal(t, before, walletPricingOptionRuntime(t, option.key))
				require.NoError(t, model.DB.Where(&model.Option{Key: option.key}).First(&stored).Error)
				assert.Equal(t, option.initial, stored.Value)
			}
			for _, value := range valid {
				require.NoError(t, model.UpdateOption(option.key, value))
				require.NoError(t, model.DB.Where(&model.Option{Key: option.key}).First(&stored).Error)
				assert.Equal(t, value, stored.Value)
				if option.key == "payment_setting.amount_discount" {
					assert.JSONEq(t, value, walletPricingOptionRuntime(t, option.key))
				} else {
					number, err := strconv.ParseFloat(value, 64)
					require.NoError(t, err)
					assert.Equal(t, strconv.FormatFloat(number, 'g', -1, 64), walletPricingOptionRuntime(t, option.key))
				}
			}
		})
	}
}

func TestWalletPricingReadersSynchronizeWithSaveAndReload(t *testing.T) {
	privateBefore, publicBefore := newEpayRSAKeyPairForTest(t)
	privateAfter, publicAfter := newEpayRSAKeyPairForTest(t)
	for _, mode := range []string{"save", "reload"} {
		for _, scenario := range []struct{ reader, key, initial, latest, before, after string }{
			{"epay_sign_type", operation_setting.EpaySignTypeOptionKey, "MD5", "RSA", "MD5", "RSA"},
			{"epay_private_key", operation_setting.EpayMerchantPrivateKeyOptionKey, privateBefore, privateAfter, privateBefore, privateAfter},
			{"epay_public_key", operation_setting.EpayPlatformPublicKeyOptionKey, publicBefore, publicAfter, publicBefore, publicAfter},
			{"callback_address", "CustomCallbackAddress", "https://before.example.invalid/", "https://after.example.invalid/", "https://before.example.invalid", "https://after.example.invalid"},
			{"return_address", "ServerAddress", "https://before.example.invalid/", "https://after.example.invalid/", "https://before.example.invalid/wallet", "https://after.example.invalid/wallet"},
			{"epay", "Price", "1", "2", "100", "200"},
			{"stripe", "StripeUnitPrice", "1", "2", "100", "200"},
			{"waffo", "WaffoUnitPrice", "1", "2", "100", "200"},
			{"pancake", "WaffoPancakeUnitPrice", "1", "2", "100", "200"},
			{"wallet_units", "QuotaPerUnit", "10", "100", "10", "100"},
			{"payment_compliance", "payment_setting.compliance_confirmed", "true", "true", "true", "true"},
			{"payment_compliance", "payment_setting.compliance_terms_version", operation_setting.CurrentComplianceTermsVersion, operation_setting.CurrentComplianceTermsVersion, "true", "true"},
			{"epay", "payment_setting.amount_discount", `{"100":1}`, `{"100":0.5}`, "100", "50"},
			{"waffo", "payment_setting.amount_discount", `{"100":1}`, `{"100":0.5}`, "100", "50"},
			{"pancake", "payment_setting.amount_discount", `{"100":1}`, `{"100":0.5}`, "100", "50"},
			{"epay", "TopupGroupRatio", `{"default":1}`, `{"default":2}`, "100", "200"},
			{"creem", "CreemProducts", `[{"productId":"fixture","quota":100}]`, `[{"productId":"fixture","quota":200}]`, "Product does not exist", "Product does not exist"},
			{"info_products", "CreemProducts", `[{"productId":"fixture","quota":100}]`, `[{"productId":"fixture","quota":200}]`, `[{"productId":"fixture","quota":100}]`, `[{"productId":"fixture","quota":200}]`},
			{"info_discount", "payment_setting.amount_discount", `{"100":1}`, `{"100":0.5}`, `{"100":1}`, `{"100":0.5}`},
			{"epay_min", "MinTopUp", "1", "2", "1", "2"},
			{"stripe_min", "StripeMinTopUp", "1", "2", "1", "2"},
			{"waffo_min", "WaffoMinTopUp", "1", "2", "1", "2"},
			{"pancake_min", "WaffoPancakeMinTopUp", "1", "2", "1", "2"},
			{"info:min_topup", "MinTopUp", "1", "2", "1", "2"},
			{"info:stripe_min_topup", "StripeMinTopUp", "1", "2", "1", "2"},
			{"info:waffo_min_topup", "WaffoMinTopUp", "1", "2", "1", "2"},
			{"info:waffo_pancake_min_topup", "WaffoPancakeMinTopUp", "1", "2", "1", "2"},
			{"info:topup_link", "TopUpLink", "https://old.example.invalid", "https://new.example.invalid", `"https://old.example.invalid"`, `"https://new.example.invalid"`},
			{"info:enable_online_topup", "PayMethods", `[]`, `[{"type":"alipay"}]`, "false", "true"},
			{"info:enable_stripe_topup", "StripeApiSecret", "", "sk_test_fixture", "false", "true"},
			{"info:enable_creem_topup", "CreemProducts", `[]`, `[{"productId":"fixture"}]`, "false", "true"},
			{"info:enable_waffo_topup", "WaffoEnabled", "false", "true", "false", "true"},
			{"info:enable_waffo_pancake_topup", "WaffoPancakeMerchantID", "", "fixture", "false", "true"},
			{"info:amount_options", "payment_setting.amount_options", `[100,200]`, `[300,400]`, `[100,200]`, `[300,400]`},
			{"waffo_sdk_key", "WaffoApiKey", "old-key", "new-key", "old-key", "new-key"},
			{"waffo_sdk_merchant", "WaffoMerchantId", "old-merchant", "new-merchant", "old-merchant", "new-merchant"},
			{"waffo_sdk_env", "WaffoSandbox", "false", "true", "false", "true"},
			{"waffo_currency", "WaffoCurrency", "USD", "EUR", "USD", "EUR"},
			{"pancake_checkout", "WaffoPancakeMerchantID", "MER_aaaaaaaaaaaaaaaaaaaaaa", "MER_bbbbbbbbbbbbbbbbbbbbbb", "not_started", "not_started"},
			{"pancake_verify", "WaffoPancakeStoreID", "store_fixture", "other_store", "valid", "invalid"},
			{"stripe_price_id", "StripePriceId", "price_before", "price_after", "price_before", "price_after"},
			{"stripe_api_key", "StripeApiSecret", "sk_test_before", "sk_test_after", "Bearer sk_test_before", "Bearer sk_test_after"},
			{"stripe_promotion", "StripePromotionCodesEnabled", "false", "true", "false", "true"},
			{"creem_api_key", "CreemApiKey", "test_before", "test_after", "test_before", "test_after"},
			{"creem_mode", "CreemTestMode", "false", "true", "api.creem.io", "test-api.creem.io"},
			{"epay_checkout_method", "PayMethods", `[]`, `[{"type":"alipay"}]`, "false", "true"},
			{"epay_webhook_gate", "PayMethods", `[]`, `[{"type":"alipay"}]`, "fail", "fail"},
			{"waffo_webhook_gate", "WaffoApiKey", "", "fixture", "403", "400"},
			{"pancake_webhook_gate", "WaffoPancakeMerchantID", "", "fixture", "403", "401"},
		} {
			t.Run(mode+"/"+scenario.reader+"/"+scenario.key, func(t *testing.T) {
				router, keys := walletCheckoutFixture(t)
				oldCallback, oldServer := operation_setting.CustomCallbackAddress, system_setting.ServerAddress
				t.Cleanup(func() {
					operation_setting.CustomCallbackAddress, system_setting.ServerAddress = oldCallback, oldServer
				})
				oldOptions := common.OptionMap
				common.OptionMap = make(map[string]string)
				oldStripe, oldWaffo := setting.StripeUnitPrice, setting.WaffoUnitPrice
				oldWaffoMin, oldTopupLink := setting.WaffoMinTopUp, common.TopUpLink
				oldAmountOptions := slices.Clone(operation_setting.GetPaymentSetting().AmountOptions)
				oldMerchant, oldCurrency := setting.WaffoMerchantId, setting.WaffoCurrency
				oldPromotions := setting.StripePromotionCodesEnabled
				oldSandboxKey, oldSandboxPrivate, oldSandboxPublic := setting.WaffoSandboxApiKey, setting.WaffoSandboxPrivateKey, setting.WaffoSandboxPublicCert
				setting.WaffoSandboxApiKey, setting.WaffoSandboxPrivateKey, setting.WaffoSandboxPublicCert = "sandbox-fixture", keys.PrivateKey, keys.PublicKey
				verifiedRequest := walletWebhookRequest(t, keys, model.PaymentProviderWaffoPancake, "config-reader", "90", true)
				verifiedBody, bodyErr := io.ReadAll(verifiedRequest.Body)
				require.NoError(t, bodyErr)
				setting.StripeUnitPrice, setting.WaffoUnitPrice = 1, 1
				t.Cleanup(func() {
					common.OptionMap = oldOptions
					setting.StripeUnitPrice, setting.WaffoUnitPrice = oldStripe, oldWaffo
					setting.WaffoMinTopUp, common.TopUpLink = oldWaffoMin, oldTopupLink
					operation_setting.GetPaymentSetting().AmountOptions = oldAmountOptions
					setting.WaffoMerchantId, setting.WaffoCurrency = oldMerchant, oldCurrency
					setting.StripePromotionCodesEnabled = oldPromotions
					setting.WaffoSandboxApiKey, setting.WaffoSandboxPrivateKey, setting.WaffoSandboxPublicCert = oldSandboxKey, oldSandboxPrivate, oldSandboxPublic
				})
				// Saving or loading a signing mode validates its durable keys,
				// including when this process still has an older configuration.
				require.NoError(t, model.UpdateOptionsBulk(map[string]string{
					operation_setting.EpaySignTypeOptionKey:           operation_setting.EpaySignTypeMD5,
					operation_setting.EpayMerchantPrivateKeyOptionKey: privateBefore,
					operation_setting.EpayPlatformPublicKeyOptionKey:  publicBefore,
				}))
				require.NoError(t, model.UpdateOption(scenario.key, scenario.initial))
				if mode == "reload" {
					require.NoError(t, model.DB.Model(&model.Option{}).Where(&model.Option{Key: scenario.key}).Update("value", scenario.latest).Error)
				}
				router.GET("/pricing-info", GetTopUpInfo)
				router.GET("/pricing-compliance", func(c *gin.Context) {
					if requirePaymentCompliance(c) {
						c.Status(http.StatusNoContent)
					}
				})
				router.POST("/pricing-products", func(c *gin.Context) { c.Set("id", 902) }, RequestCreemPay)
				router.POST("/pricing-epay", func(c *gin.Context) { c.Set("id", 902) }, RequestEpay)
				oldTransport, oldBackend := http.DefaultTransport, stripe.GetBackend(stripe.APIBackend)
				t.Cleanup(func() { http.DefaultTransport = oldTransport; stripe.SetBackend(stripe.APIBackend, oldBackend) })
				if strings.HasPrefix(scenario.reader, "stripe_") || strings.HasPrefix(scenario.reader, "creem_") {
					transport := walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
						if err := request.ParseForm(); err != nil {
							return nil, err
						}
						value := request.Header.Get("x-api-key")
						switch scenario.reader {
						case "stripe_price_id":
							value = request.Form.Get("line_items[0][price]")
						case "stripe_api_key":
							value = request.Header.Get("Authorization")
						case "stripe_promotion":
							value = request.Form.Get("allow_promotion_codes")
						case "creem_mode":
							value = request.URL.Host
						}
						checkoutURL := "https://checkout.example.invalid/payment?" + url.Values{"observed": {value}}.Encode()
						body, err := common.Marshal(map[string]string{"id": "cs_reader", "url": checkoutURL, "checkout_url": checkoutURL})
						if err != nil {
							return nil, err
						}
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(body)), Request: request}, nil
					})
					http.DefaultTransport = transport
					stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{HTTPClient: &http.Client{Transport: transport}, MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false)}))
				}
				read := func() (string, error) {
					var amount float64
					switch scenario.reader {
					case "epay_sign_type", "epay_private_key", "epay_public_key":
						client := GetEpayClient()
						if client == nil {
							return "", errors.New("Epay client unavailable")
						}
						if scenario.reader == "epay_private_key" {
							return client.Config.MerchantPrivateKey, nil
						}
						if scenario.reader == "epay_public_key" {
							return client.Config.PlatformPublicKey, nil
						}
						return client.Config.SignType, nil
					case "callback_address":
						return service.GetCallbackAddress(), nil
					case "return_address":
						return paymentReturnPath("/wallet"), nil
					case "epay":
						amount = getPayMoney(100, "default", operation_setting.QuotaDisplayTypeUSD, 10)
					case "stripe":
						amount = getStripePayMoney(100)
					case "waffo":
						amount = getWaffoPayMoney(100, "default", operation_setting.QuotaDisplayTypeUSD, 10)
					case "pancake":
						amount = getWaffoPancakePayMoney(100, "default", operation_setting.QuotaDisplayTypeUSD, 10)
					case "wallet_units":
						_, amount = walletTopUpUnits()
					case "payment_compliance":
						response := httptest.NewRecorder()
						router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/pricing-compliance", nil))
						return strconv.FormatBool(response.Code == http.StatusNoContent), nil
					case "epay_min":
						minimum, err := getMinTopup(operation_setting.QuotaDisplayTypeUSD, 10)
						return strconv.FormatInt(minimum, 10), err
					case "stripe_min":
						amount = float64(getStripeMinTopup())
					case "waffo_min":
						amount = float64(getWaffoMinTopup())
					case "pancake_min":
						amount = float64(getWaffoPancakeMinTopup())
					case "waffo_currency":
						return getWaffoCurrency(), nil
					case "waffo_sdk_key", "waffo_sdk_merchant", "waffo_sdk_env":
						sdk, err := getWaffoSDK()
						if err != nil {
							return "", err
						}
						config := sdk.GetConfig()
						if scenario.reader == "waffo_sdk_merchant" {
							return config.MerchantID, nil
						}
						if scenario.reader == "waffo_sdk_env" {
							return strconv.FormatBool(string(config.Environment) == "SANDBOX"), nil
						}
						return config.APIKey, nil
					case "pancake_checkout":
						_, err := service.CreateWaffoPancakeCheckoutSession(t.Context(), &service.WaffoPancakeCreateSessionParams{
							ProductID: "invalid-product", BuyerIdentity: "reader-fixture", OrderMerchantExternalID: "reader-fixture",
						})
						if errors.Is(err, service.ErrWaffoPancakeCheckoutNotStarted) {
							return "not_started", nil
						}
						return "unexpected request", err
					case "pancake_verify":
						_, err := service.VerifyConfiguredWaffoPancakeWebhook(string(verifiedBody), verifiedRequest.Header.Get("X-Waffo-Signature"))
						if err != nil {
							return "invalid", nil
						}
						return "valid", nil
					case "stripe_price_id", "stripe_api_key", "stripe_promotion", "creem_api_key", "creem_mode":
						var checkoutURL string
						var err error
						if strings.HasPrefix(scenario.reader, "stripe_") {
							checkoutURL, err = stripeCheckoutFixtureLink("reader-fixture")
						} else {
							checkoutURL, err = genCreemLink(t.Context(), "reader-fixture", &CreemProduct{ProductId: "prod_fixture"}, "", "")
						}
						if err != nil {
							return "", err
						}
						parsed, err := url.Parse(checkoutURL)
						if err != nil {
							return "", err
						}
						return parsed.Query().Get("observed"), nil
					case "epay_checkout_method":
						request := httptest.NewRequest(http.MethodPost, "/pricing-epay", strings.NewReader(`{"amount":100,"payment_method":"alipay"}`))
						request.Header.Set("Content-Type", "application/json")
						response := httptest.NewRecorder()
						router.ServeHTTP(response, request)
						return strconv.FormatBool(strings.Contains(response.Body.String(), `"message":"success"`)), nil
					case "epay_webhook_gate", "waffo_webhook_gate", "pancake_webhook_gate":
						path := "/epay"
						if scenario.reader == "waffo_webhook_gate" {
							path = "/waffo"
						} else if scenario.reader == "pancake_webhook_gate" {
							path = "/waffo_pancake/test"
						}
						response := httptest.NewRecorder()
						router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, strings.NewReader("invalid")))
						if scenario.reader == "epay_webhook_gate" {
							return response.Body.String(), nil
						}
						return strconv.Itoa(response.Code), nil
					default:
						response := httptest.NewRecorder()
						request := httptest.NewRequest(http.MethodGet, "/pricing-info", nil)
						if scenario.reader == "creem" {
							request = httptest.NewRequest(http.MethodPost, "/pricing-products", strings.NewReader(`{"product_id":"absent","payment_method":"creem"}`))
							request.Header.Set("Content-Type", "application/json")
						}
						router.ServeHTTP(response, request)
						var result struct {
							Data json.RawMessage `json:"data"`
						}
						if err := common.Unmarshal(response.Body.Bytes(), &result); err != nil {
							return "", err
						}
						if scenario.reader == "creem" {
							var message string
							err := common.Unmarshal(result.Data, &message)
							return message, err
						}
						var data map[string]json.RawMessage
						if err := common.Unmarshal(result.Data, &data); err != nil {
							return "", err
						}
						if scenario.reader == "info_products" {
							var products string
							err := common.Unmarshal(data["creem_products"], &products)
							return products, err
						}
						if field, ok := strings.CutPrefix(scenario.reader, "info:"); ok {
							return string(data[field]), nil
						}
						return string(data["discount"]), nil
					}
					return strconv.FormatFloat(amount, 'f', -1, 64), nil
				}
				start := make(chan struct{})
				var workers sync.WaitGroup
				var saveErr, readErr error
				var observed string
				workers.Go(func() {
					<-start
					if mode == "reload" {
						model.InitOptionMap() // Same reload path used by SyncOptions.
					} else {
						saveErr = model.UpdateOption(scenario.key, scenario.latest)
					}
				})
				workers.Go(func() { <-start; observed, readErr = read() })
				close(start)
				workers.Wait()
				require.NoError(t, saveErr)
				require.NoError(t, readErr)
				assert.Contains(t, []string{scenario.before, scenario.after}, observed)
				after, err := read()
				require.NoError(t, err)
				assert.Equal(t, scenario.after, after)
			})
		}
	}
	t.Run("concurrent_info_requests_keep_configured_methods_unchanged", func(t *testing.T) {
		router, _ := walletCheckoutFixture(t)
		operation_setting.PayMethods = make([]map[string]string, 1, 4)
		operation_setting.PayMethods[0] = map[string]string{"type": "alipay"}
		router.GET("/pricing-info", GetTopUpInfo)
		start := make(chan struct{})
		responses := [2]*httptest.ResponseRecorder{httptest.NewRecorder(), httptest.NewRecorder()}
		var workers sync.WaitGroup
		for i := range responses {
			workers.Go(func() {
				<-start
				router.ServeHTTP(responses[i], httptest.NewRequest(http.MethodGet, "/pricing-info", nil))
			})
		}
		close(start)
		workers.Wait()
		assert.Equal(t, []map[string]string{{"type": "alipay"}}, operation_setting.PayMethods)
		for _, response := range responses {
			var result struct {
				Data struct {
					Methods []map[string]string `json:"pay_methods"`
				} `json:"data"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
			methods := make([]string, 0, len(result.Data.Methods))
			for _, method := range result.Data.Methods {
				methods = append(methods, method["type"])
			}
			assert.ElementsMatch(t, []string{"alipay", "stripe", model.PaymentMethodWaffo, model.PaymentMethodWaffoPancake}, methods)
		}
	})
}

// walletWaffoSDKTransport preserves SDK serialization, response verification
// and decoding while keeping regression tests off the real payment network.
type walletWaffoSDKTransport func(context.Context, *waffonet.HttpRequest) (*waffonet.HttpResponse, error)

// walletWaffoInquiryTransport simulates the provider at the SDK's HTTP boundary.
// Requests and replies retain real RSA signatures and SDK decoding.
type walletWaffoInquiryTransport struct {
	t         *testing.T
	keys      *waffoutils.KeyPair
	responses sync.Map
	requests  atomic.Int32
}

func (transport *walletWaffoInquiryTransport) setResult(result map[string]any) {
	transport.t.Helper()
	body, err := common.Marshal(result)
	require.NoError(transport.t, err)
	var data map[string]any
	require.NoError(transport.t, common.Unmarshal(body, &data))
	tradeNo, _ := data["merchantOrderId"].(string)
	data["paymentRequestId"] = tradeNo
	data["acquiringOrderId"] = "acquiring_" + tradeNo
	if data["orderCurrency"] == nil || data["orderCurrency"] == "" {
		data["orderCurrency"] = "USD"
	}
	body, err = common.Marshal(map[string]any{"code": "0", "data": data})
	require.NoError(transport.t, err)
	transport.responses.Store(tradeNo, body)
}

func (transport *walletWaffoInquiryTransport) Send(ctx context.Context, request *waffonet.HttpRequest) (*waffonet.HttpResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	transport.requests.Add(1)
	if request.Method != http.MethodPost || !strings.HasSuffix(request.URL, "/order/inquiry") ||
		request.Headers["X-API-KEY"] != "fixture" || !waffoutils.Verify(string(request.Body), request.Headers["X-SIGNATURE"], transport.keys.PublicKey) {
		return nil, errors.New("invalid simulated merchant inquiry request")
	}
	var query order.InquiryOrderParams
	if err := common.Unmarshal(request.Body, &query); err != nil {
		return nil, err
	}
	body := []byte(`{"code":"E0002","msg":"order not found"}`)
	if fixture, ok := transport.responses.Load(query.PaymentRequestID); ok {
		body = fixture.([]byte)
	}
	signature, err := waffoutils.Sign(string(body), transport.keys.PrivateKey)
	if err != nil {
		return nil, err
	}
	return waffonet.NewHttpResponse(http.StatusOK, map[string]string{"X-SIGNATURE": signature}, body), nil
}

func (transport walletWaffoSDKTransport) Send(ctx context.Context, request *waffonet.HttpRequest) (*waffonet.HttpResponse, error) {
	return transport(ctx, request)
}

func TestWalletWaffoInquiryBindsMerchantOrderBeforeSettlement(t *testing.T) {
	for _, scenario := range []struct {
		name, field string
		value       any
		raw         string
		closed      bool
		accepted    bool
		fx          bool
		subNotice   map[string]string
	}{
		{name: "discounted_amount", accepted: true},
		{name: "exchange_and_fee", fx: true, accepted: true},
		{name: "different_final_amount", fx: true, field: "finalDealAmount", value: "88.09"},
		{name: "different_payment_currency", fx: true, field: "userCurrency", value: "GBP"},
		{name: "invalid_query_final_amount", field: "finalDealAmount", value: "not-a-price"},
		{name: "legacy_notice_with_query_final_amount", field: "finalDealAmount", value: "93.70", accepted: true},
		{name: "subscription_payment_notice", subNotice: map[string]string{"subscriptionEvent": "PERIOD_CHARGE"}},
		{name: "subscription_close_notice", subNotice: map[string]string{"subscriptionId": "sub_fixture"}, closed: true},
		{name: "subscription_period_in_inquiry", field: "subscriptionInfo", value: map[string]string{"period": "2"}},
		{name: "zero_paid", field: "orderAmount", value: "0.00", accepted: true},
		{name: "merchant_order_mismatch", field: "merchantOrderId", value: "other_order"},
		{name: "payment_request_mismatch", field: "paymentRequestId", value: "other_request"},
		{name: "missing_payment_request", field: "paymentRequestId", value: nil},
		{name: "missing_acquiring_order", field: "acquiringOrderId", value: nil},
		{name: "pending_query", field: "orderStatus", value: "PAY_IN_PROGRESS"},
		{name: "paid_query_cannot_close", field: "orderStatus", value: "PAY_SUCCESS", closed: true},
		{name: "closed_query_cannot_pay", field: "orderStatus", value: "ORDER_CLOSE"},
		{name: "amount_mismatch", field: "orderAmount", value: "1.00"},
		{name: "negative_amount", field: "orderAmount", value: "-1"},
		{name: "invalid_amount", field: "orderAmount", value: "invalid"},
		{name: "currency_mismatch", field: "orderCurrency", value: "EUR"},
		{name: "missing_currency", field: "orderCurrency", value: nil},
		{name: "merchant_mismatch", field: "merchantInfo", value: map[string]any{"merchantId": "other_merchant"}},
		{name: "buyer_mismatch", field: "userInfo", value: map[string]any{"userId": "903"}},
		{name: "subscription_order", field: "subscriptionInfo", value: map[string]any{"subscriptionId": "subscription_other"}},
		{name: "empty_optional_subscription_info", field: "subscriptionInfo", value: map[string]any{}, accepted: true},
		{name: "missing_data", raw: `{"code":"0"}`},
		{name: "null_data", raw: `{"code":"0","data":null}`},
		{name: "missing_code", raw: `{}`},
		{name: "json_null", raw: `null`},
		{name: "unknown_query", raw: `{"code":"E0001"}`},
		{name: "query_not_found", raw: `{"code":"A0009"}`},
		{name: "network_failure"},
		{name: "missing_query_signature"},
		{name: "empty_query_signature"},
		{name: "blank_query_signature"},
		{name: "lowercase_query_signature", accepted: true},
		{name: "mixed_case_query_signature", accepted: true},
		{name: "bad_query_signature"},
		{name: "nil_http_response"},
		{name: "http_unauthorized_with_valid_body"},
		{name: "http_server_error_with_valid_body"},
		{name: "valid_closed", closed: true, accepted: true},
		{name: "closed_without_payment_fields", closed: true, accepted: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			topUp := walletWebhookOrder(t, model.PaymentProviderWaffo, "waffo-inquiry-binding")
			require.NoError(t, model.DB.Model(topUp).Update("waffo_merchant_id", "merchant_checkout").Error)
			status, amount := "PAY_SUCCESS", "90.00"
			if scenario.closed {
				status = "ORDER_CLOSE"
			}
			if scenario.name == "zero_paid" {
				amount = "0.00"
			}
			result := map[string]any{"merchantOrderId": topUp.TradeNo, "paymentRequestId": topUp.TradeNo, "orderStatus": status, "orderAmount": amount, "orderCurrency": "USD"}
			if scenario.fx {
				result["userCurrency"], result["finalDealAmount"] = "EUR", "88.10"
			}
			if scenario.subNotice != nil {
				result["subscriptionInfo"] = scenario.subNotice
			}
			if scenario.name == "closed_without_payment_fields" {
				delete(result, "orderAmount")
				delete(result, "orderCurrency")
			}
			request := signedWalletWebhookRequest(t, keys, model.PaymentProviderWaffo, map[string]any{"eventType": "PAYMENT_NOTIFICATION", "result": result})
			callbackBody, err := io.ReadAll(request.Body)
			require.NoError(t, err)
			request.Body = io.NopCloser(bytes.NewReader(callbackBody))
			transport := service.WaffoHTTPTransport.(*walletWaffoInquiryTransport)
			query := map[string]any{"merchantOrderId": topUp.TradeNo, "paymentRequestId": topUp.TradeNo, "acquiringOrderId": "acquiring_" + topUp.TradeNo, "orderStatus": status, "orderAmount": amount, "orderCurrency": "USD", "merchantInfo": map[string]any{"merchantId": "merchant_checkout"}, "userInfo": map[string]any{"userId": "902"}}
			if scenario.fx {
				query["userCurrency"], query["finalDealAmount"] = "EUR", "88.100"
			}
			if scenario.field != "" {
				query[scenario.field] = scenario.value
			}
			if scenario.name == "closed_without_payment_fields" {
				delete(query, "orderAmount")
				delete(query, "orderCurrency")
				delete(query, "acquiringOrderId")
			}
			body, err := common.Marshal(map[string]any{"code": "0", "data": query})
			require.NoError(t, err)
			if scenario.raw != "" {
				body = []byte(scenario.raw)
			}
			transport.responses.Store(topUp.TradeNo, body)
			if scenario.name == "network_failure" || strings.HasSuffix(scenario.name, "_query_signature") || scenario.name == "nil_http_response" || strings.HasSuffix(scenario.name, "_with_valid_body") {
				service.WaffoHTTPTransport = walletWaffoSDKTransport(func(ctx context.Context, request *waffonet.HttpRequest) (*waffonet.HttpResponse, error) {
					response, err := transport.Send(ctx, request)
					switch scenario.name {
					case "network_failure":
						return nil, errors.New("simulated inquiry response loss")
					case "nil_http_response":
						return nil, nil
					case "http_unauthorized_with_valid_body":
						response.StatusCode = http.StatusUnauthorized
					case "http_server_error_with_valid_body":
						response.StatusCode = http.StatusInternalServerError
					case "bad_query_signature":
						if err == nil {
							response.Headers["X-SIGNATURE"] = "invalid"
						}
					case "missing_query_signature":
						delete(response.Headers, core.HeaderSignature)
					case "empty_query_signature":
						response.Headers[core.HeaderSignature] = ""
					case "blank_query_signature":
						response.Headers[core.HeaderSignature] = " \t "
					case "lowercase_query_signature", "mixed_case_query_signature":
						header := "x-signature"
						if scenario.name == "mixed_case_query_signature" {
							header = "X-SiGnAtUrE"
						}
						signature := response.GetHeader(core.HeaderSignature)
						delete(response.Headers, core.HeaderSignature)
						response.Headers[header] = signature
					}
					return response, err
				})
			}
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			assert.Equal(t, http.StatusOK, recorder.Code)
			assert.True(t, waffoutils.Verify(recorder.Body.String(), recorder.Header().Get(core.HeaderSignature), keys.PublicKey), "provider acknowledgment must retain its real response signature")
			expectedStatus, expectedQuota, expectedAffQuota, expectedFacts := common.TopUpStatusPending, -10, 7, int64(0)
			if scenario.accepted {
				assert.JSONEq(t, `{"message":"success"}`, recorder.Body.String())
				if scenario.closed {
					expectedStatus = common.TopUpStatusFailed
				} else {
					expectedStatus, expectedQuota, expectedAffQuota, expectedFacts = common.TopUpStatusSuccess, 990, 107, 1
				}
			} else {
				assert.JSONEq(t, `{"message":"failed"}`, recorder.Body.String())
			}
			require.NoError(t, model.DB.First(topUp, topUp.Id).Error)
			assert.Equal(t, expectedStatus, topUp.Status)
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, expectedQuota, buyer.Quota)
			assert.Equal(t, expectedAffQuota, inviter.AffQuota)
			var facts int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			assert.Equal(t, expectedFacts, facts)
			if scenario.subNotice != nil {
				// A subscription notification isn't wallet proof. Only a separate
				// matching one-time notification can recover the original order.
				delete(result, "subscriptionInfo")
				request = signedWalletWebhookRequest(t, keys, model.PaymentProviderWaffo, map[string]any{"eventType": "PAYMENT_NOTIFICATION", "result": result})
				callbackBody, err = io.ReadAll(request.Body)
				require.NoError(t, err)
			} else {
				assert.EqualValues(t, 1, transport.requests.Load(), "terminal notification must query the merchant-authenticated original order")
			}
			// Restore the provider's original fact and replay the exact signed
			// notification. A retry does not need a replacement local order.
			transport.setResult(result)
			service.WaffoHTTPTransport = transport
			retry := request.Clone(t.Context())
			retry.Body = io.NopCloser(bytes.NewReader(callbackBody))
			retryResponse := httptest.NewRecorder()
			router.ServeHTTP(retryResponse, retry)
			assert.Equal(t, http.StatusOK, retryResponse.Code)
			assert.True(t, waffoutils.Verify(retryResponse.Body.String(), retryResponse.Header().Get(core.HeaderSignature), keys.PublicKey))
			assert.JSONEq(t, `{"message":"success"}`, retryResponse.Body.String())
			// After commit, even an inquiry outage cannot prevent idempotent
			// cache recovery or cause a second credit.
			service.WaffoHTTPTransport = walletWaffoSDKTransport(func(context.Context, *waffonet.HttpRequest) (*waffonet.HttpResponse, error) {
				t.Error("committed order unexpectedly depends on provider inquiry")
				return nil, errors.New("provider unavailable after commit")
			})
			retry = request.Clone(t.Context())
			retry.Body = io.NopCloser(bytes.NewReader(callbackBody))
			retryResponse = httptest.NewRecorder()
			router.ServeHTTP(retryResponse, retry)
			assert.Equal(t, http.StatusOK, retryResponse.Code)
			assert.True(t, waffoutils.Verify(retryResponse.Body.String(), retryResponse.Header().Get(core.HeaderSignature), keys.PublicKey))
			assert.JSONEq(t, `{"message":"success"}`, retryResponse.Body.String())
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			if scenario.closed {
				assert.Equal(t, -10, buyer.Quota)
				assert.Equal(t, 7, inviter.AffQuota)
				assert.Zero(t, facts)
			} else {
				assert.Equal(t, 990, buyer.Quota)
				assert.Equal(t, 107, inviter.AffQuota)
				assert.EqualValues(t, 1, facts)
			}
		})
	}
}

func TestWalletCheckoutRejectsUnroutableConfiguredAddresses(t *testing.T) {
	const site = "https://site.example"
	longBase := site + "/" + strings.Repeat("a", 1024-len(site+"/"))
	for _, tc := range []struct {
		name, provider, server, callback, notify, returnURL string
	}{
		{"waffo_callback_base_with_query", model.PaymentProviderWaffo, site, "https://pay.example/gateway?lang=en", "", ""},
		{"waffo_relative_notification", model.PaymentProviderWaffo, site, "", "/notify", ""},
		{"waffo_return_base_with_fragment", model.PaymentProviderWaffo, site + "/#dashboard", "", "https://pay.example/notify", ""},
		{"waffo_relative_return", model.PaymentProviderWaffo, site, "", "", "/wallet"},
		{"waffo_browser_local_return", model.PaymentProviderWaffo, site, "", "", "about:blank"},
		{"waffo_return_with_invalid_port", model.PaymentProviderWaffo, site, "", "", "https://site.example:65536/wallet"},
		{"waffo_non_http_notification", model.PaymentProviderWaffo, site, "", "merchantapp://payments/notify", ""},
		{"waffo_long_notification", model.PaymentProviderWaffo, site, "", longBase + "a", ""},
		{"waffo_long_derived_return", model.PaymentProviderWaffo, longBase, "", site + "/notify", ""},
		{"stripe_default_redirect_with_query", model.PaymentProviderStripe, site + "/gateway?lang=en", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, _ := walletCheckoutFixture(t)
			oldServer, oldCallback := system_setting.ServerAddress, operation_setting.CustomCallbackAddress
			oldNotify, oldReturn := setting.WaffoNotifyUrl, setting.WaffoReturnUrl
			t.Cleanup(func() {
				system_setting.ServerAddress, operation_setting.CustomCallbackAddress = oldServer, oldCallback
				setting.WaffoNotifyUrl, setting.WaffoReturnUrl = oldNotify, oldReturn
			})
			system_setting.ServerAddress, operation_setting.CustomCallbackAddress = tc.server, tc.callback
			setting.WaffoNotifyUrl, setting.WaffoReturnUrl = tc.notify, tc.returnURL

			requests := 0
			handler := RequestWaffoPay
			if tc.provider == model.PaymentProviderStripe {
				handler = RequestStripePay
				previous := stripe.GetBackend(stripe.APIBackend)
				stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
					MaxNetworkRetries: stripe.Int64(0),
					HTTPClient: &http.Client{Transport: walletCheckoutTransport(func(*http.Request) (*http.Response, error) {
						requests++
						return nil, errors.New("local checkout fixture")
					})},
				}))
				t.Cleanup(func() { stripe.SetBackend(stripe.APIBackend, previous) })
			} else {
				service.WaffoHTTPTransport = walletWaffoSDKTransport(func(context.Context, *waffonet.HttpRequest) (*waffonet.HttpResponse, error) {
					requests++
					return nil, errors.New("local checkout fixture")
				})
			}
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, handler)
			request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(fmt.Sprintf(`{"amount":100,"payment_method":%q}`, tc.provider)))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			assert.Equal(t, http.StatusOK, response.Code)
			assert.Contains(t, response.Body.String(), "Payment configuration error")
			assert.Zero(t, requests)
			var count int64
			require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&count).Error)
			assert.Zero(t, count)
		})
	}
}

func TestWalletStripeCheckoutCustomRedirects(t *testing.T) {
	const base = "https://site.example/gate%2Fway"
	const success = "https://shop.example:8443/orders?session={CHECKOUT_SESSION_ID}#done"
	const cancel = "https://shop.example/billing/%2F?view=wallet"
	oldDomains, oldServer := constant.TrustedRedirectDomains, system_setting.ServerAddress
	t.Cleanup(func() { constant.TrustedRedirectDomains, system_setting.ServerAddress = oldDomains, oldServer })
	constant.TrustedRedirectDomains = []string{"shop.example"}
	for _, tc := range []struct {
		name, server, success, cancel, wantSuccess, wantCancel, errorKey string
	}{
		{"custom_success", base + "/", success, "", success, base + "/wallet", ""},
		{"custom_cancel", base, "", cancel, base + "/usage-logs", cancel, ""},
		{"both_custom", "/unused", success, cancel, success, cancel, ""},
		{"invalid_success_port", base, "https://shop.example:65536/p", cancel, "", "", "Payment success redirect URL is not in the trusted domain list"},
		{"invalid_cancel_port", base, "", "https://shop.example:0/p", "", "", "Payment cancel redirect URL is not in the trusted domain list"},
		{"untrusted_override", base, success, "https://elsewhere.example/p", "", "", "Payment cancel redirect URL is not in the trusted domain list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, _ := walletCheckoutFixture(t)
			system_setting.ServerAddress = tc.server
			var sent url.Values
			previous := stripe.GetBackend(stripe.APIBackend)
			t.Cleanup(func() { stripe.SetBackend(stripe.APIBackend, previous) })
			stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
				MaxNetworkRetries: stripe.Int64(0),
				HTTPClient: &http.Client{Transport: walletCheckoutTransport(func(r *http.Request) (*http.Response, error) {
					require.NoError(t, r.ParseForm())
					sent = r.PostForm
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":"cs_fixture","url":"https://checkout.example/session"}`))}, nil
				})},
			}))
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestStripePay)
			body, err := common.Marshal(StripePayRequest{Amount: 100, PaymentMethod: model.PaymentMethodStripe, SuccessURL: tc.success, CancelURL: tc.cancel})
			require.NoError(t, err)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/checkout", bytes.NewReader(body)))
			var orders int64
			require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&orders).Error)
			if tc.errorKey != "" {
				assert.Equal(t, http.StatusBadRequest, w.Code)
				assert.Contains(t, w.Body.String(), tc.errorKey)
				assert.Nil(t, sent)
				assert.Zero(t, orders)
				return
			}
			require.Contains(t, w.Body.String(), `"message":"success"`)
			assert.Equal(t, tc.wantSuccess, sent.Get("success_url"))
			assert.Equal(t, tc.wantCancel, sent.Get("cancel_url"))
			assert.EqualValues(t, 1, orders)
		})
	}
}

func TestWalletWaffoCreateRequiresAuthenticHTTPResponse(t *testing.T) {
	const returnPrefix = "https://merchant.example/checkout%2Fdone?lang=zh#"
	returnAtLimit := returnPrefix + strings.Repeat("界", 1024-len(returnPrefix))
	for _, tc := range []struct {
		name                               string
		status                             int
		signature                          string
		code                               string
		accepted                           bool
		rejected                           bool
		customCallback                     string
		notifyOverride                     string
		wantNotify                         string
		server, returnOverride, wantReturn string
	}{
		{name: "valid_signed", status: 200, signature: "valid", code: "0", accepted: true},
		{name: "default_callback_trailing_slash", status: 200, signature: "valid", code: "0", accepted: true, customCallback: "https://callback.example.invalid/gateway/", wantNotify: "https://callback.example.invalid/gateway/api/waffo/webhook",
			server: "https://merchant.example/shop%2Ffront/", wantReturn: "https://merchant.example/shop%2Ffront/wallet?show_history=true"},
		{name: "explicit_callback_override", status: 200, signature: "valid", code: "0", accepted: true, customCallback: "/unused", notifyOverride: "https://waffo.example.invalid/explicit-webhook/?site=local", wantNotify: "https://waffo.example.invalid/explicit-webhook/?site=local",
			server: "/unused", returnOverride: returnAtLimit, wantReturn: returnAtLimit},
		{name: "lowercase_signature", status: 200, signature: "lowercase", code: "0", accepted: true},
		{name: "mixed_case_signature", status: 200, signature: "mixed_case", code: "0", accepted: true},
		{name: "other_payment_request", status: 200, signature: "valid", code: "0"},
		{name: "other_merchant_order", status: 200, signature: "valid", code: "0"},
		{name: "missing_payment_request", status: 200, signature: "valid", code: "0"},
		{name: "missing_merchant_order", status: 200, signature: "valid", code: "0"},
		{name: "blank_checkout_url", status: 200, signature: "valid", code: "0"},
		{name: "relative_web_action", status: 200, signature: "valid", code: "0"},
		{name: "app_link_in_web_action", status: 200, signature: "valid", code: "0"},
		{name: "browser_local_deep_link", status: 200, signature: "valid", code: "0"},
		{name: "legacy_plain_link", status: 200, signature: "valid", code: "0", accepted: true},
		{name: "deep_link_web_fallback", status: 200, signature: "valid", code: "0", accepted: true},
		{name: "missing_action_url", status: 200, signature: "valid", code: "0"},
		{name: "malformed_action_json", status: 200, signature: "valid", code: "0"},
		{name: "valid_deep_link", status: 200, signature: "valid", code: "0", accepted: true,
			server: "https://merchant.example", returnOverride: "merchantapp://wallet/receipt?id=1", wantReturn: "merchantapp://wallet/receipt?id=1"},
		{name: "paid_with_old_action", status: 200, signature: "valid", code: "0"},
		{name: "closed_with_old_action", status: 200, signature: "valid", code: "0"},
		{name: "nil_response", status: 200, signature: "valid", code: "0"},
		{name: "network_failure", status: 200, signature: "valid", code: "0"},
		{name: "unknown_status", status: 200, signature: "valid", code: "E0001"},
		{name: "idempotency_conflict", status: 200, signature: "valid", code: "A0011"},
		{name: "creation_in_progress", status: 200, signature: "valid", code: "A0040"},
		{name: "unclassified_response_code", status: 200, signature: "valid", code: "unknown"},
		{name: "missing_signature", status: 200, signature: "missing", code: "0"},
		{name: "empty_signature", status: 200, signature: "empty", code: "0"},
		{name: "blank_signature", status: 200, signature: "blank", code: "0"},
		{name: "bad_signature", status: 200, signature: "bad", code: "0"},
		{name: "http500_signed_success", status: 500, signature: "valid", code: "0"},
		{name: "http401_signed_success", status: 401, signature: "valid", code: "0"},
		{name: "unsigned_rejection", status: 200, signature: "missing", code: "A0003"},
		{name: "signed_rejection", status: 200, signature: "valid", code: "A0003", rejected: true},
		{name: "documented_validation_refusal", status: 400, signature: "valid", code: "A0003", rejected: true},
		{name: "documented_credential_refusal", status: 401, signature: "valid", code: "A0001", rejected: true},
		{name: "documented_policy_refusal", status: 406, signature: "valid", code: "D0001", rejected: true},
		{name: "refusal_wrong_http_status", status: 401, signature: "valid", code: "A0003"},
		{name: "refusal_invalid_signature", status: 400, signature: "bad", code: "A0003"},
		{name: "refusal_with_checkout_action", status: 200, signature: "valid", code: "A0003"},
		{name: "refusal_with_acquiring_order", status: 400, signature: "valid", code: "A0003"},
		{name: "refusal_for_other_order", status: 200, signature: "valid", code: "A0003"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			oldPrice, oldMin := setting.WaffoUnitPrice, setting.WaffoMinTopUp
			oldMerchant, oldCurrency := setting.WaffoMerchantId, setting.WaffoCurrency
			oldCustom, oldNotify := operation_setting.CustomCallbackAddress, setting.WaffoNotifyUrl
			oldServer, oldReturn := system_setting.ServerAddress, setting.WaffoReturnUrl
			t.Cleanup(func() {
				setting.WaffoUnitPrice, setting.WaffoMinTopUp = oldPrice, oldMin
				setting.WaffoMerchantId, setting.WaffoCurrency = oldMerchant, oldCurrency
				operation_setting.CustomCallbackAddress, setting.WaffoNotifyUrl = oldCustom, oldNotify
				system_setting.ServerAddress, setting.WaffoReturnUrl = oldServer, oldReturn
			})
			setting.WaffoUnitPrice, setting.WaffoMinTopUp = 1, 1
			setting.WaffoMerchantId, setting.WaffoCurrency = "merchant_checkout", "USD"
			if tc.wantNotify != "" {
				operation_setting.CustomCallbackAddress, setting.WaffoNotifyUrl = tc.customCallback, tc.notifyOverride
			}
			if tc.wantReturn != "" {
				system_setting.ServerAddress, setting.WaffoReturnUrl = tc.server, tc.returnOverride
			}
			inquiryTransport := service.WaffoHTTPTransport
			var outgoing order.CreateOrderParams
			service.WaffoHTTPTransport = walletWaffoSDKTransport(func(_ context.Context, request *waffonet.HttpRequest) (*waffonet.HttpResponse, error) {
				require.True(t, strings.HasSuffix(request.URL, "/order/create"))
				require.True(t, waffoutils.Verify(string(request.Body), request.Headers["X-SIGNATURE"], keys.PublicKey))
				require.NoError(t, common.Unmarshal(request.Body, &outgoing))
				created := order.CreateOrderData{
					MerchantOrderID: outgoing.MerchantOrderID, PaymentRequestID: outgoing.PaymentRequestID,
					OrderAction: "{\"actionType\":\"REDIRECT\",\"webUrl\":\"https://checkout.example.invalid/audit-unverified\"}",
				}
				switch tc.name {
				case "other_payment_request":
					created.PaymentRequestID = "another-payment-request"
				case "other_merchant_order":
					created.MerchantOrderID = "another-merchant-order"
				case "missing_payment_request":
					created.PaymentRequestID = ""
				case "missing_merchant_order":
					created.MerchantOrderID = ""
				case "blank_checkout_url":
					created.OrderAction = `{"actionType":"WEB","webUrl":"   "}`
				case "relative_web_action":
					created.OrderAction = `{"actionType":"WEB","webUrl":"/checkout/session"}`
				case "app_link_in_web_action":
					created.OrderAction = `{"actionType":"WEB","webUrl":"merchantapp://checkout/receipt"}`
				case "browser_local_deep_link":
					created.OrderAction = `{"actionType":"DEEPLINK","deeplinkUrl":"about:blank"}`
				case "legacy_plain_link":
					created.OrderAction = "https://checkout.example.invalid/legacy?order=1#payment"
				case "deep_link_web_fallback":
					created.OrderAction = `{"actionType":"DEEPLINK","webUrl":"https://checkout.example.invalid/fallback"}`
				case "missing_action_url":
					created.OrderAction = `{"actionType":"WEB"}`
				case "malformed_action_json":
					created.OrderAction = `{"actionType":`
				case "valid_deep_link":
					created.OrderStatus = core.OrderStatusAuthorizationRequired
					created.OrderAction = `{"actionType":"DEEPLINK","deeplinkUrl":"alipays://platformapi/startapp?appId=20000067"}`
				case "paid_with_old_action":
					created.OrderStatus = core.OrderStatusPaySuccess
				case "closed_with_old_action":
					created.OrderStatus = core.OrderStatusOrderClose
				}
				envelope := map[string]any{"code": tc.code}
				if tc.code == "0" || tc.name == "refusal_with_checkout_action" {
					envelope["data"] = created
				} else if tc.name == "refusal_with_acquiring_order" {
					envelope["data"] = order.CreateOrderData{AcquiringOrderID: "platform-order"}
				} else if tc.name == "refusal_for_other_order" {
					envelope["data"] = order.CreateOrderData{PaymentRequestID: "other-request"}
				}
				body, err := common.Marshal(envelope)
				require.NoError(t, err)
				headers := map[string]string{}
				switch tc.signature {
				case "valid", "lowercase", "mixed_case":
					signature, err := waffoutils.Sign(string(body), keys.PrivateKey)
					require.NoError(t, err)
					header := core.HeaderSignature
					if tc.signature == "lowercase" {
						header = "x-signature"
					} else if tc.signature == "mixed_case" {
						header = "X-SiGnAtUrE"
					}
					headers[header] = signature
				case "empty":
					headers[core.HeaderSignature] = ""
				case "blank":
					headers[core.HeaderSignature] = " \t "
				case "bad":
					headers[core.HeaderSignature] = "invalid"
				}
				if tc.name == "nil_response" {
					return nil, nil
				}
				if tc.name == "network_failure" {
					return nil, context.DeadlineExceeded
				}
				return waffonet.NewHttpResponse(tc.status, headers, body), nil
			})
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestWaffoPay)
			request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader("{\"amount\":100}"))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.NotEmpty(t, outgoing.PaymentRequestID)
			if tc.wantNotify != "" {
				assert.Equal(t, tc.wantNotify, outgoing.NotifyURL)
			}
			if tc.wantReturn != "" {
				assert.Equal(t, tc.wantReturn, outgoing.SuccessRedirectURL)
				assert.Equal(t, tc.wantReturn, outgoing.FailedRedirectURL)
			}
			var decoded struct {
				Message    string
				MessageKey string `json:"message_key"`
				TradeNo    string `json:"trade_no"`
				Data       json.RawMessage
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &decoded))
			if tc.accepted {
				assert.Equal(t, "success", decoded.Message)
				if tc.name == "valid_deep_link" {
					assert.Contains(t, string(decoded.Data), `"payment_url":"alipays://platformapi/startapp?appId=20000067"`)
				} else if tc.name == "legacy_plain_link" {
					assert.Contains(t, string(decoded.Data), `"payment_url":"https://checkout.example.invalid/legacy?order=1#payment"`)
				} else if tc.name == "deep_link_web_fallback" {
					assert.Contains(t, string(decoded.Data), `"payment_url":"https://checkout.example.invalid/fallback"`)
				}
			} else {
				assert.Equal(t, "error", decoded.Message)
				if tc.rejected {
					assert.Equal(t, "Failed to start payment", decoded.MessageKey)
					assert.Empty(t, decoded.TradeNo)
				} else {
					assert.Equal(t, "Payment request result is unknown. Check Order History before trying again.", decoded.MessageKey)
					assert.Equal(t, outgoing.PaymentRequestID, decoded.TradeNo)
				}
				assert.NotContains(t, response.Body.String(), "audit-unverified")
			}
			stored, err := model.GetTopUpByTradeNoWithError(outgoing.PaymentRequestID)
			require.NoError(t, err)
			status := common.TopUpStatusPending
			if tc.rejected {
				status = common.TopUpStatusFailed
			}
			assert.Equal(t, status, stored.Status)
			assert.Equal(t, outgoing.MerchantOrderID, stored.TradeNo)
			assert.Equal(t, outgoing.PaymentRequestID, stored.TradeNo)
			assert.Equal(t, 902, stored.UserId)
			require.NotNil(t, stored.CreditedQuota)
			assert.Equal(t, 1000, *stored.CreditedQuota)
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, -10, buyer.Quota)
			assert.Equal(t, 7, inviter.AffQuota)
			var rebates int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
			assert.Zero(t, rebates)

			// An unknown checkout outcome still belongs to the original frozen
			// order. Verified notifications can recover it exactly once.
			service.WaffoHTTPTransport = inquiryTransport
			common.QuotaPerUnit = 100
			paid := tc.name != "closed_with_old_action"
			for range 2 {
				callback := httptest.NewRecorder()
				router.ServeHTTP(callback, walletWebhookRequest(t, keys, model.PaymentProviderWaffo, stored.TradeNo, "90", paid))
				if tc.rejected {
					assert.JSONEq(t, `{"message":"failed"}`, callback.Body.String())
				} else {
					assert.JSONEq(t, `{"message":"success"}`, callback.Body.String())
				}
			}
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
			if tc.rejected || !paid {
				require.NoError(t, model.DB.First(stored, stored.Id).Error)
				assert.Equal(t, common.TopUpStatusFailed, stored.Status)
				assert.Equal(t, -10, buyer.Quota)
				assert.Equal(t, 7, inviter.AffQuota)
				assert.Zero(t, rebates)
			} else {
				assert.Equal(t, 990, buyer.Quota)
				assert.Equal(t, 107, inviter.AffQuota)
				assert.EqualValues(t, 1, rebates)
			}
		})
	}
}

func TestWalletWaffoMissingCheckoutOutcomePreservesLateSettlement(t *testing.T) {
	t.Run("handler freezes authenticated SDK checkout", func(t *testing.T) {
		router, keys := walletCheckoutFixture(t)
		oldPrice, oldMin := setting.WaffoUnitPrice, setting.WaffoMinTopUp
		oldMerchant, oldCurrency := setting.WaffoMerchantId, setting.WaffoCurrency
		t.Cleanup(func() {
			setting.WaffoUnitPrice, setting.WaffoMinTopUp = oldPrice, oldMin
			setting.WaffoMerchantId, setting.WaffoCurrency = oldMerchant, oldCurrency
		})
		setting.WaffoUnitPrice, setting.WaffoMinTopUp = 1, 1
		setting.WaffoMerchantId, setting.WaffoCurrency = "merchant_checkout", "USD"
		inquiryTransport := service.WaffoHTTPTransport
		var outgoing order.CreateOrderParams
		service.WaffoHTTPTransport = walletWaffoSDKTransport(func(_ context.Context, request *waffonet.HttpRequest) (*waffonet.HttpResponse, error) {
			require.True(t, strings.HasSuffix(request.URL, "/order/create"))
			require.Equal(t, "fixture", request.Headers["X-API-KEY"])
			require.True(t, waffoutils.Verify(string(request.Body), request.Headers["X-SIGNATURE"], keys.PublicKey))
			require.NoError(t, common.Unmarshal(request.Body, &outgoing))
			// The local identity and credit must exist before the SDK sends.
			stored, err := model.GetTopUpByTradeNoWithError(outgoing.PaymentRequestID)
			require.NoError(t, err)
			require.NotNil(t, stored.CreditedQuota)
			assert.Equal(t, 1000, *stored.CreditedQuota)
			assert.Equal(t, 902, stored.UserId)
			body, err := common.Marshal(map[string]any{"code": "0", "data": order.CreateOrderData{MerchantOrderID: outgoing.MerchantOrderID, PaymentRequestID: outgoing.PaymentRequestID, OrderAction: `{"actionType":"REDIRECT","webUrl":"https://checkout.example.invalid/waffo"}`}})
			require.NoError(t, err)
			signature, err := waffoutils.Sign(string(body), keys.PrivateKey)
			require.NoError(t, err)
			return waffonet.NewHttpResponse(http.StatusOK, map[string]string{"X-SIGNATURE": signature}, body), nil
		})
		router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestWaffoPay)
		request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":100,"user_id":901,"orderAmount":"0","orderCurrency":"EUR","merchantOrderId":"client-selected"}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		var checkoutResponse struct {
			Message string            `json:"message"`
			Data    map[string]string `json:"data"`
		}
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &checkoutResponse))
		require.Equal(t, "success", checkoutResponse.Message)
		require.Equal(t, "https://checkout.example.invalid/waffo", checkoutResponse.Data["payment_url"])
		assert.Equal(t, outgoing.PaymentRequestID, outgoing.MerchantOrderID)
		assert.NotEqual(t, "client-selected", outgoing.MerchantOrderID)
		assert.LessOrEqual(t, len(outgoing.PaymentRequestID), 32)
		assert.Equal(t, "100.00", outgoing.OrderAmount)
		assert.Equal(t, "USD", outgoing.OrderCurrency)
		require.NotNil(t, outgoing.MerchantInfo)
		assert.Equal(t, "merchant_checkout", outgoing.MerchantInfo.MerchantID)
		require.NotNil(t, outgoing.UserInfo)
		assert.Equal(t, "902", outgoing.UserInfo.UserID)
		assert.Equal(t, "902@examples.com", outgoing.UserInfo.UserEmail)
		require.NotNil(t, outgoing.PaymentInfo)
		assert.Equal(t, "ONE_TIME_PAYMENT", outgoing.PaymentInfo.ProductName)
		service.WaffoHTTPTransport = inquiryTransport
		common.QuotaPerUnit, setting.WaffoUnitPrice = 100, 9
		for range 2 {
			callback := httptest.NewRecorder()
			router.ServeHTTP(callback, walletWebhookRequest(t, keys, model.PaymentProviderWaffo, outgoing.PaymentRequestID, "90.00", true))
			assert.JSONEq(t, `{"message":"success"}`, callback.Body.String())
		}
		var buyer, inviter model.User
		require.NoError(t, model.DB.First(&buyer, 902).Error)
		require.NoError(t, model.DB.First(&inviter, 901).Error)
		assert.Equal(t, 990, buyer.Quota)
		assert.Equal(t, 107, inviter.AffQuota)
		var facts int64
		require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
		assert.EqualValues(t, 1, facts)
	})
	t.Run("generated id fits provider contract", func(t *testing.T) {
		router, keys := walletCheckoutFixture(t)
		oldPrice, oldMin := setting.WaffoUnitPrice, setting.WaffoMinTopUp
		t.Cleanup(func() { setting.WaffoUnitPrice, setting.WaffoMinTopUp = oldPrice, oldMin })
		setting.WaffoUnitPrice, setting.WaffoMinTopUp = 1, 1
		user := model.User{Id: 100000, Username: "waffo-large-user-id", AffCode: "waffo-large-user", Status: common.UserStatusEnabled, Group: "default", Quota: -10}
		require.NoError(t, model.DB.Create(&user).Error)
		router.POST("/checkout", func(c *gin.Context) { c.Set("id", user.Id) }, RequestWaffoPay)
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // The real SDK cannot contact the payment platform.
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/checkout", strings.NewReader(`{"amount":100}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		var stored model.TopUp
		require.NoError(t, model.DB.Where("user_id = ?", user.Id).First(&stored).Error)
		// Waffo's paymentRequestId is also our persisted merchantOrderId.
		// The published Create Order schema limits paymentRequestId to 32.
		assert.LessOrEqual(t, len(stored.TradeNo), 32)
		assert.Equal(t, common.TopUpStatusPending, stored.Status)
		for range 2 {
			callback := httptest.NewRecorder()
			router.ServeHTTP(callback, walletWebhookRequest(t, keys, model.PaymentProviderWaffo, stored.TradeNo, "100.00", true))
			assert.JSONEq(t, `{"message":"success"}`, callback.Body.String())
		}
		require.NoError(t, model.DB.First(&user, user.Id).Error)
		assert.Equal(t, 990, user.Quota)
	})
	for _, tc := range []struct {
		name, body    string
		nilResponse   bool
		wantFailed    bool
		sdkError      bool
		settledBefore bool
		wantURL       string
	}{
		{name: "nil_response", nilResponse: true},
		{name: "empty_object", body: "{}"},
		{name: "json_null", body: "null"},
		{name: "null_code", body: "{\"code\":null}"},
		{name: "empty_code", body: "{\"code\":\"\"}"},
		{name: "whitespace_code", body: "{\"code\":\" \\t\\n\"}"},
		{name: "missing_code_with_checkout", body: "{\"data\":{\"orderAction\":\"https://checkout.example.invalid/accepted\"}}"},
		{name: "success_missing_checkout", body: "{\"code\":\"0\",\"data\":{}}"},
		{name: "unknown_status", body: "{\"code\":\"E0001\"}", sdkError: true},
		{name: "explicit_rejection", body: "{\"code\":\"A0003\"}", wantFailed: true},
		{name: "rejection_after_payment", body: "{\"code\":\"A0003\"}", settledBefore: true},
		{name: "successful_checkout", body: "{\"code\":\"0\",\"data\":{\"paymentRequestId\":\"waffo-missing-outcome\",\"merchantOrderId\":\"waffo-missing-outcome\",\"orderAction\":\"https://checkout.example.invalid/accepted\"}}", wantURL: "https://checkout.example.invalid/accepted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			topUp := walletWebhookOrder(t, model.PaymentProviderWaffo, "waffo-missing-outcome")
			if tc.settledBefore {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, walletWebhookRequest(t, keys, model.PaymentProviderWaffo, topUp.TradeNo, "90", true))
				assert.JSONEq(t, "{\"message\":\"success\"}", response.Body.String())
			}
			var sdkResponse *core.ApiResponse[order.CreateOrderData]
			var wire *waffonet.HttpResponse
			if !tc.nilResponse {
				sdk, err := getWaffoSDK()
				require.NoError(t, err)
				cfg := sdk.GetConfig()
				requests := 0
				cfg.CustomTransport = walletWaffoSDKTransport(func(_ context.Context, request *waffonet.HttpRequest) (*waffonet.HttpResponse, error) {
					requests++
					assert.True(t, waffoutils.Verify(string(request.Body), request.Headers["X-SIGNATURE"], keys.PublicKey))
					signature, err := waffoutils.Sign(tc.body, keys.PrivateKey)
					if err != nil {
						return nil, err
					}
					wire = waffonet.NewHttpResponse(http.StatusOK, map[string]string{"X-SIGNATURE": signature}, []byte(tc.body))
					return wire, nil
				})
				sdk = waffo.New(cfg)
				sdkResponse, err = sdk.Order().Create(t.Context(), &order.CreateOrderParams{MerchantOrderID: topUp.TradeNo}, nil)
				assert.Equal(t, 1, requests)
				if tc.sdkError {
					require.Error(t, err)
					require.Nil(t, sdkResponse)
				} else {
					require.NoError(t, err)
					require.NotNil(t, sdkResponse, "the installed SDK decodes JSON null into a response with an empty code")
				}
			}
			if !tc.sdkError {
				paymentURL, err := resolveWaffoCheckoutResponse(topUp, sdkResponse, wire)
				assert.Equal(t, tc.wantURL, paymentURL)
				if tc.wantURL == "" {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			}
			var stored model.TopUp
			require.NoError(t, model.DB.First(&stored, topUp.Id).Error)
			wantStatus := common.TopUpStatusPending
			if tc.wantFailed {
				wantStatus = common.TopUpStatusFailed
			}
			if tc.settledBefore {
				wantStatus = common.TopUpStatusSuccess
			}
			assert.Equal(t, wantStatus, stored.Status)
			require.NotNil(t, stored.CreditedQuota)
			assert.Equal(t, 1000, *stored.CreditedQuota)
			for range 2 {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, walletWebhookRequest(t, keys, model.PaymentProviderWaffo, topUp.TradeNo, "90", true))
				wantBody := "{\"message\":\"success\"}"
				if tc.wantFailed {
					wantBody = "{\"message\":\"failed\"}"
				}
				assert.JSONEq(t, wantBody, response.Body.String())
			}
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			require.NoError(t, model.DB.First(&stored, topUp.Id).Error)
			var facts []model.ReferralRebate
			require.NoError(t, model.DB.Where("top_up_id = ?", topUp.Id).Find(&facts).Error)
			if tc.wantFailed {
				assert.Equal(t, common.TopUpStatusFailed, stored.Status)
				assert.Zero(t, stored.CompleteTime)
				assert.Equal(t, -10, buyer.Quota)
				assert.Equal(t, 7, inviter.AffQuota)
				assert.Equal(t, 11, inviter.AffHistoryQuota)
				assert.Empty(t, facts)
			} else {
				assert.Equal(t, common.TopUpStatusSuccess, stored.Status)
				assert.Equal(t, 990, buyer.Quota)
				assert.Equal(t, 107, inviter.AffQuota)
				assert.Equal(t, 111, inviter.AffHistoryQuota)
				require.Len(t, facts, 1)
				assert.EqualValues(t, 1000, facts[0].CreditedQuota)
				assert.EqualValues(t, 100, facts[0].RewardQuota)
				assert.Equal(t, stored.CompleteTime, facts[0].SettledAt)
			}
		})
	}
}

// The controller operation audit runs inside the API panic boundary. Exercise
// a real SQL panic and its ordinary business rejection control, without changing
// production code or replacing authentication, settlement, or audit writes.
func TestWalletManualPanicAuditMatchesFinalResponse(t *testing.T) {
	for _, authMethod := range []string{"session", "access_token"} {
		for _, failure := range []string{"sql_panic", "post_commit_panic", "business_rejection", "written_response_panic", "disconnected_panic"} {
			t.Run(authMethod+"/"+failure, func(t *testing.T) {
				walletWebhookFixture(t)
				require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}))
				require.NoError(t, model.DB.Create(&model.User{Id: 903, Username: "manual_panic_admin", AffCode: "manual-panic-admin", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, AuthVersion: 1, Group: "default"}).Error)
				_, credential := createAccessTokenTestSession(t, 903, "manual-panic-audit")
				if authMethod == "access_token" {
					credential, _ = createScopedAccessToken(t, 903, time.Now().Unix()+3600, "billing:write")
				}
				const route = "/api/user/topup/complete"
				// Same relevant relative middleware order as SetApiRouter, then
				// its actual AdminAuth/controller. Compression cannot affect the
				// controller's earlier deferred audit snapshot.
				router := gin.New()
				router.Use(middleware.RequestId(), middleware.AccessTokenAudit(), middleware.PanicRecover())
				var requestContext *gin.Context
				router.POST(route, middleware.AdminAuth(), func(c *gin.Context) { requestContext = c }, AdminCompleteTopUp)
				order := walletWebhookOrder(t, model.PaymentProviderStripe, "manual-panic-original")
				if failure == "business_rejection" {
					require.NoError(t, model.UpdatePendingTopUpStatus(order.TradeNo, model.PaymentProviderStripe, common.TopUpStatusFailed))
				}
				var injected atomic.Int32
				require.NoError(t, model.DB.Callback().Query().After("gorm:query").Register("test:manual_panic_audit", func(tx *gorm.DB) {
					if failure != "business_rejection" && failure != "post_commit_panic" && tx.Statement.Table == "top_ups" && injected.CompareAndSwap(0, 1) {
						require.NoError(t, tx.Error)
						require.EqualValues(t, 1, tx.RowsAffected)
						if failure == "written_response_panic" {
							requestContext.Status(http.StatusAccepted)
							requestContext.Writer.WriteHeaderNow()
						}
						if failure == "disconnected_panic" {
							panic(&net.OpError{Op: "write", Net: "tcp", Err: &os.SyscallError{Syscall: "write", Err: syscall.EPIPE}})
						}
						panic("isolated-manual-private-panic")
					}
				}))
				t.Cleanup(func() { assert.NoError(t, model.DB.Callback().Query().Remove("test:manual_panic_audit")) })
				require.NoError(t, model.DB.Callback().Create().After("gorm:create").Register("test:manual_log_panic", func(tx *gorm.DB) {
					if failure == "post_commit_panic" && tx.Statement.Table == "logs" && injected.CompareAndSwap(0, 1) {
						require.NoError(t, tx.Error)
						require.EqualValues(t, 1, tx.RowsAffected)
						panic("isolated-manual-private-panic")
					}
				}))
				t.Cleanup(func() { assert.NoError(t, model.DB.Callback().Create().Remove("test:manual_log_panic")) })
				var log bytes.Buffer
				oldLog := common.ErrorLogWriter
				common.ErrorLogWriter = &log
				t.Cleanup(func() { common.ErrorLogWriter = oldLog })
				response := accessTokenRequest(router, http.MethodPost, route, credential, "", fmt.Sprintf(`{"trade_no":%q}`, order.TradeNo))
				wantStatus := http.StatusOK
				wantOrderStatus := common.TopUpStatusFailed
				if failure != "business_rejection" {
					wantStatus, wantOrderStatus = http.StatusInternalServerError, common.TopUpStatusPending
					require.EqualValues(t, 1, injected.Load(), "the real SQL query or post-settlement log insert must reach the panic boundary")
					switch failure {
					case "post_commit_panic":
						wantOrderStatus = common.TopUpStatusSuccess
					case "written_response_panic":
						wantStatus = http.StatusAccepted
					case "disconnected_panic":
						wantStatus = http.StatusOK
					}
					if failure == "disconnected_panic" {
						assert.Empty(t, response.Body.String())
					} else {
						assert.Contains(t, response.Body.String(), `"type":"new_api_panic"`)
					}
					assert.NotContains(t, response.Body.String(), "isolated-manual-private-panic")
					assert.Contains(t, log.String(), response.Header().Get(common.RequestIdKey))
				} else {
					require.Zero(t, injected.Load())
					assert.Contains(t, response.Body.String(), `"success":false`)
				}
				require.Equal(t, wantStatus, response.Code, response.Body.String())
				requestID := response.Header().Get(common.RequestIdKey)
				require.NotEmpty(t, requestID)
				var audits []model.AuditLog
				require.NoError(t, model.LOG_DB.Where("request_id = ?", requestID).Find(&audits).Error)
				var operation *model.AuditLog
				operationCount, patCount := 0, 0
				for index := range audits {
					entry := &audits[index]
					if entry.Action == "user.topup_complete" {
						operationCount++
						operation = entry
					}
					if entry.Category == model.AuditCategoryAccessToken {
						patCount++
						assert.Equal(t, wantStatus, entry.Status)
						if failure != "disconnected_panic" && failure != "written_response_panic" {
							assert.False(t, entry.Success)
						}
					}
				}
				require.Equal(t, 1, operationCount, "no duplicate fallback operation audit")
				require.NotNil(t, operation)
				require.NotNil(t, operation.Other.AuditInfo)
				if authMethod == "access_token" {
					assert.Equal(t, 1, patCount)
				} else {
					assert.Zero(t, patCount)
				}
				t.Logf("observed boundary=%s auth=%s http=%d operation=%d/%t audit_info=%d/%t pat_count=%d request_id=%s", failure, authMethod, response.Code, operation.Status, operation.Success, operation.Other.AuditInfo.Status, operation.Other.AuditInfo.Success, patCount, requestID)
				assert.Equal(t, wantStatus, operation.Status, "operation status must match final HTTP failure")
				assert.Equal(t, wantStatus, operation.Other.AuditInfo.Status)
				assert.False(t, operation.Success)
				assert.False(t, operation.Other.AuditInfo.Success)
				assert.Equal(t, authMethod, operation.AuthMethod)
				assert.Equal(t, 903, operation.UserId)
				require.NotNil(t, operation.Other.Op)
				params, err := common.Marshal(operation.Other.Op.Params)
				require.NoError(t, err)
				assert.JSONEq(t, fmt.Sprintf(`{"trade_no":%q}`, order.TradeNo), string(params))
				var invitee, inviter model.User
				require.NoError(t, model.DB.First(&invitee, 902).Error)
				require.NoError(t, model.DB.First(&inviter, 901).Error)
				require.NoError(t, model.DB.First(order, order.Id).Error)
				assert.Equal(t, wantOrderStatus, order.Status)
				var facts int64
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
				if failure != "post_commit_panic" {
					assert.Equal(t, -10, invitee.Quota)
					assert.Equal(t, []int{7, 11}, []int{inviter.AffQuota, inviter.AffHistoryQuota})
					assert.Nil(t, order.SettlementAudit)
					assert.Zero(t, order.CompleteTime)
					assert.Zero(t, facts)
					return
				}
				assert.Equal(t, 990, invitee.Quota)
				assert.Equal(t, []int{107, 111}, []int{inviter.AffQuota, inviter.AffHistoryQuota})
				require.EqualValues(t, 1, facts)
				settlement, err := order.GetSettlementAudit()
				require.NoError(t, err)
				require.NotNil(t, settlement)
				assert.Equal(t, "manual", settlement.Source)
				require.NotNil(t, settlement.Operator)
				assert.Equal(t, requestID, settlement.Operator.RequestID)
				firstAudit, firstCompleted := *order.SettlementAudit, order.CompleteTime
				require.Positive(t, firstCompleted)
				retry := accessTokenRequest(router, http.MethodPost, route, credential, "", fmt.Sprintf(`{"trade_no":%q}`, order.TradeNo))
				require.Equal(t, http.StatusOK, retry.Code)
				assert.Contains(t, retry.Body.String(), `"success":true`)
				require.NoError(t, model.DB.First(&invitee, 902).Error)
				require.NoError(t, model.DB.First(&inviter, 901).Error)
				require.NoError(t, model.DB.First(order, order.Id).Error)
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
				assert.Equal(t, 990, invitee.Quota)
				assert.Equal(t, []int{107, 111}, []int{inviter.AffQuota, inviter.AffHistoryQuota})
				assert.EqualValues(t, 1, facts)
				assert.Equal(t, firstAudit, *order.SettlementAudit)
				assert.Equal(t, firstCompleted, order.CompleteTime)
				var retried []model.AuditLog
				require.NoError(t, model.LOG_DB.Where("action = ?", "user.topup_complete").Order("id").Find(&retried).Error)
				require.Len(t, retried, 2)
				assert.Equal(t, requestID, retried[0].RequestId)
				assert.False(t, retried[0].Success)
				assert.True(t, retried[1].Success)
				assert.Equal(t, retry.Header().Get(common.RequestIdKey), retried[1].RequestId)

			})
		}
	}
}

// Successful saves must keep the same input unit after loading the same SQL
// rows in either order. Legacy-only rows are a supported historical format;
// when both formats exist, the canonical display type is authoritative.
func TestWalletDisplayOptionsRemainStableAcrossDatabaseReload(t *testing.T) {
	const canonical = "general_setting.quota_display_type"
	const legacy = "DisplayInCurrencyEnabled"
	for _, tc := range []struct {
		name, wantType, wantQuote string
		wantMoney                 float64
		wantQuota                 int
		saves                     [][2]string
		bulk                      map[string]string
		history                   []model.Option
	}{
		{name: "legacy_save_after_canonical", wantType: "TOKENS", wantQuote: "10.00", wantMoney: 10, wantQuota: 100, saves: [][2]string{{canonical, "USD"}, {legacy, "false"}}},
		{name: "canonical_cny_after_legacy", wantType: "CNY", wantQuote: "100.00", wantMoney: 100, wantQuota: 1000, saves: [][2]string{{legacy, "false"}, {canonical, "CNY"}}},
		{name: "canonical_custom_after_legacy", wantType: "CUSTOM", wantQuote: "100.00", wantMoney: 100, wantQuota: 1000, saves: [][2]string{{legacy, "false"}, {canonical, "CUSTOM"}}},
		{name: "canonical_wins_in_bulk", wantType: "CUSTOM", wantQuote: "100.00", wantMoney: 100, wantQuota: 1000, bulk: map[string]string{canonical: "CUSTOM", legacy: "false"}},
		{name: "legacy_only_tokens", wantType: "TOKENS", wantQuote: "10.00", wantMoney: 10, wantQuota: 100, history: []model.Option{{Key: legacy, Value: "false"}}},
		{name: "legacy_only_currency", wantType: "USD", wantQuote: "100.00", wantMoney: 100, wantQuota: 1000, history: []model.Option{{Key: legacy, Value: "true"}}},
		{name: "historical_conflict", wantType: "CUSTOM", wantQuote: "100.00", wantMoney: 100, wantQuota: 1000, history: []model.Option{{Key: canonical, Value: "CUSTOM"}, {Key: legacy, Value: "false"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, _ := walletCheckoutFixture(t)
			require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}))
			oldOptions := common.OptionMap
			common.OptionMap = make(map[string]string)
			t.Cleanup(func() { common.OptionMap = oldOptions })
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 901).Updates(map[string]any{"role": common.RoleRootUser, "auth_version": 1, "group": "default"}).Error)
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 902).Updates(map[string]any{"role": common.RoleCommonUser, "auth_version": 1, "group": "default"}).Error)
			_, rootToken := createAccessTokenTestSession(t, 901, "display-reload-root")
			_, userToken := createAccessTokenTestSession(t, 902, "display-reload-user")
			router.PUT("/api/option/", middleware.RootAuth(), UpdateOption)
			router.POST("/api/user/amount", middleware.DisableCache(), middleware.UserAuth(), RequestAmount)
			router.POST("/api/user/pay", middleware.DisableCache(), middleware.UserAuth(), RequestEpay)
			// These persisted test merchant values permit local Epay signing after
			// startup initialization; no request is sent to a payment platform.
			require.NoError(t, model.UpdateOptionsBulk(map[string]string{
				"PayAddress": operation_setting.PayAddress,
				"EpayId":     operation_setting.EpayId,
				"EpayKey":    operation_setting.EpayKey,
			}))
			originalResponse := accessTokenRequest(router, http.MethodPost, "/api/user/pay", userToken, "", `{"amount":100,"payment_method":"alipay"}`)
			require.Contains(t, originalResponse.Body.String(), `"message":"success"`)
			var original model.TopUp
			require.NoError(t, model.DB.First(&original).Error)
			require.NotNil(t, original.CreditedQuota)
			require.Equal(t, 100.0, original.Money)
			require.Equal(t, 1000, *original.CreditedQuota)

			for _, save := range tc.saves {
				body, err := common.Marshal(map[string]string{"key": save[0], "value": save[1]})
				require.NoError(t, err)
				response := accessTokenRequest(router, http.MethodPut, "/api/option/", rootToken, "", string(body))
				require.Equal(t, http.StatusOK, response.Code)
				require.Contains(t, response.Body.String(), `"success":true`)
			}
			if tc.bulk != nil {
				require.NoError(t, model.UpdateOptionsBulk(tc.bulk))
				assert.Equal(t, map[string]string{canonical: "CUSTOM", legacy: "false"}, tc.bulk, "normalization must not change the caller's map")
			}
			if len(tc.history) != 0 {
				require.NoError(t, model.DB.Create(&tc.history).Error)
			}
			wantLegacy := strconv.FormatBool(tc.wantType != "TOKENS")
			stages := []string{"database_ascending", "database_descending"}
			if len(tc.history) == 0 {
				stages = append([]string{"after_save"}, stages...)
				var canonicalRow, legacyRow model.Option
				require.NoError(t, model.DB.Where(&model.Option{Key: canonical}).First(&canonicalRow).Error)
				require.NoError(t, model.DB.Where(&model.Option{Key: legacy}).First(&legacyRow).Error)
				assert.Equal(t, tc.wantType, canonicalRow.Value)
				assert.Equal(t, wantLegacy, legacyRow.Value)
			}
			for _, stage := range stages {
				if stage != "after_save" {
					queries := 0
					require.NoError(t, model.DB.Callback().Query().Before("gorm:query").Register("fixture:display_load_order", func(tx *gorm.DB) {
						if tx.Statement.Table == "options" {
							queries++
							tx.Statement.AddClause(clause.OrderBy{Columns: []clause.OrderByColumn{{Column: clause.Column{Name: "key"}, Desc: stage == "database_descending"}}})
						}
					}))
					// Exercise startup's actual database loader, not a replacement
					// loader or a mock query. Root acceptance separately restarts main.
					operation_setting.GetGeneralSetting().QuotaDisplayType = "USD"
					model.InitOptionMap()
					require.NoError(t, model.DB.Callback().Query().Remove("fixture:display_load_order"))
					require.Positive(t, queries, "the configured database query order must be exercised")
				}
				assert.Equal(t, tc.wantType, operation_setting.GetQuotaDisplayType(), stage)
				assert.Equal(t, tc.wantType, common.OptionMap[canonical], stage)
				assert.Equal(t, wantLegacy, common.OptionMap[legacy], stage)
				quote := accessTokenRequest(router, http.MethodPost, "/api/user/amount", userToken, "", `{"amount":100}`)
				assert.Contains(t, quote.Body.String(), `"data":"`+tc.wantQuote+`"`, stage)
				checkout := accessTokenRequest(router, http.MethodPost, "/api/user/pay", userToken, "", `{"amount":100,"payment_method":"alipay"}`)
				require.Contains(t, checkout.Body.String(), `"message":"success"`, stage)
				var latest model.TopUp
				require.NoError(t, model.DB.Last(&latest).Error)
				require.NotNil(t, latest.CreditedQuota)
				assert.Equal(t, tc.wantMoney, latest.Money, stage)
				assert.Equal(t, tc.wantQuota, *latest.CreditedQuota, stage)
				t.Logf("dialect=%s stage=%s effective=%s quote=%s new_money=%v new_quota=%d", common.MainDatabaseType(), stage, operation_setting.GetQuotaDisplayType(), quote.Body.String(), latest.Money, *latest.CreditedQuota)
			}
			if len(tc.history) != 0 {
				var stored []model.Option
				require.NoError(t, model.DB.Where(clause.IN{Column: clause.Column{Name: "key"}, Values: []any{canonical, legacy}}).Find(&stored).Error)
				assert.ElementsMatch(t, tc.history, stored, "loading historical options must not rewrite SQL")
			}
			var orders []model.TopUp
			require.NoError(t, model.DB.Order("id").Find(&orders).Error)
			require.Len(t, orders, len(stages)+1)
			assert.Equal(t, original.TradeNo, orders[0].TradeNo)
			assert.Equal(t, 100.0, orders[0].Money)
			assert.Equal(t, 1000, *orders[0].CreditedQuota)
			for _, order := range orders {
				assert.Equal(t, common.TopUpStatusPending, order.Status)
				assert.Zero(t, order.CompleteTime)
			}
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, -10, buyer.Quota)
			assert.Equal(t, 7, inviter.AffQuota)
			assert.Equal(t, 11, inviter.AffHistoryQuota)
			var rebates int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
			assert.Zero(t, rebates)
		})
	}
}

// Checkout parameters are the gateway's durable callback destination. A valid
// base URL ending in a slash must not turn either Epay consumer's API path into
// a double-slash path that the gateway cannot acknowledge.
func TestEpayCheckoutCallbackBasePreservesReachablePaths(t *testing.T) {
	for _, tc := range []struct {
		name, custom, server, base string
	}{
		{"custom_normal", "https://callback.example.invalid", "https://dashboard.example.invalid", "https://callback.example.invalid"},
		{"custom_slashes", "https://callback.example.invalid///", "https://dashboard.example.invalid", "https://callback.example.invalid"},
		{"fallback_normal", "", "https://dashboard.example.invalid", "https://dashboard.example.invalid"},
		{"fallback_slash", "", "https://dashboard.example.invalid/", "https://dashboard.example.invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, _ := walletCheckoutFixture(t)
			oldCustom, oldServer := operation_setting.CustomCallbackAddress, system_setting.ServerAddress
			t.Cleanup(func() {
				operation_setting.CustomCallbackAddress, system_setting.ServerAddress = oldCustom, oldServer
			})
			operation_setting.CustomCallbackAddress, system_setting.ServerAddress = tc.custom, tc.server
			require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}))
			plan := model.SubscriptionPlan{Id: 99031, Title: "Callback base fixture", PriceAmount: 100, Enabled: true}
			require.NoError(t, model.DB.Create(&plan).Error)
			model.InvalidateSubscriptionPlanCache(plan.Id)
			t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(plan.Id) })
			router.POST("/wallet-checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestEpay)
			router.POST("/subscription-checkout", func(c *gin.Context) { c.Set("id", 902) }, SubscriptionRequestEpay)
			for _, endpoint := range []struct {
				path, body, notifyPath, returnURL string
			}{
				{"/wallet-checkout", `{"amount":100,"payment_method":"alipay"}`, "/api/user/epay/notify", "https://dashboard.example.invalid/usage-logs"},
				{"/subscription-checkout", `{"plan_id":99031,"payment_method":"alipay"}`, "/api/subscription/epay/notify", tc.base + "/api/subscription/epay/return"},
			} {
				request := httptest.NewRequest(http.MethodPost, endpoint.path, strings.NewReader(endpoint.body))
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				var checkout struct {
					Message string            `json:"message"`
					Data    map[string]string `json:"data"`
				}
				require.NoError(t, common.Unmarshal(response.Body.Bytes(), &checkout))
				require.Equal(t, "success", checkout.Message, response.Body.String())
				assert.Equal(t, tc.base+endpoint.notifyPath, checkout.Data["notify_url"], endpoint.path)
				assert.Equal(t, endpoint.returnURL, checkout.Data["return_url"], endpoint.path)
				verified, err := GetEpayClient().Verify(checkout.Data)
				require.NoError(t, err)
				assert.True(t, verified.VerifyStatus, "normalized URLs must be signed exactly as sent")
			}
			var wallet model.TopUp
			require.NoError(t, model.DB.First(&wallet).Error)
			assert.Equal(t, common.TopUpStatusPending, wallet.Status)
			assert.Equal(t, model.PaymentProviderEpay, wallet.PaymentProvider)
			require.NotNil(t, wallet.CreditedQuota)
			assert.Equal(t, 1000, *wallet.CreditedQuota)
			var subscription model.SubscriptionOrder
			require.NoError(t, model.DB.First(&subscription).Error)
			assert.Equal(t, common.TopUpStatusPending, subscription.Status)
			assert.NotEqual(t, wallet.TradeNo, subscription.TradeNo)
			var rebates int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
			assert.Zero(t, rebates, "checkout alone must not award a wallet rebate")
		})
	}
}

func TestWalletEpayCheckoutPreservesEscapedGatewayPath(t *testing.T) {
	for _, tc := range []struct{ mode, path string }{
		{operation_setting.EpaySignTypeMD5, "/submit.php"},
		{operation_setting.EpaySignTypeRSA, "/api/pay/submit"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			router, _ := walletCheckoutFixture(t)
			const gateway = "https://cashier.example/tenant%2Fone"
			operation_setting.PayAddress = gateway + "/?shop=1"
			payment := operation_setting.GetPaymentSetting()
			payment.EpaySignType = tc.mode
			if tc.mode == operation_setting.EpaySignTypeRSA {
				payment.EpayMerchantPrivateKey, payment.EpayPlatformPublicKey = newEpayRSAKeyPairForTest(t)
			}
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestEpay)
			r := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":100,"payment_method":"alipay"}`))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			var reply struct {
				Message, URL string
				Data         map[string]string
			}
			require.NoError(t, common.Unmarshal(w.Body.Bytes(), &reply))
			require.Equal(t, "success", reply.Message)
			assert.Equal(t, gateway+tc.path+"?shop=1", reply.URL)
			stored, err := model.GetTopUpByTradeNoWithError(reply.Data["out_trade_no"])
			require.NoError(t, err)
			assert.Equal(t, common.TopUpStatusPending, stored.Status)
			verified, err := GetEpayClient().Verify(reply.Data)
			require.NoError(t, err)
			assert.True(t, verified.VerifyStatus)
		})
	}
}

func TestWalletEpayCheckoutRequiresUsableCallbackAddresses(t *testing.T) {
	router, _ := walletCheckoutFixture(t)
	router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestEpay)
	oldCustom, oldServer := operation_setting.CustomCallbackAddress, system_setting.ServerAddress
	t.Cleanup(func() { operation_setting.CustomCallbackAddress, system_setting.ServerAddress = oldCustom, oldServer })
	for _, tc := range []struct{ name, callback, server string }{
		{"invalid return address", "https://notify.example.invalid", "https://wallet.example.invalid/%"},
		{"relative callback", "/proxy", "https://wallet.example.invalid/base"},
		{"unusable callback port", "https://notify.example.invalid:70000", "https://wallet.example.invalid"},
		{"query is not a base path", "https://notify.example.invalid/?site=1", "https://wallet.example.invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operation_setting.CustomCallbackAddress, system_setting.ServerAddress = tc.callback, tc.server
			r := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":100,"payment_method":"alipay"}`))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			require.NotPanics(t, func() { router.ServeHTTP(w, r) })
			assert.Contains(t, w.Body.String(), `"message":"error"`)
			var rows int64
			require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&rows).Error)
			assert.Zero(t, rows)
		})
	}
}

// A broken new-sale destination or a more restrictive method minimum must not
// prevent an already issued order from receiving its original paid callback.
func TestWalletEpayNewSaleRestrictionsPreserveIssuedOrder(t *testing.T) {
	for _, tc := range []struct{ name, base, minimum string }{
		{"relative gateway", "/cashier", ""},
		{"opaque gateway", "https:cashier", ""},
		{"non-browser gateway", "ftp://gateway.example.invalid", ""},
		{"invalid gateway port", "https://gateway.example.invalid:70000", ""},
		{"method minimum", "https://gateway.example.invalid", "100.01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestEpay)
			checkout := func(quantity int) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(fmt.Sprintf(`{"amount":%d,"payment_method":"alipay"}`, quantity)))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				router.ServeHTTP(w, r)
				return w
			}
			require.Contains(t, checkout(100).Body.String(), `"message":"success"`)
			var issued model.TopUp
			require.NoError(t, model.DB.First(&issued).Error)
			operation_setting.PayAddress = tc.base
			operation_setting.PayMethods = []map[string]string{{"name": "Alipay", "type": "alipay", "min_topup": tc.minimum}}
			w := checkout(100)
			var reply struct {
				Message string `json:"message"`
				URL     string `json:"url"`
			}
			require.NoError(t, common.Unmarshal(w.Body.Bytes(), &reply))
			assert.Equal(t, "error", reply.Message)
			assert.Empty(t, reply.URL)
			var count int64
			require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&count).Error)
			assert.EqualValues(t, 1, count, "no new pending order")
			if tc.minimum != "" {
				assert.Contains(t, checkout(101).Body.String(), `"message":"success"`)
			}
			for range 2 {
				w := httptest.NewRecorder()
				router.ServeHTTP(w, walletWebhookRequest(t, keys, model.PaymentProviderEpay, issued.TradeNo, "100.00", true))
				assert.Equal(t, "success", w.Body.String())
			}
			require.NoError(t, model.DB.First(&issued, issued.Id).Error)
			assert.Equal(t, common.TopUpStatusSuccess, issued.Status)
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Where("top_up_id = ?", issued.Id).Count(&count).Error)
			assert.EqualValues(t, 1, count)
		})
	}
}

func TestWalletEpayCheckoutUsesOneConfigurationSnapshot(t *testing.T) {
	router, _ := walletCheckoutFixture(t)
	oldOptions := common.OptionMap
	common.OptionMap = make(map[string]string)
	t.Cleanup(func() { common.OptionMap = oldOptions })
	require.NoError(t, model.UpdateOptionsBulk(map[string]string{
		"QuotaPerUnit": "10", "Price": "1", "EpayId": "merchant_before",
		"EpayKey": "key_before", "TopupGroupRatio": `{"default":1}`,
	}))
	changed := false
	const callbackName = "test:atomic_payment_configuration"
	require.NoError(t, model.DB.Callback().Query().After("gorm:query").Register(callbackName, func(tx *gorm.DB) {
		if tx.Statement.Table != "users" || changed {
			return
		}
		changed = true
		require.NoError(t, model.UpdateOptionsBulk(map[string]string{
			"QuotaPerUnit": "100", "Price": "2", "EpayId": "merchant_after",
			"EpayKey": "key_after", "TopupGroupRatio": `{"default":2}`,
		}))
	}))
	t.Cleanup(func() { assert.NoError(t, model.DB.Callback().Query().Remove(callbackName)) })
	router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestEpay)
	request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":100,"payment_method":"alipay"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.True(t, changed)
	var payload struct {
		Message string
		Data    map[string]string
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload))
	require.Equal(t, "success", payload.Message)
	var order model.TopUp
	require.NoError(t, model.DB.First(&order).Error)
	require.NotNil(t, order.CreditedQuota)
	// The order may use the complete old or complete new snapshot, never
	// credit from the old conversion rate with the new merchant and price.
	if payload.Data["pid"] == "merchant_before" {
		assert.Equal(t, 1000, *order.CreditedQuota)
		assert.Equal(t, "100.00", payload.Data["money"])
	} else {
		assert.Equal(t, "merchant_after", payload.Data["pid"])
		assert.Equal(t, 10000, *order.CreditedQuota)
		assert.Equal(t, "400.00", payload.Data["money"])
	}
}

func TestWalletRemoteCheckoutKeepsProductAndCredentialsSnapshot(t *testing.T) {
	for _, provider := range []string{model.PaymentProviderStripe, model.PaymentProviderCreem, model.PaymentProviderWaffo, model.PaymentProviderWaffoPancake} {
		t.Run(provider, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			oldOptions, oldTransport, oldClient := common.OptionMap, http.DefaultTransport, http.DefaultClient
			oldBackend := stripe.GetBackend(stripe.APIBackend)
			common.OptionMap = make(map[string]string)
			t.Cleanup(func() {
				common.OptionMap, http.DefaultTransport, http.DefaultClient = oldOptions, oldTransport, oldClient
				stripe.SetBackend(stripe.APIBackend, oldBackend)
			})
			before := map[string]string{
				"QuotaPerUnit": "10", "TopupGroupRatio": `{"default":1}`,
				"StripeApiSecret": "sk_test_before", "StripePriceId": "price_before",
				"CreemApiKey": "creem_before", "CreemTestMode": "false",
				"CreemProducts":          `[{"productId":"fixture","price":100,"currency":"USD","quota":1000}]`,
				"WaffoPancakeMerchantID": "MER_aaaaaaaaaaaaaaaaaaaaaa", "WaffoPancakeProductID": "PROD_bbbbbbbbbbbbbbbbbbbbbb",
			}
			after := map[string]string{
				"QuotaPerUnit": "100", "TopupGroupRatio": `{"default":2}`,
				"StripeApiSecret": "sk_test_after", "StripePriceId": "price_after",
				"CreemApiKey": "creem_after", "CreemTestMode": "true",
				"CreemProducts":          `[{"productId":"fixture","price":200,"currency":"USD","quota":2000}]`,
				"WaffoPancakeMerchantID": "MER_cccccccccccccccccccccc", "WaffoPancakeProductID": "PROD_dddddddddddddddddddddd",
			}
			if provider == model.PaymentProviderWaffo {
				stringsToRestore := []*string{&setting.WaffoMerchantId, &setting.WaffoCurrency, &setting.WaffoNotifyUrl, &setting.WaffoReturnUrl,
					&setting.WaffoSandboxApiKey, &setting.WaffoSandboxPrivateKey, &setting.WaffoSandboxPublicCert}
				for _, pointer := range stringsToRestore {
					value := *pointer
					t.Cleanup(func() { *pointer = value })
				}
				oldPrice, oldMinimum := setting.WaffoUnitPrice, setting.WaffoMinTopUp
				t.Cleanup(func() { setting.WaffoUnitPrice, setting.WaffoMinTopUp = oldPrice, oldMinimum })
				rotatedKeys, err := waffoutils.GenerateKeyPair()
				require.NoError(t, err)
				maps.Copy(before, map[string]string{
					"WaffoMerchantId": "merchant_before", "WaffoApiKey": "waffo_before", "WaffoSandbox": "false",
					"WaffoUnitPrice": "1", "WaffoMinTopUp": "1", "WaffoCurrency": "USD",
					"WaffoPayMethods": `[{"payMethodType":"CARD","payMethodName":"Card"}]`,
					"WaffoNotifyUrl":  "https://before.example.invalid/notify", "WaffoReturnUrl": "https://before.example.invalid/return",
				})
				maps.Copy(after, map[string]string{
					"WaffoMerchantId": "merchant_after", "WaffoSandbox": "true", "WaffoSandboxApiKey": "waffo_after",
					"WaffoSandboxPrivateKey": rotatedKeys.PrivateKey, "WaffoSandboxPublicCert": rotatedKeys.PublicKey,
					"WaffoUnitPrice": "2", "WaffoCurrency": "JPY",
					"WaffoPayMethods": `[{"payMethodType":"BANK_TRANSFER","payMethodName":"Bank"}]`,
					"WaffoNotifyUrl":  "https://after.example.invalid/notify", "WaffoReturnUrl": "https://after.example.invalid/return",
				})
			}
			require.NoError(t, model.UpdateOptionsBulk(before))
			changed := false
			const callbackName = "test:remote_checkout_config"
			require.NoError(t, model.DB.Callback().Query().After("gorm:query").Register(callbackName, func(tx *gorm.DB) {
				if tx.Statement.Table == "users" && !changed {
					changed = true
					require.NoError(t, model.UpdateOptionsBulk(after))
				}
			}))
			t.Cleanup(func() { assert.NoError(t, model.DB.Callback().Query().Remove(callbackName)) })
			var calls atomic.Int32
			transport := walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
				calls.Add(1)
				response := `{"id":"fixture","url":"https://checkout.example.invalid/snapshot","checkout_url":"https://checkout.example.invalid/snapshot"}`
				switch provider {
				case model.PaymentProviderStripe:
					assert.NoError(t, request.ParseForm())
					assert.Equal(t, "Bearer sk_test_before", request.Header.Get("Authorization"))
					assert.Equal(t, "price_before", request.Form.Get("line_items[0][price]"))
					assert.Equal(t, "100", request.Form.Get("line_items[0][quantity]"))
				case model.PaymentProviderCreem:
					assert.Equal(t, "creem_before", request.Header.Get("x-api-key"))
					assert.Equal(t, "api.creem.io", request.URL.Host)
					var checkout CreemCheckoutRequest
					assert.NoError(t, common.DecodeJson(request.Body, &checkout))
					assert.Equal(t, "fixture", checkout.ProductId)
					assert.Equal(t, "1000", checkout.Metadata["quota"])
				case model.PaymentProviderWaffoPancake:
					assert.Equal(t, "MER_aaaaaaaaaaaaaaaaaaaaaa", request.Header.Get("X-Merchant-Id"))
					if request.URL.Path == "/v1/actions/checkout/create-session" {
						var checkout map[string]any
						assert.NoError(t, common.DecodeJson(request.Body, &checkout))
						assert.Equal(t, "PROD_bbbbbbbbbbbbbbbbbbbbbb", checkout["productId"])
						response = `{"data":{"sessionId":"ses_snapshot","checkoutUrl":"https://checkout.example.invalid/snapshot","expiresAt":"2099-01-01T00:00:00Z"}}`
					} else {
						response = `{"data":{"token":"snapshot_fixture","expiresAt":"2099-01-01T00:00:00Z"}}`
					}
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response)), Request: request}, nil
			})
			http.DefaultTransport = transport
			http.DefaultClient = &http.Client{Transport: transport}
			stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{HTTPClient: http.DefaultClient, MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false)}))
			if provider == model.PaymentProviderWaffo {
				service.WaffoHTTPTransport = walletWaffoSDKTransport(func(ctx context.Context, request *waffonet.HttpRequest) (*waffonet.HttpResponse, error) {
					calls.Add(1)
					assert.Equal(t, "https://api.waffo.com/api/v1/order/create", request.URL)
					assert.Equal(t, "waffo_before", request.Headers["X-API-KEY"])
					assert.True(t, waffoutils.Verify(string(request.Body), request.Headers[core.HeaderSignature], keys.PublicKey))
					var checkout order.CreateOrderParams
					if err := common.Unmarshal(request.Body, &checkout); err != nil {
						return nil, err
					}
					require.NotNil(t, checkout.MerchantInfo)
					require.NotNil(t, checkout.PaymentInfo)
					assert.Equal(t, "merchant_before", checkout.MerchantInfo.MerchantID)
					assert.Equal(t, "100.00", checkout.OrderAmount)
					assert.Equal(t, "USD", checkout.OrderCurrency)
					assert.Equal(t, "CARD", checkout.PaymentInfo.PayMethodType)
					assert.Equal(t, "Card", checkout.PaymentInfo.PayMethodName)
					assert.Equal(t, "https://before.example.invalid/notify", checkout.NotifyURL)
					assert.Equal(t, "https://before.example.invalid/return", checkout.SuccessRedirectURL)
					response, err := common.Marshal(map[string]any{"code": "0", "data": map[string]string{
						"merchantOrderId": checkout.MerchantOrderID, "paymentRequestId": checkout.PaymentRequestID,
						"orderAction": "https://checkout.example.invalid/snapshot",
					}})
					if err != nil {
						return nil, err
					}
					signature, err := waffoutils.Sign(string(response), keys.PrivateKey)
					if err != nil {
						return nil, err
					}
					return &waffonet.HttpResponse{StatusCode: http.StatusOK, Body: response, Headers: map[string]string{core.HeaderSignature: signature}}, nil
				})
			}
			handler, body := RequestStripePay, `{"amount":100,"payment_method":"stripe"}`
			switch provider {
			case model.PaymentProviderCreem:
				handler, body = RequestCreemPay, `{"product_id":"fixture","payment_method":"creem"}`
			case model.PaymentProviderWaffo:
				handler, body = RequestWaffoPay, `{"amount":100,"pay_method_index":0}`
			case model.PaymentProviderWaffoPancake:
				handler, body = RequestWaffoPancakePay, `{"amount":100}`
			}
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, handler)
			request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.True(t, changed)
			require.Contains(t, response.Body.String(), `"message":"success"`)
			require.Positive(t, calls.Load())
			var order model.TopUp
			require.NoError(t, model.DB.First(&order).Error)
			require.NotNil(t, order.CreditedQuota)
			assert.Equal(t, 1000, *order.CreditedQuota)
			if provider == model.PaymentProviderWaffo {
				require.NotNil(t, order.WaffoMerchantID)
				assert.Equal(t, "merchant_before", *order.WaffoMerchantID)
			}
		})
	}
}

// These vectors construct signed preimages without provider/SDK signing code.
// They validate local interoperability; disposable keys do not attest a real merchant.
func TestWalletCallbacksAcceptIndependentSignatures(t *testing.T) {
	for _, mode := range []string{"epay", "epay_rsa", "stripe", "creem", "waffo", "waffo_pancake"} {
		t.Run(mode, func(t *testing.T) {
			router, keys := walletWebhookFixture(t)
			provider := mode
			if mode == "epay_rsa" {
				provider = "epay"
			}
			order := walletWebhookOrder(t, provider, "independent-signature-"+mode)
			request := walletWebhookRequest(t, keys, provider, order.TradeNo, "100.00", true)
			if provider == "stripe" || provider == "creem" {
				request = walletWebhookRequest(t, keys, provider, order.TradeNo, "9000", true)
			}
			body, err := io.ReadAll(request.Body)
			require.NoError(t, err)
			var content string
			if provider == "epay" {
				params, err := url.ParseQuery(string(body))
				require.NoError(t, err)
				params.Set("name", "independent + 百分比 = 50%")
				if mode == "epay_rsa" {
					operation_setting.GetPaymentSetting().EpaySignType = operation_setting.EpaySignTypeRSA
					operation_setting.GetPaymentSetting().EpayMerchantPrivateKey = keys.PrivateKey
					operation_setting.GetPaymentSetting().EpayPlatformPublicKey = keys.PublicKey
					params.Set("sign_type", "RSA")
					params.Set("timestamp", strconv.FormatInt(time.Now().Unix(), 10))
				}
				names := make([]string, 0, len(params))
				for name := range params {
					if name != "sign" && name != "sign_type" && params.Get(name) != "" {
						names = append(names, name)
					}
				}
				slices.Sort(names)
				parts := make([]string, 0, len(names))
				for _, name := range names {
					parts = append(parts, name+"="+params.Get(name))
				}
				content = strings.Join(parts, "&")
				if mode == "epay" {
					digest := md5.Sum([]byte(content + operation_setting.EpayKey))
					params.Set("sign", hex.EncodeToString(digest[:]))
				} else {
					keyDER, err := base64.StdEncoding.DecodeString(keys.PrivateKey)
					require.NoError(t, err)
					privateKey, err := x509.ParsePKCS8PrivateKey(keyDER)
					require.NoError(t, err)
					digest := sha256.Sum256([]byte(content))
					signature, err := rsa.SignPKCS1v15(rand.Reader, privateKey.(*rsa.PrivateKey), crypto.SHA256, digest[:])
					require.NoError(t, err)
					params.Set("sign", base64.StdEncoding.EncodeToString(signature))
				}
				body = []byte(params.Encode())
			} else if provider == "stripe" || provider == "creem" {
				content = string(body)
				secret := setting.CreemWebhookSecret
				timestamp := strconv.FormatInt(time.Now().Unix(), 10)
				if provider == "stripe" {
					content = timestamp + "." + content
					secret = setting.StripeWebhookSecret
				}
				mac := hmac.New(sha256.New, []byte(secret))
				_, err = mac.Write([]byte(content))
				require.NoError(t, err)
				signature := hex.EncodeToString(mac.Sum(nil))
				if provider == "stripe" {
					request.Header.Set("Stripe-Signature", "t="+timestamp+",v1="+signature)
				} else {
					request.Header.Set(CreemSignatureHeader, signature)
				}
			} else {
				content = string(body)
				timestamp := strconv.FormatInt(time.Now().UnixMilli(), 10)
				if provider == "waffo_pancake" {
					content = timestamp + "." + content
				}
				keyDER, err := base64.StdEncoding.DecodeString(keys.PrivateKey)
				require.NoError(t, err)
				privateKey, err := x509.ParsePKCS8PrivateKey(keyDER)
				require.NoError(t, err)
				digest := sha256.Sum256([]byte(content))
				signature, err := rsa.SignPKCS1v15(rand.Reader, privateKey.(*rsa.PrivateKey), crypto.SHA256, digest[:])
				require.NoError(t, err)
				if provider == "waffo_pancake" {
					request.Header.Set("X-Waffo-Signature", "t="+timestamp+",v1="+base64.StdEncoding.EncodeToString(signature))
				} else {
					request.Header.Set("X-SIGNATURE", base64.StdEncoding.EncodeToString(signature))
				}
			}
			for range 2 {
				retry := httptest.NewRequest(http.MethodPost, request.URL.Path, bytes.NewReader(body))
				retry.Header = request.Header.Clone()
				response := httptest.NewRecorder()
				router.ServeHTTP(response, retry)
				assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
				if provider == "epay" {
					assert.Equal(t, "success", response.Body.String())
				}
			}
			var invitee, inviter model.User
			require.NoError(t, model.DB.First(&invitee, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, 990, invitee.Quota)
			assert.Equal(t, 107, inviter.AffQuota)
			assert.Equal(t, 111, inviter.AffHistoryQuota)
			var facts int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&facts).Error)
			assert.EqualValues(t, 1, facts)
		})
	}
}

func TestWalletWaffoRejectsChargesRoundedToZero(t *testing.T) {
	router, _ := walletCheckoutFixture(t)
	oldCurrency, oldPrice, oldMinimum := setting.WaffoCurrency, setting.WaffoUnitPrice, setting.WaffoMinTopUp
	t.Cleanup(func() {
		setting.WaffoCurrency, setting.WaffoUnitPrice, setting.WaffoMinTopUp = oldCurrency, oldPrice, oldMinimum
	})
	setting.WaffoCurrency, setting.WaffoUnitPrice, setting.WaffoMinTopUp = "JPY", 0.1, 1
	var requests atomic.Int32
	service.WaffoHTTPTransport = walletWaffoSDKTransport(func(context.Context, *waffonet.HttpRequest) (*waffonet.HttpResponse, error) {
		requests.Add(1)
		return nil, errors.New("unexpected zero-currency checkout")
	})
	router.POST("/quote", func(c *gin.Context) { c.Set("id", 902) }, RequestWaffoAmount)
	router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestWaffoPay)
	for _, path := range []string{"/quote", "/checkout"} {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"amount":1}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		assert.Contains(t, response.Body.String(), "Payment amount is too low", path)
	}
	assert.Zero(t, requests.Load())
	var orders int64
	require.NoError(t, model.DB.Model(&model.TopUp{}).Count(&orders).Error)
	assert.Zero(t, orders)
}

func TestEpayRSANotificationClockBoundary(t *testing.T) {
	setupEpayCallbackTest(t)
	merchantPrivate, _ := newEpayRSAKeyPairForTest(t)
	platformPrivate, platformPublic := newEpayRSAKeyPairForTest(t)
	payment := operation_setting.GetPaymentSetting()
	payment.EpaySignType = operation_setting.EpaySignTypeRSA
	payment.EpayMerchantPrivateKey, payment.EpayPlatformPublicKey = merchantPrivate, platformPublic
	keyDER, err := base64.StdEncoding.DecodeString(platformPrivate)
	require.NoError(t, err)
	privateKey, err := x509.ParsePKCS8PrivateKey(keyDER)
	require.NoError(t, err)
	router := gin.New()
	router.POST("/epay", EpayNotify)
	// Freeze the application and locked SDK clocks together. Pending callbacks
	// exercise the real proof gate without needing a database or settlement.
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			offset   int64
			accepted bool
		}{
			{"current", 0, true},
			{"past boundary", -300, true},
			{"past boundary exceeded", -301, false},
			{"future boundary", 300, true},
			{"future boundary exceeded", 301, false},
		} {
			params := url.Values{
				"money": {"1.00"}, "name": {"clock fixture"}, "out_trade_no": {"clock-order"},
				"pid": {"epay_id"}, "timestamp": {strconv.FormatInt(time.Now().Unix()+tc.offset, 10)},
				"trade_status": {"WAIT_BUYER_PAY"}, "type": {"alipay"},
			}
			parts := make([]string, 0, len(params))
			for _, key := range []string{"money", "name", "out_trade_no", "pid", "timestamp", "trade_status", "type"} {
				parts = append(parts, key+"="+params.Get(key))
			}
			digest := sha256.Sum256([]byte(strings.Join(parts, "&")))
			signature, err := rsa.SignPKCS1v15(rand.Reader, privateKey.(*rsa.PrivateKey), crypto.SHA256, digest[:])
			require.NoError(t, err)
			params.Set("sign", base64.StdEncoding.EncodeToString(signature))
			params.Set("sign_type", "RSA")
			request := httptest.NewRequest(http.MethodPost, "/epay", strings.NewReader(params.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			want := "fail"
			if tc.accepted {
				want = "success"
			}
			assert.Equal(t, want, response.Body.String(), tc.name)
		}
	})
}

func TestWalletEpayFormParametersBindVerifiedOrder(t *testing.T) {
	for _, mode := range []string{"MD5", "RSA"} {
		for _, tc := range []struct {
			name     string
			method   string
			accepted bool
		}{
			{"GET signed first values", http.MethodGet, true},
			{"POST signed first values", http.MethodPost, true},
			{"GET unsigned first values", http.MethodGet, false},
			{"POST unsigned first values", http.MethodPost, false},
			{"POST query cannot override signed body", http.MethodPost, true},
			{"encoded separator is ambiguous", http.MethodPost, false},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				router, keys := walletWebhookFixture(t)
				router.GET("/epay", EpayNotify)
				order := walletWebhookOrder(t, model.PaymentProviderEpay, "verified-epay-order")
				other := walletWebhookOrder(t, model.PaymentProviderEpay, "unsigned-epay-order")
				params := url.Values{
					"money": {"100.00"}, "name": {"encoded + 商品 = 50%"}, "out_trade_no": {order.TradeNo},
					"pid": {"epay_fixture"}, "trade_status": {"TRADE_SUCCESS"}, "type": {"alipay"},
					"empty": {""}, "whitespace": {" \t "},
				}
				if tc.name == "encoded separator is ambiguous" {
					params.Set("name", "item&money=0")
				}
				if mode == "RSA" {
					payment := operation_setting.GetPaymentSetting()
					payment.EpaySignType = operation_setting.EpaySignTypeRSA
					payment.EpayMerchantPrivateKey, payment.EpayPlatformPublicKey = keys.PrivateKey, keys.PublicKey
					params.Set("timestamp", strconv.FormatInt(time.Now().Unix(), 10))
				}
				names := make([]string, 0, len(params))
				for key := range params {
					value := params.Get(key)
					if value != "" && (mode != "RSA" || strings.Trim(value, " \t\n\r\x00\x0b") != "") {
						names = append(names, key)
					}
				}
				slices.Sort(names)
				parts := make([]string, 0, len(names))
				for _, name := range names {
					parts = append(parts, name+"="+params.Get(name))
				}
				content := strings.Join(parts, "&")
				if mode == "MD5" {
					digest := md5.Sum([]byte(content + operation_setting.EpayKey))
					params.Set("sign", hex.EncodeToString(digest[:]))
				} else {
					keyDER, err := base64.StdEncoding.DecodeString(keys.PrivateKey)
					require.NoError(t, err)
					privateKey, err := x509.ParsePKCS8PrivateKey(keyDER)
					require.NoError(t, err)
					digest := sha256.Sum256([]byte(content))
					signature, err := rsa.SignPKCS1v15(rand.Reader, privateKey.(*rsa.PrivateKey), crypto.SHA256, digest[:])
					require.NoError(t, err)
					params.Set("sign", base64.StdEncoding.EncodeToString(signature))
				}
				params.Set("sign_type", mode)
				if strings.HasSuffix(tc.name, "first values") {
					params.Add("out_trade_no", other.TradeNo)
					params.Add("money", "0")
					if !tc.accepted {
						slices.Reverse(params["out_trade_no"])
						slices.Reverse(params["money"])
					}
				}
				path := "/epay"
				var body io.Reader
				if tc.method == http.MethodGet {
					path += "?" + params.Encode()
				} else {
					body = strings.NewReader(params.Encode())
					if tc.name == "POST query cannot override signed body" {
						path += "?out_trade_no=" + other.TradeNo + "&money=0&pid=other"
					}
				}
				request := httptest.NewRequest(tc.method, path, body)
				request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				wantBody, wantQuota := "fail", -10
				if tc.accepted {
					wantBody, wantQuota = "success", 990
				}
				assert.Equal(t, wantBody, response.Body.String())
				var buyer model.User
				require.NoError(t, model.DB.First(&buyer, 902).Error)
				assert.Equal(t, wantQuota, buyer.Quota)
				require.NoError(t, model.DB.First(other, other.Id).Error)
				assert.Equal(t, common.TopUpStatusPending, other.Status)
				var rebates int64
				require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Count(&rebates).Error)
				if tc.accepted {
					assert.EqualValues(t, 1, rebates)
				} else {
					assert.Zero(t, rebates)
				}
			})
		}
	}
}

func TestWalletServerAddressAliasesPreservePaymentURLs(t *testing.T) {
	router, keys := walletCheckoutFixture(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.AuditLog{}, &model.PasskeyCredential{}))
	oldOptions, oldServer, oldCallback := common.OptionMap, system_setting.ServerAddress, operation_setting.CustomCallbackAddress
	oldPasskey := *system_setting.GetPasskeySettings()
	common.OptionMap = map[string]string{}
	*system_setting.GetPasskeySettings() = system_setting.PasskeySettings{}
	operation_setting.CustomCallbackAddress = ""
	t.Cleanup(func() {
		common.OptionMap, system_setting.ServerAddress, operation_setting.CustomCallbackAddress = oldOptions, oldServer, oldCallback
		*system_setting.GetPasskeySettings() = oldPasskey
	})
	const before, after = "https://before.example.invalid", "https://after.example.invalid"
	system_setting.ServerAddress = before
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 901).Updates(map[string]any{"role": common.RoleRootUser, "auth_version": 1, "group": "default"}).Error)
	_, credential := createAccessTokenTestSession(t, 901, "wallet-address-settings")
	router.PUT("/api/option/", middleware.RootAuth(), UpdateOption)
	pending := walletWebhookOrder(t, model.PaymentProviderEpay, "before-address-alias-save")
	for _, method := range []string{"single", "bulk"} {
		for _, alias := range []string{"serveraddress", "ServerAddress "} {
			t.Run(method+"/"+alias, func(t *testing.T) {
				require.NoError(t, model.DB.Where(map[string]any{"key": []string{"ServerAddress", alias}}).Delete(&model.Option{}).Error)
				require.NoError(t, model.UpdateOption("ServerAddress", before))
				require.NoError(t, model.UpdateOption("Price", "1"))
				var matched model.Option
				lookup := model.DB.Where(&model.Option{Key: alias}).First(&matched).Error
				require.True(t, lookup == nil || errors.Is(lookup, gorm.ErrRecordNotFound))
				equivalent := lookup == nil
				if method == "single" {
					body, err := common.Marshal(map[string]string{"key": alias, "value": after})
					require.NoError(t, err)
					response := accessTokenRequest(router, http.MethodPut, "/api/option/", credential, "", string(body))
					require.Equal(t, http.StatusOK, response.Code)
					assert.Contains(t, response.Body.String(), fmt.Sprintf(`"success":%t`, !equivalent))
				} else {
					err := model.UpdateOptionsBulk(map[string]string{alias: after, "Price": "2"})
					if equivalent {
						require.Error(t, err)
					} else {
						require.NoError(t, err)
					}
				}
				var stored model.Option
				require.NoError(t, model.DB.Where(&model.Option{Key: "ServerAddress"}).First(&stored).Error)
				assert.Equal(t, before, stored.Value)
				assert.Equal(t, before+"/wallet", paymentReturnPath("/wallet"))
				require.NoError(t, model.LoadOptionsFromDatabase())
				assert.Equal(t, before+"/wallet", paymentReturnPath("/wallet"))
				assert.Equal(t, before, service.GetCallbackAddress())
				expectedPrice := 1.0
				if method == "bulk" && !equivalent {
					expectedPrice = 2
				}
				assert.Equal(t, expectedPrice, operation_setting.Price, "alias rejection rolls back the entire payment batch")
			})
		}
	}
	// The address guard preserves the old order identity and normal trusted
	// notifications; neither an attempted save nor a reload creates a new order.
	for range 2 {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, walletWebhookRequest(t, keys, model.PaymentProviderEpay, pending.TradeNo, "100.00", true))
		require.Equal(t, "success", response.Body.String())
	}
	var buyer, inviter model.User
	require.NoError(t, model.DB.First(&buyer, 902).Error)
	require.NoError(t, model.DB.First(&inviter, 901).Error)
	require.NoError(t, model.DB.First(pending, pending.Id).Error)
	assert.Equal(t, 990, buyer.Quota)
	assert.Equal(t, 107, inviter.AffQuota)
	assert.Equal(t, common.TopUpStatusSuccess, pending.Status)
	var rebates int64
	require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Where("top_up_id = ?", pending.Id).Count(&rebates).Error)
	assert.EqualValues(t, 1, rebates)
}

func TestWalletAddressBatchCanonicalizesHistoricalPaymentKeys(t *testing.T) {
	for _, key := range []string{"ServerAddress", "Price"} {
		t.Run(key, func(t *testing.T) {
			router, _ := walletCheckoutFixture(t)
			require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.AuditLog{}, &model.PasskeyCredential{}))
			oldOptions, oldServer := common.OptionMap, system_setting.ServerAddress
			oldPasskey := *system_setting.GetPasskeySettings()
			common.OptionMap = map[string]string{}
			*system_setting.GetPasskeySettings() = system_setting.PasskeySettings{}
			t.Cleanup(func() {
				common.OptionMap, system_setting.ServerAddress = oldOptions, oldServer
				*system_setting.GetPasskeySettings() = oldPasskey
			})
			const before, after = "https://before.example.invalid", "https://after.example.invalid"
			system_setting.ServerAddress = before
			initial, replacement := before, after
			if key == "Price" {
				initial, replacement = "1", "2"
			}
			require.NoError(t, model.DB.Create(&model.Option{Key: strings.ToLower(key), Value: initial}).Error)
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 901).Updates(map[string]any{"role": common.RoleRootUser, "auth_version": 1, "group": "default"}).Error)
			_, credential := createAccessTokenTestSession(t, 901, "wallet-historical-address-settings")
			router.PUT("/api/option/", middleware.RootAuth(), UpdateOption)
			beforeRows, err := model.AllOption()
			require.NoError(t, err)
			failure := errors.New("isolated payment address batch failure")
			require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("fixture:address_failure", func(tx *gorm.DB) {
				if option, ok := tx.Statement.Dest.(*model.Option); ok && option.Key == "passkey.origins" {
					tx.AddError(failure)
				}
			}))
			assert.ErrorIs(t, model.UpdateOptionsBulk(map[string]string{"ServerAddress": after, key: replacement}), failure)
			require.NoError(t, model.DB.Callback().Update().Remove("fixture:address_failure"))
			afterRows, err := model.AllOption()
			require.NoError(t, err)
			assert.ElementsMatch(t, beforeRows, afterRows, "failed mixed save rolls back historical key normalization too")
			assert.Equal(t, before, system_setting.ServerAddress)
			assert.Equal(t, 1.0, operation_setting.Price)
			if key == "ServerAddress" {
				response := accessTokenRequest(router, http.MethodPut, "/api/option/", credential, "", `{"key":"ServerAddress","value":"https://after.example.invalid"}`)
				require.Contains(t, response.Body.String(), `"success":true`)
			} else {
				require.NoError(t, model.UpdateOptionsBulk(map[string]string{"ServerAddress": after, key: replacement}))
			}
			var stored model.Option
			require.NoError(t, model.DB.Where(&model.Option{Key: key}).First(&stored).Error)
			assert.Equal(t, key, stored.Key)
			assert.Equal(t, replacement, stored.Value)
			system_setting.ServerAddress, operation_setting.Price = "https://cold.example.invalid", 1
			require.NoError(t, model.LoadOptionsFromDatabase())
			assert.Equal(t, after+"/wallet", paymentReturnPath("/wallet"))
			if key == "Price" {
				assert.Equal(t, 2.0, operation_setting.Price)
			}
			assert.Contains(t, system_setting.PasskeySettingsSnapshot().RelyingPartyIDs(), "before.example.invalid", "canonical address saves retain the previous implicit domain")
		})
	}
}

func TestWalletPancakeCatalogRequiresSuccessfulHTTPResponse(t *testing.T) {
	keys, err := waffoutils.GenerateKeyPair()
	require.NoError(t, err)
	requestBody, err := common.Marshal(map[string]string{
		"merchant_id": "MER_AbCdEfGhIjKlMnOpQrStUv", "private_key": keys.PrivateKey,
	})
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		status int
		body   string
		valid  bool
	}{
		{"catalog", http.StatusOK, `{"data":{"stores":[{"id":"store_fixture","name":"Fixture","onetimeProducts":[{"id":"product_fixture","status":"active"}]}]}}`, true},
		{"empty_catalog", http.StatusOK, `{"data":{"stores":[]}}`, true},
		{"missing_data", http.StatusOK, `{}`, false},
		{"null_data", http.StatusOK, `{"data":null}`, false},
		{"missing_stores", http.StatusOK, `{"data":{}}`, false},
		{"null_stores", http.StatusOK, `{"data":{"stores":null}}`, false},
		{"malformed_stores", http.StatusOK, `{"data":{"stores":{}}}`, false},
		{"unauthorized_with_catalog", http.StatusUnauthorized, `{"data":{"stores":[{"id":"untrusted_store"}]}}`, false},
		{"server_error_with_catalog", http.StatusInternalServerError, `{"data":{"stores":[{"id":"untrusted_store"}]}}`, false},
		{"redirect_with_catalog", http.StatusTemporaryRedirect, `{"data":{"stores":[{"id":"untrusted_store"}]}}`, false},
		{"graphql_error_with_catalog", http.StatusOK, `{"data":{"stores":[{"id":"untrusted_store"}]},"errors":[{"message":"not authorized"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalClient := http.DefaultClient
			t.Cleanup(func() { http.DefaultClient = originalClient })
			requests := 0
			http.DefaultClient = &http.Client{Transport: walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
				requests++
				assert.Equal(t, "https://api.waffo.ai/v1/graphql", request.URL.String())
				assert.Equal(t, http.MethodPost, request.Method)
				raw, err := io.ReadAll(request.Body)
				if !assert.NoError(t, err) {
					return nil, err
				}
				hash := sha256.Sum256(raw)
				canonical := "POST\n/v1/graphql\n" + request.Header.Get("X-Timestamp") + "\n" + base64.StdEncoding.EncodeToString(hash[:])
				assert.True(t, waffoutils.Verify(canonical, request.Header.Get("X-Signature"), keys.PublicKey))
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body)), Header: make(http.Header)}, nil
			})}
			router := gin.New()
			router.POST("/catalog", ListWaffoPancakeCatalog)
			request := httptest.NewRequest(http.MethodPost, "/catalog", bytes.NewReader(requestBody))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			assert.Equal(t, http.StatusOK, response.Code)
			assert.Equal(t, 1, requests)
			var result struct {
				Success    *bool           `json:"success"`
				Message    string          `json:"message"`
				MessageKey string          `json:"message_key"`
				Data       json.RawMessage `json:"data"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
			if tc.valid {
				assert.Equal(t, "success", result.Message)
				assert.Contains(t, string(result.Data), `"stores"`)
			} else {
				require.NotNil(t, result.Success)
				assert.False(t, *result.Success)
				assert.Equal(t, "Failed to fetch the catalog", result.MessageKey)
				assert.NotContains(t, response.Body.String(), "untrusted_store")
			}
			assert.NotContains(t, response.Body.String(), keys.PrivateKey)
		})
	}
}

func TestWalletPancakeConfigurationActionsPreserveHTTPFailure(t *testing.T) {
	keys, err := waffoutils.GenerateKeyPair()
	require.NoError(t, err)
	const merchantID = "MER_AbCdEfGhIjKlMnOpQrStUv"
	const storeID = "STO_AbCdEfGhIjKlMnOpQrStUv"
	const productID = "PROD_AbCdEfGhIjKlMnOpQrStUv"
	for _, entry := range []string{"store", "wallet_product", "plan_product", "pair"} {
		for _, failAt := range []string{"", "first", "publish"} {
			if entry == "store" && failAt == "publish" {
				continue
			}
			t.Run(entry+"/"+failAt, func(t *testing.T) {
				originalClient := http.DefaultClient
				t.Cleanup(func() { http.DefaultClient = originalClient })
				requests := 0
				http.DefaultClient = &http.Client{Transport: walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
					requests++
					assert.Equal(t, "api.waffo.ai", request.URL.Host)
					assert.Equal(t, merchantID, request.Header.Get("X-Merchant-Id"))
					body := `{"data":{"product":{"id":"` + productID + `"}}}`
					if request.URL.Path == "/v1/actions/store/create-store" {
						body = `{"data":{"store":{"id":"` + storeID + `"}}}`
					}
					status := http.StatusOK
					if failAt == "first" && requests == 1 || failAt == "publish" && strings.HasSuffix(request.URL.Path, "/publish-product") {
						status = http.StatusBadGateway
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				})}
				var id string
				var callErr error
				var pair *service.WaffoPancakePairResult
				switch entry {
				case "store":
					id, callErr = service.CreateWaffoPancakePrimaryStore(t.Context(), merchantID, keys.PrivateKey)
				case "wallet_product":
					id, callErr = service.CreateWaffoPancakePrimaryProduct(t.Context(), merchantID, keys.PrivateKey, storeID, "")
				case "plan_product":
					// This shared-client regression covers only request/result handling.
					id, callErr = service.CreateWaffoPancakeProductForPlan(t.Context(), merchantID, keys.PrivateKey, storeID, "Fixture", "1.00", "")
				case "pair":
					pair, callErr = service.CreateWaffoPancakePrimaryPair(t.Context(), merchantID, keys.PrivateKey, "")
					if pair != nil {
						id = pair.ProductID
					}
				}
				if failAt == "" {
					require.NoError(t, callErr)
					wantID := productID
					if entry == "store" {
						wantID = storeID
					}
					assert.Equal(t, wantID, id)
				} else {
					require.Error(t, callErr)
					assert.Contains(t, callErr.Error(), "HTTP 502")
					assert.Empty(t, id)
					if entry == "pair" && failAt == "publish" {
						require.NotNil(t, pair)
						assert.True(t, pair.OrphanStore)
						assert.Equal(t, storeID, pair.StoreID)
					}
				}
				wantRequests := 2
				if entry == "pair" {
					wantRequests = 3
				}
				if entry == "store" || failAt == "first" {
					wantRequests = 1
				}
				assert.Equal(t, wantRequests, requests, "an HTTP failure must stop subsequent configuration actions")
			})
		}
	}
}

func TestWalletPancakeConcurrentSaveReturnsOwnConfiguration(t *testing.T) {
	router, _ := walletWebhookFixture(t)
	oldOptions, oldReturnURL := common.OptionMap, setting.WaffoPancakeReturnURL
	common.OptionMap = maps.Clone(oldOptions)
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	t.Cleanup(func() {
		common.OptionMap = oldOptions
		setting.WaffoPancakeReturnURL = oldReturnURL
	})
	router.POST("/pancake/save", SaveWaffoPancake)
	requests := make([]*http.Request, 2)
	responses := make([]*httptest.ResponseRecorder, 2)
	for i := range requests {
		body, err := common.Marshal(saveWaffoPancakeRequest{
			MerchantID: " MER_AbCdEfGhIjKlMnOpQrStUv ",
			StoreID:    fmt.Sprintf(" store_%d ", i),
			ProductID:  fmt.Sprintf(" product_%d ", i),
		})
		require.NoError(t, err)
		requests[i] = httptest.NewRequest(http.MethodPost, "/pancake/save", bytes.NewReader(body))
		requests[i].Header.Set("Content-Type", "application/json")
		responses[i] = httptest.NewRecorder()
	}
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := range requests {
		workers.Go(func() {
			<-start
			router.ServeHTTP(responses[i], requests[i])
		})
	}
	close(start)
	workers.Wait()
	for i, response := range responses {
		assert.Equal(t, http.StatusOK, response.Code)
		var result struct {
			Message string `json:"message"`
			Data    struct {
				StoreID   string `json:"store_id"`
				ProductID string `json:"product_id"`
			} `json:"data"`
		}
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
		assert.Equal(t, "success", result.Message)
		assert.Equal(t, fmt.Sprintf("store_%d", i), result.Data.StoreID)
		assert.Equal(t, fmt.Sprintf("product_%d", i), result.Data.ProductID)
	}
}

func TestWalletPancakePairRequiresCorrelatedConfigurationResults(t *testing.T) {
	keys, err := waffoutils.GenerateKeyPair()
	require.NoError(t, err)
	const merchantID = "MER_AbCdEfGhIjKlMnOpQrStUv"
	const storeID = "STO_AbCdEfGhIjKlMnOpQrStUv"
	const productID = "PROD_AbCdEfGhIjKlMnOpQrStUv"
	for _, tc := range []struct {
		name         string
		responseAt   string
		body         string
		wantSuccess  bool
		wantOrphan   bool
		wantRequests int
	}{
		{name: "valid", wantSuccess: true, wantRequests: 3},
		{name: "missing_store", responseAt: "create-store", body: `{}`, wantRequests: 1},
		{name: "missing_product", responseAt: "create-product", body: `{"data":null}`, wantOrphan: true, wantRequests: 2},
		{name: "missing_publish_data", responseAt: "publish-product", body: `{}`, wantOrphan: true, wantRequests: 3},
		{name: "null_publish_data", responseAt: "publish-product", body: `{"data":null}`, wantOrphan: true, wantRequests: 3},
		{name: "missing_published_product", responseAt: "publish-product", body: `{"data":{}}`, wantOrphan: true, wantRequests: 3},
		{name: "wrong_published_product", responseAt: "publish-product", body: `{"data":{"product":{"id":"PROD_ZyXwVuTsRqPoNmLkJiHgFe"}}}`, wantOrphan: true, wantRequests: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalClient := http.DefaultClient
			t.Cleanup(func() { http.DefaultClient = originalClient })
			requests := 0
			http.DefaultClient = &http.Client{Transport: walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
				requests++
				body := `{"data":{"product":{"id":"` + productID + `"}}}`
				if strings.HasSuffix(request.URL.Path, "/create-store") {
					body = `{"data":{"store":{"id":"` + storeID + `"}}}`
				}
				if tc.responseAt != "" && strings.HasSuffix(request.URL.Path, "/"+tc.responseAt) {
					body = tc.body
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			})}
			router := gin.New()
			router.POST("/pair", CreateWaffoPancakePair)
			payload, marshalErr := common.Marshal(map[string]string{"merchant_id": merchantID, "private_key": keys.PrivateKey})
			require.NoError(t, marshalErr)
			request := httptest.NewRequest(http.MethodPost, "/pair", bytes.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			var result struct {
				Message    string `json:"message"`
				MessageKey string `json:"message_key"`
				Data       struct {
					StoreID     string `json:"store_id"`
					ProductID   string `json:"product_id"`
					OrphanStore bool   `json:"orphan_store"`
				} `json:"data"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
			assert.Equal(t, tc.wantSuccess, result.Message == "success", "only the correlated publication result proves configuration success")
			assert.Equal(t, tc.wantOrphan, result.Data.OrphanStore)
			if tc.name == "missing_store" || tc.responseAt == "publish-product" {
				assert.Equal(t, "Invalid response", result.MessageKey)
			}
			if tc.wantSuccess || tc.wantOrphan {
				assert.Equal(t, storeID, result.Data.StoreID)
			} else {
				assert.Empty(t, result.Data.StoreID)
			}
			if tc.wantSuccess {
				assert.Equal(t, productID, result.Data.ProductID)
			} else {
				assert.Empty(t, result.Data.ProductID)
			}
			assert.Equal(t, tc.wantRequests, requests)
			assert.NotContains(t, response.Body.String(), keys.PrivateKey)
		})
	}
}

func TestWalletCreemCheckoutDoesNotFollowRedirects(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		location string
	}{
		{"cross_origin_302", http.StatusFound, "https://other.example.invalid/forwarded"},
		{"cross_origin_307", http.StatusTemporaryRedirect, "https://other.example.invalid/forwarded"},
		{"scheme_downgrade_307", http.StatusTemporaryRedirect, "http://api.creem.io/forwarded"},
		{"same_origin_308", http.StatusPermanentRedirect, "https://api.creem.io/forwarded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			setting.CreemProducts = `[{"productId":"fixture","name":"Wallet fixture","price":100,"currency":"USD","quota":1000}]`
			router.POST("/creem-pay", func(c *gin.Context) { c.Set("id", 902) }, RequestCreemPay)
			observed := make(chan string, 1)
			var received, leakedCredential atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				received.Add(1)
				if request.URL.Path == "/v1/checkouts" {
					var checkout CreemCheckoutRequest
					if !assert.NoError(t, common.DecodeJson(request.Body, &checkout)) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					observed <- checkout.RequestId
					w.Header().Set("Location", tc.location)
					w.WriteHeader(tc.status)
					return
				}
				if request.Header.Get("x-api-key") == "fixture" {
					leakedCredential.Add(1)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"forwarded-checkout","checkout_url":"https://other.example.invalid/payment"}`)
			}))
			defer provider.Close()
			endpoint, err := url.Parse(provider.URL)
			require.NoError(t, err)
			originalTransport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = originalTransport })
			localTransport := &http.Transport{DisableKeepAlives: true}
			defer localTransport.CloseIdleConnections()
			http.DefaultTransport = walletCheckoutTransport(func(request *http.Request) (*http.Response, error) {
				local := request.Clone(request.Context())
				local.URL.Scheme, local.URL.Host = endpoint.Scheme, endpoint.Host
				return localTransport.RoundTrip(local)
			})
			request := httptest.NewRequest(http.MethodPost, "/creem-pay", strings.NewReader(`{"product_id":"fixture","payment_method":"creem"}`))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			var originalOrder string
			select {
			case originalOrder = <-observed:
			default:
				t.Fatal("checkout did not reach the original provider endpoint")
			}
			assert.EqualValues(t, 1, received.Load(), "credential-bearing checkout must not be forwarded after a redirect")
			assert.Zero(t, leakedCredential.Load(), "redirect destination must never receive the merchant API key")
			var result struct {
				Message string `json:"message"`
				TradeNo string `json:"trade_no"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
			assert.Equal(t, "error", result.Message)
			assert.Equal(t, originalOrder, result.TradeNo, "the first endpoint may have accepted the order; preserve its identity")
			assert.NotContains(t, response.Body.String(), "other.example.invalid/payment")
			var order model.TopUp
			require.NoError(t, model.DB.Where("trade_no = ?", originalOrder).First(&order).Error)
			assert.Equal(t, common.TopUpStatusPending, order.Status)
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			assert.Equal(t, -10, buyer.Quota)
			for range 2 {
				callback := httptest.NewRecorder()
				router.ServeHTTP(callback, walletWebhookRequest(t, keys, model.PaymentProviderCreem, originalOrder, "9000", true))
				assert.Equal(t, http.StatusOK, callback.Code)
			}
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, 990, buyer.Quota)
			assert.Equal(t, 107, inviter.AffQuota)
			assert.Equal(t, 111, inviter.AffHistoryQuota)
			var count int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Where("top_up_id = ?", order.Id).Count(&count).Error)
			assert.EqualValues(t, 1, count)
		})
	}
}

func TestWalletWaffoHTTPTransportPreservesCheckoutBoundary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		redirect int
	}{
		{name: "signed_success"},
		{name: "cross_origin_302", redirect: http.StatusFound},
		{name: "cross_origin_307", redirect: http.StatusTemporaryRedirect},
		{name: "cross_origin_308", redirect: http.StatusPermanentRedirect},
		{name: "request_read_timeout"},
		{name: "context_cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			oldPrice, oldMinimum := setting.WaffoUnitPrice, setting.WaffoMinTopUp
			setting.WaffoUnitPrice, setting.WaffoMinTopUp = 1, 1
			t.Cleanup(func() { setting.WaffoUnitPrice, setting.WaffoMinTopUp = oldPrice, oldMinimum })
			var forwarded, leakedCredential atomic.Int32
			destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				forwarded.Add(1)
				if request.Header.Get("X-API-KEY") == "fixture" {
					leakedCredential.Add(1)
				}
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer destination.Close()
			observed := make(chan string, 1)
			arrived, release := make(chan struct{}), make(chan struct{})
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				body, err := io.ReadAll(request.Body)
				if !assert.NoError(t, err) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, "fixture", request.Header.Get("X-API-KEY"))
				assert.True(t, waffoutils.Verify(string(body), request.Header.Get("X-SIGNATURE"), keys.PublicKey))
				var checkout order.CreateOrderParams
				if !assert.NoError(t, common.Unmarshal(body, &checkout)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				observed <- checkout.PaymentRequestID
				close(arrived)
				if tc.redirect != 0 {
					w.Header().Set("Location", destination.URL+"/forwarded")
					w.WriteHeader(tc.redirect)
					return
				}
				if tc.name == "request_read_timeout" || tc.name == "context_cancelled" {
					<-release
					return
				}
				response, err := common.Marshal(map[string]any{"code": "0", "data": order.CreateOrderData{
					PaymentRequestID: checkout.PaymentRequestID, MerchantOrderID: checkout.MerchantOrderID,
					OrderAction: `{"actionType":"REDIRECT","webUrl":"https://checkout.example.invalid/waffo"}`,
				}})
				if !assert.NoError(t, err) {
					return
				}
				signature, err := waffoutils.Sign(string(response), keys.PrivateKey)
				if !assert.NoError(t, err) {
					return
				}
				w.Header().Set("X-SIGNATURE", signature)
				_, _ = w.Write(response)
			}))
			defer provider.Close()
			inquiryTransport := service.WaffoHTTPTransport
			httpTransport := service.NewWaffoHTTPTransport(1000, 1000)
			service.WaffoHTTPTransport = walletWaffoSDKTransport(func(ctx context.Context, request *waffonet.HttpRequest) (*waffonet.HttpResponse, error) {
				local := *request
				local.URL = provider.URL + "/order/create"
				if tc.name == "request_read_timeout" {
					local.ReadTimeout = 100
				}
				if tc.name == "context_cancelled" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					defer cancel()
					go func() {
						select {
						case <-arrived:
							cancel()
						case <-ctx.Done():
						}
					}()
				}
				response, err := httpTransport.Send(ctx, &local)
				if tc.name == "request_read_timeout" {
					var timeout net.Error
					if assert.ErrorAs(t, err, &timeout) {
						assert.True(t, timeout.Timeout())
					}
				} else if tc.name == "context_cancelled" {
					assert.ErrorIs(t, err, context.Canceled)
				}
				return response, err
			})
			router.POST("/checkout", func(c *gin.Context) { c.Set("id", 902) }, RequestWaffoPay)
			request := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(`{"amount":100}`))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			close(release)
			var originalOrder string
			select {
			case originalOrder = <-observed:
			default:
				t.Fatal("checkout did not reach its original provider endpoint")
			}
			assert.Zero(t, forwarded.Load(), "the merchant-authenticated API must not follow redirects")
			assert.Zero(t, leakedCredential.Load(), "the redirect destination must not receive the API key")
			var result struct {
				Message    string
				TradeNo    string `json:"trade_no"`
				MessageKey string `json:"message_key"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
			if tc.name == "signed_success" {
				assert.Equal(t, "success", result.Message)
				assert.Contains(t, response.Body.String(), "checkout.example.invalid/waffo")
			} else {
				assert.Equal(t, "error", result.Message)
				assert.Equal(t, originalOrder, result.TradeNo)
				assert.Equal(t, "Payment request result is unknown. Check Order History before trying again.", result.MessageKey)
			}
			stored, err := model.GetTopUpByTradeNoWithError(originalOrder)
			require.NoError(t, err)
			assert.Equal(t, common.TopUpStatusPending, stored.Status)
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			assert.Equal(t, -10, buyer.Quota)
			service.WaffoHTTPTransport = inquiryTransport
			for range 2 {
				callback := httptest.NewRecorder()
				router.ServeHTTP(callback, walletWebhookRequest(t, keys, model.PaymentProviderWaffo, originalOrder, "90", true))
				assert.JSONEq(t, `{"message":"success"}`, callback.Body.String())
			}
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, 990, buyer.Quota)
			assert.Equal(t, 107, inviter.AffQuota)
			assert.Equal(t, 111, inviter.AffHistoryQuota)
			var count int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Where("top_up_id = ?", stored.Id).Count(&count).Error)
			assert.EqualValues(t, 1, count)
		})
	}
}

func TestWalletStripeCheckoutDoesNotFollowRedirects(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			router, keys := walletCheckoutFixture(t)
			router.POST("/stripe-pay", func(c *gin.Context) { c.Set("id", 902) }, RequestStripePay)
			var forwarded, leakedCredential atomic.Int32
			destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				forwarded.Add(1)
				if request.Header.Get("Authorization") == "Bearer "+setting.StripeApiSecret {
					leakedCredential.Add(1)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"forwarded_checkout","object":"checkout.session","url":"https://checkout.example.invalid/forwarded"}`)
			}))
			defer destination.Close()
			observed := make(chan string, 1)
			provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if !assert.Equal(t, "/v1/checkout/sessions", request.URL.Path) || !assert.NoError(t, request.ParseForm()) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.True(t, request.Header.Get("Authorization") == "Bearer "+setting.StripeApiSecret)
				observed <- request.Form.Get("metadata[new_api_wallet_order]")
				w.Header().Set("Location", destination.URL+"/forwarded")
				w.WriteHeader(status)
				if status == http.StatusTemporaryRedirect {
					_, _ = fmt.Fprintf(w, `{"id":"cs_forwarded","object":"checkout.session","metadata":{"new_api_wallet_order":%q},"url":"https://checkout.example.invalid/forwarded"}`, request.Form.Get("metadata[new_api_wallet_order]"))
				}
			}))
			defer provider.Close()
			original := stripe.GetBackend(stripe.APIBackend)
			t.Cleanup(func() { stripe.SetBackend(stripe.APIBackend, original) })
			providerClient := provider.Client()
			shared := stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(provider.URL), HTTPClient: providerClient, MaxNetworkRetries: stripe.Int64(0), EnableTelemetry: stripe.Bool(false)})
			stripe.SetBackend(stripe.APIBackend, shared)
			request := httptest.NewRequest(http.MethodPost, "/stripe-pay", strings.NewReader(`{"amount":100,"payment_method":"stripe"}`))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			var marker string
			select {
			case marker = <-observed:
			default:
				t.Fatal("original Stripe checkout was not requested")
			}
			require.NotEmpty(t, marker)
			tradeNo := stripeWalletTradeNo(marker)
			assert.Zero(t, forwarded.Load(), "Stripe wallet checkout must not follow HTTPS-to-HTTP redirects")
			assert.Zero(t, leakedCredential.Load(), "redirect destination must not receive the merchant Authorization header")
			assert.Nil(t, providerClient.CheckRedirect, "wallet redirect policy must not mutate the shared SDK client")
			var result struct {
				Message string `json:"message"`
				TradeNo string `json:"trade_no"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
			assert.Equal(t, "error", result.Message)
			assert.Equal(t, tradeNo, result.TradeNo)
			assert.NotContains(t, response.Body.String(), "/forwarded")
			var order model.TopUp
			require.NoError(t, model.DB.Where("trade_no = ?", tradeNo).First(&order).Error)
			assert.Equal(t, common.TopUpStatusPending, order.Status)
			var buyer, inviter model.User
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			assert.Equal(t, -10, buyer.Quota)
			for range 2 {
				callback := httptest.NewRecorder()
				router.ServeHTTP(callback, stripeCheckoutPaymentRequest(t, keys, "cs_redirect_recovery", marker, 9000))
				assert.Equal(t, http.StatusOK, callback.Code)
			}
			require.NoError(t, model.DB.First(&buyer, 902).Error)
			require.NoError(t, model.DB.First(&inviter, 901).Error)
			assert.Equal(t, 990, buyer.Quota)
			assert.Equal(t, 107, inviter.AffQuota)
			var rebates int64
			require.NoError(t, model.DB.Model(&model.ReferralRebate{}).Where("top_up_id = ?", order.Id).Count(&rebates).Error)
			assert.EqualValues(t, 1, rebates)
		})
	}
}
