package handlers

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"testing"

	"loose-leaf/internal/db"
	"loose-leaf/internal/middleware"
	"loose-leaf/internal/models"

	"github.com/gin-gonic/gin"
)

func setupCurrencyTestRouter(t *testing.T) (*gin.Engine, string) {
	t.Helper()
	r, token := setupContractRouter(t)
	if err := db.DB.AutoMigrate(&models.ExchangeRate{}); err != nil {
		t.Fatalf("迁移 ExchangeRate 失败: %v", err)
	}
	r.GET("/api/v1/exchange-rates", GetExchangeRates)
	r.GET("/api/v1/transactions/summary", middleware.AdminAuthRequired(), GetTransactionSummary)
	return r, token
}

func TestCreateTransactionMultiCurrency(t *testing.T) {
	r, token := setupCurrencyTestRouter(t)
	origFetcher := fetchExternalExchangeRates
	fetchExternalExchangeRates = func() (map[string]float64, string, error) {
		return map[string]float64{"CNY": 1.0, "HKD": 0.92, "USD": 7.25}, "mock", nil
	}
	defer func() {
		fetchExternalExchangeRates = origFetcher
		resetExchangeRatesCacheForTest()
	}()
	resetExchangeRatesCacheForTest()

	// 1. 默认人民币记账：自动填充 CNY / original_amount / exchange_rate
	w := doJSON(r, http.MethodPost, "/api/v1/transactions", token, map[string]any{
		"amount":   3500,
		"type":     "expense",
		"category": "餐饮",
		"title":    "午饭",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("create CNY failed: %d %s", w.Code, w.Body.String())
	}
	var cnyResp struct {
		Data models.Transaction `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &cnyResp); err != nil {
		t.Fatal(err)
	}
	if cnyResp.Data.Currency != "CNY" || cnyResp.Data.OriginalAmount != 3500 || cnyResp.Data.ExchangeRate != 1.0 {
		t.Fatalf("unexpected CNY defaults: %+v", cnyResp.Data)
	}

	// 2. 美元记账（同时传实扣人民币 amount 与 original_amount，未传 exchange_rate -> 反推汇率）
	w = doJSON(r, http.MethodPost, "/api/v1/transactions", token, map[string]any{
		"amount":          14500,
		"currency":        "usd",
		"original_amount": 2000,
		"type":            "expense",
		"category":        "购物",
		"title":           "App Store",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("create USD with amount failed: %d %s", w.Code, w.Body.String())
	}
	var usdResp struct {
		Data models.Transaction `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &usdResp); err != nil {
		t.Fatal(err)
	}
	if usdResp.Data.Currency != "USD" || usdResp.Data.OriginalAmount != 2000 || usdResp.Data.Amount != 14500 {
		t.Fatalf("unexpected USD fields: %+v", usdResp.Data)
	}
	if math.Abs(usdResp.Data.ExchangeRate-7.25) > 1e-6 {
		t.Fatalf("expected inferred exchange_rate=7.25, got %v", usdResp.Data.ExchangeRate)
	}

	// 3. 日元记账（只传 original_amount + exchange_rate，不传 amount -> 自动折算）
	w = doJSON(r, http.MethodPost, "/api/v1/transactions", token, map[string]any{
		"amount":          0,
		"currency":        "JPY",
		"original_amount": 150000, // 1500 日元 * 100
		"exchange_rate":   0.048,
		"type":            "expense",
		"category":        "餐饮",
		"title":           "拉面",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("create JPY auto-convert failed: %d %s", w.Code, w.Body.String())
	}
	var jpyResp struct {
		Data models.Transaction `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &jpyResp); err != nil {
		t.Fatal(err)
	}
	if jpyResp.Data.Amount != 7200 || jpyResp.Data.OriginalAmount != 150000 || jpyResp.Data.Currency != "JPY" {
		t.Fatalf("expected amount=7200 CNY cents, got %+v", jpyResp.Data)
	}

	// 4. 港币记账（只传 currency + original_amount -> 走汇率缓存折算）
	w = doJSON(r, http.MethodPost, "/api/v1/transactions", token, map[string]any{
		"currency":        "HKD",
		"original_amount": 10000,
		"type":            "expense",
		"category":        "交通",
		"title":           "港铁",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("create HKD using cached rate failed: %d %s", w.Code, w.Body.String())
	}
	var hkdResp struct {
		Data models.Transaction `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &hkdResp); err != nil {
		t.Fatal(err)
	}
	if hkdResp.Data.Amount != 9200 || math.Abs(hkdResp.Data.ExchangeRate-0.92) > 1e-6 {
		t.Fatalf("expected HKD converted amount=9200 rate=0.92, got %+v", hkdResp.Data)
	}

	// 5. 非法币种 & 外币分期拦截
	if w := doJSON(r, http.MethodPost, "/api/v1/transactions", token, map[string]any{
		"amount":          1000,
		"currency":        "US",
		"original_amount": 100,
		"type":            "expense",
		"category":        "餐饮",
	}); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid currency should 400, got %d", w.Code)
	}

	if w := doJSON(r, http.MethodPost, "/api/v1/transactions", token, map[string]any{
		"amount":                   14500,
		"currency":                 "USD",
		"original_amount":          2000,
		"type":                     "expense",
		"category":                 "购物",
		"is_installment":           true,
		"installment_channel_code": "huabei",
		"installment_months":       3,
	}); w.Code != http.StatusBadRequest {
		t.Fatalf("foreign installment should 400, got %d", w.Code)
	}
}

func TestUpdateTransactionPreservesForeignCurrencyFromLegacyClients(t *testing.T) {
	r, token := setupCurrencyTestRouter(t)

	tx := models.Transaction{
		Amount:         14500,
		Currency:       "USD",
		OriginalAmount: 2000,
		ExchangeRate:   7.25,
		Type:           "expense",
		Category:       "订阅",
		Title:          "Claude",
	}
	if err := db.DB.Create(&tx).Error; err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/v1/transactions/%d", tx.ID)

	// 1. 旧端只改分类/标题，不携带 currency / original_amount / exchange_rate
	w := doJSON(r, http.MethodPut, path, token, map[string]any{
		"amount":   14500,
		"type":     "expense",
		"category": "学习",
		"title":    "Claude Pro",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("legacy update failed: %d %s", w.Code, w.Body.String())
	}
	var updated1 struct {
		Data models.Transaction `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &updated1)
	if updated1.Data.Currency != "USD" || updated1.Data.OriginalAmount != 2000 || math.Abs(updated1.Data.ExchangeRate-7.25) > 1e-6 {
		t.Fatalf("legacy edit corrupted foreign fields: %+v", updated1.Data)
	}

	// 2. 旧端改实扣人民币金额，不携带币种字段 -> 保留 USD 与 original_amount，重算 exchange_rate
	w = doJSON(r, http.MethodPut, path, token, map[string]any{
		"amount":   14600,
		"type":     "expense",
		"category": "学习",
		"title":    "Claude Pro",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("legacy amount edit failed: %d %s", w.Code, w.Body.String())
	}
	var updated2 struct {
		Data models.Transaction `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &updated2)
	if updated2.Data.Currency != "USD" || updated2.Data.OriginalAmount != 2000 || math.Abs(updated2.Data.ExchangeRate-7.30) > 1e-6 {
		t.Fatalf("expected USD/2000/7.30 after CNY tweak, got %+v", updated2.Data)
	}

	// 3. 新端显式切回 CNY -> 重置 original_amount 与 exchange_rate
	w = doJSON(r, http.MethodPut, path, token, map[string]any{
		"amount":   14600,
		"currency": "CNY",
		"type":     "expense",
		"category": "学习",
		"title":    "Claude Pro",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("switch back to CNY failed: %d %s", w.Code, w.Body.String())
	}
	var updated3 struct {
		Data models.Transaction `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &updated3)
	if updated3.Data.Currency != "CNY" || updated3.Data.OriginalAmount != 14600 || updated3.Data.ExchangeRate != 1.0 {
		t.Fatalf("expected CNY reset, got %+v", updated3.Data)
	}
}

func TestSummaryAndExchangeRatesEndpoint(t *testing.T) {
	r, token := setupCurrencyTestRouter(t)
	origFetcher := fetchExternalExchangeRates
	defer func() {
		fetchExternalExchangeRates = origFetcher
		resetExchangeRatesCacheForTest()
	}()

	// 1. 汇率接口成功场景
	resetExchangeRatesCacheForTest()
	fetchExternalExchangeRates = func() (map[string]float64, string, error) {
		return map[string]float64{"CNY": 1.0, "USD": 7.21, "JPY": 0.0475}, "mock-er", nil
	}
	w := doJSON(r, http.MethodGet, "/api/v1/exchange-rates", token, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET exchange-rates failed: %d %s", w.Code, w.Body.String())
	}
	var rateResp struct {
		Data struct {
			Base   string             `json:"base"`
			Source string             `json:"source"`
			Rates  map[string]float64 `json:"rates"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rateResp); err != nil {
		t.Fatal(err)
	}
	if rateResp.Data.Base != "CNY" || rateResp.Data.Source != "mock-er" || math.Abs(rateResp.Data.Rates["USD"]-7.21) > 1e-6 {
		t.Fatalf("unexpected exchange rates response: %+v", rateResp.Data)
	}

	// 2. 上游失败且无缓存时兜底静态表，不返回 500
	resetExchangeRatesCacheForTest()
	db.DB.Where("1 = 1").Delete(&models.ExchangeRate{})
	fetchExternalExchangeRates = func() (map[string]float64, string, error) {
		return nil, "", fmt.Errorf("upstream down")
	}
	w = doJSON(r, http.MethodGet, "/api/v1/exchange-rates", token, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET exchange-rates fallback should 200, got %d %s", w.Code, w.Body.String())
	}

	// 3. 月度统计：CNY 合计 + foreign_currency_breakdown
	doJSON(r, http.MethodPost, "/api/v1/transactions", token, map[string]any{
		"amount":      5000,
		"type":        "expense",
		"category":    "餐饮",
		"occurred_at": "2026-11-10T12:00:00+08:00",
	})
	doJSON(r, http.MethodPost, "/api/v1/transactions", token, map[string]any{
		"amount":          14500,
		"currency":        "USD",
		"original_amount": 2000,
		"type":            "expense",
		"category":        "订阅",
		"occurred_at":     "2026-11-11T12:00:00+08:00",
	})
	w = doJSON(r, http.MethodGet, "/api/v1/transactions/summary?year=2026&month=11", token, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET summary failed: %d %s", w.Code, w.Body.String())
	}
	var sumResp struct {
		Data gin.H `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &sumResp); err != nil {
		t.Fatal(err)
	}
	if int64(sumResp.Data["total_expense"].(float64)) != 19500 {
		t.Fatalf("expected total_expense=19500, got %v", sumResp.Data["total_expense"])
	}
	fb := sumResp.Data["foreign_currency_breakdown"].(map[string]any)
	if int64(fb["USD"].(float64)) != 2000 {
		t.Fatalf("expected foreign USD=2000, got %v", fb)
	}
}
