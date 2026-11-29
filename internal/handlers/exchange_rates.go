package handlers

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"loose-leaf/internal/config"
	"loose-leaf/internal/db"
	"loose-leaf/internal/models"

	"github.com/gin-gonic/gin"
)

const (
	exchangeRatesTTL             = 6 * time.Hour
	exchangeRatesRefreshCooldown = 5 * time.Minute
	exchangeRatesHTTPTimeout     = 5 * time.Second
)

// DefaultExchangeRatesToCNY 静态兜底汇率表 (1 unit Currency = Rate CNY)
var DefaultExchangeRatesToCNY = map[string]float64{
	"CNY": 1.0,
	"USD": 7.25,
	"HKD": 0.93,
	"JPY": 0.048,
	"EUR": 7.85,
	"GBP": 9.20,
	"SGD": 5.40,
	"AUD": 4.75,
	"TWD": 0.225,
	"KRW": 0.0052,
	"CAD": 5.15,
	"MOP": 0.90,
	"THB": 0.21,
	"MYR": 1.63,
	"CHF": 8.20,
	"NZD": 4.30,
}

type exchangeRateSnapshot struct {
	Rates     map[string]float64
	Source    string
	UpdatedAt time.Time
}

var (
	exchangeRatesMu       sync.RWMutex
	cachedExchangeRates   *exchangeRateSnapshot
	lastExchangeFetchTry  time.Time
	exchangeRatesRefreshing bool
	exchangeRateClient    = &http.Client{Timeout: exchangeRatesHTTPTimeout}

	// 可注入的外部汇率抓取函数，便于单测离线验证
	fetchExternalExchangeRates = defaultFetchExternalExchangeRates
)

func roundRate6(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 1.0
	}
	return math.Round(v*1_000_000) / 1_000_000
}

func cloneDefaultRates() map[string]float64 {
	out := make(map[string]float64, len(DefaultExchangeRatesToCNY))
	for k, v := range DefaultExchangeRatesToCNY {
		out[k] = v
	}
	return out
}

func cloneRatesMap(src map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// resetExchangeRatesCacheForTest 仅用于单元测试隔离内存缓存
func resetExchangeRatesCacheForTest() {
	exchangeRatesMu.Lock()
	cachedExchangeRates = nil
	lastExchangeFetchTry = time.Time{}
	exchangeRatesRefreshing = false
	exchangeRatesMu.Unlock()
}

func defaultFetchExternalExchangeRates() (map[string]float64, string, error) {
	if rates, err := fetchRatesFromOpenERAPI(); err == nil && len(rates) > 1 {
		return rates, "open.er-api", nil
	}
	if rates, err := fetchRatesFromFrankfurter(); err == nil && len(rates) > 1 {
		return rates, "frankfurter", nil
	}
	return nil, "", fmt.Errorf("all exchange rate providers unavailable")
}

func fetchRatesFromOpenERAPI() (map[string]float64, error) {
	resp, err := exchangeRateClient.Get("https://open.er-api.com/v6/latest/CNY")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("open.er-api status %d", resp.StatusCode)
	}
	var payload struct {
		Result string             `json:"result"`
		Rates  map[string]float64 `json:"rates"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	if payload.Result != "" && payload.Result != "success" {
		return nil, fmt.Errorf("open.er-api result %s", payload.Result)
	}
	return invertRatesFromCNY(payload.Rates), nil
}

func fetchRatesFromFrankfurter() (map[string]float64, error) {
	resp, err := exchangeRateClient.Get("https://api.frankfurter.app/latest?from=CNY")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("frankfurter status %d", resp.StatusCode)
	}
	var payload struct {
		Rates map[string]float64 `json:"rates"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return invertRatesFromCNY(payload.Rates), nil
}

func invertRatesFromCNY(cnyBaseRates map[string]float64) map[string]float64 {
	merged := cloneDefaultRates()
	for rawCode, unitsPerCNY := range cnyBaseRates {
		code := strings.ToUpper(strings.TrimSpace(rawCode))
		if len(code) != 3 || math.IsNaN(unitsPerCNY) || math.IsInf(unitsPerCNY, 0) || unitsPerCNY <= 0 {
			continue
		}
		if code == "CNY" {
			merged[code] = 1.0
			continue
		}
		// 仅保留默认关注清单及已存在币种，防止冷门小币种膨胀 SQLite 表
		if _, tracked := DefaultExchangeRatesToCNY[code]; tracked {
			merged[code] = roundRate6(1.0 / unitsPerCNY)
		}
	}
	merged["CNY"] = 1.0
	return merged
}

func loadRatesFromDB() (*exchangeRateSnapshot, bool) {
	if db.DB == nil {
		return nil, false
	}
	var rows []models.ExchangeRate
	if err := db.DB.Find(&rows).Error; err != nil || len(rows) == 0 {
		return nil, false
	}
	rates := cloneDefaultRates()
	var latest time.Time
	source := "fallback"
	hasLive := false
	for _, r := range rows {
		code := strings.ToUpper(strings.TrimSpace(r.Code))
		if len(code) != 3 || r.RateToCNY <= 0 {
			continue
		}
		rates[code] = r.RateToCNY
		if r.UpdatedAt.After(latest) {
			latest = r.UpdatedAt
		}
		if r.Source != "" && r.Source != "fallback" {
			source = r.Source
			hasLive = true
		}
	}
	rates["CNY"] = 1.0
	if latest.IsZero() {
		latest = time.Now()
	}
	return &exchangeRateSnapshot{
		Rates:     rates,
		Source:    source,
		UpdatedAt: latest,
	}, hasLive
}

func persistRatesToDB(rates map[string]float64, source string, now time.Time) {
	if db.DB == nil {
		return
	}
	for code, rate := range rates {
		if len(code) != 3 || rate <= 0 {
			continue
		}
		row := models.ExchangeRate{
			Code:      code,
			RateToCNY: rate,
			Source:    source,
			UpdatedAt: now,
		}
		_ = db.DB.Save(&row).Error
	}
}

func refreshExchangeRatesNow() *exchangeRateSnapshot {
	rates, source, err := fetchExternalExchangeRates()
	now := time.Now()
	if err == nil && len(rates) > 0 {
		snap := &exchangeRateSnapshot{
			Rates:     rates,
			Source:    source,
			UpdatedAt: now,
		}
		persistRatesToDB(rates, source, now)
		exchangeRatesMu.Lock()
		cachedExchangeRates = snap
		lastExchangeFetchTry = now
		exchangeRatesMu.Unlock()
		return snap
	}

	exchangeRatesMu.Lock()
	lastExchangeFetchTry = now
	existing := cachedExchangeRates
	exchangeRatesMu.Unlock()
	if existing != nil {
		return existing
	}
	if dbSnap, _ := loadRatesFromDB(); dbSnap != nil {
		exchangeRatesMu.Lock()
		cachedExchangeRates = dbSnap
		exchangeRatesMu.Unlock()
		return dbSnap
	}
	return &exchangeRateSnapshot{
		Rates:     cloneDefaultRates(),
		Source:    "fallback",
		UpdatedAt: now,
	}
}

func getCurrentExchangeRatesSnapshot(forceRefresh bool) exchangeRateSnapshot {
	now := time.Now()

	exchangeRatesMu.RLock()
	mem := cachedExchangeRates
	lastTry := lastExchangeFetchTry
	refreshing := exchangeRatesRefreshing
	exchangeRatesMu.RUnlock()

	if mem == nil {
		if dbSnap, hasLive := loadRatesFromDB(); dbSnap != nil {
			exchangeRatesMu.Lock()
			if cachedExchangeRates == nil {
				cachedExchangeRates = dbSnap
			}
			mem = cachedExchangeRates
			exchangeRatesMu.Unlock()
			if !hasLive && !forceRefresh && now.Sub(lastTry) >= exchangeRatesRefreshCooldown {
				mem = refreshExchangeRatesNow()
			}
		}
	}

	if mem == nil {
		mem = refreshExchangeRatesNow()
		return exchangeRateSnapshot{
			Rates:     cloneRatesMap(mem.Rates),
			Source:    mem.Source,
			UpdatedAt: mem.UpdatedAt,
		}
	}

	isStale := now.Sub(mem.UpdatedAt) >= exchangeRatesTTL
	if forceRefresh && now.Sub(lastTry) >= exchangeRatesRefreshCooldown {
		mem = refreshExchangeRatesNow()
	} else if isStale && !refreshing && now.Sub(lastTry) >= exchangeRatesRefreshCooldown {
		exchangeRatesMu.Lock()
		if !exchangeRatesRefreshing {
			exchangeRatesRefreshing = true
			go func() {
				defer func() {
					exchangeRatesMu.Lock()
					exchangeRatesRefreshing = false
					exchangeRatesMu.Unlock()
				}()
				refreshExchangeRatesNow()
			}()
		}
		exchangeRatesMu.Unlock()
	}

	return exchangeRateSnapshot{
		Rates:     cloneRatesMap(mem.Rates),
		Source:    mem.Source,
		UpdatedAt: mem.UpdatedAt,
	}
}

// LookupExchangeRateToCNY 查询某币种对人民币的汇率 (1 Currency = Rate CNY)
func LookupExchangeRateToCNY(code string) (float64, bool) {
	norm := strings.ToUpper(strings.TrimSpace(code))
	if norm == "" || norm == "CNY" {
		return 1.0, true
	}
	snap := getCurrentExchangeRatesSnapshot(false)
	if rate, ok := snap.Rates[norm]; ok && rate > 0 {
		return rate, true
	}
	if rate, ok := DefaultExchangeRatesToCNY[norm]; ok && rate > 0 {
		return rate, true
	}
	return 0, false
}

// GetExchangeRates GET /api/v1/exchange-rates 返回以人民币为基准的汇率表
func GetExchangeRates(c *gin.Context) {
	forceRefresh := strings.EqualFold(strings.TrimSpace(c.Query("refresh")), "true")
	snap := getCurrentExchangeRatesSnapshot(forceRefresh)
	Success(c, gin.H{
		"base":       "CNY",
		"rates":      snap.Rates,
		"source":     snap.Source,
		"updated_at": snap.UpdatedAt.In(config.BeijingLocation),
	})
}
