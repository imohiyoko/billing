package httpapi

import "github.com/imohiyoko/imohiyoko-go/usage/baseline"

// UsageService は呼び出しのまとめと重要度の表で使うサービスの名前。
const UsageService = "billing"

// Sensitivity は購入の入り口の API の操作ごとの重要度。操作の名前は http.ServeMux のパターン。
// 新しい API を足したら、ここにも足す（TestSensitivityCoversRoutes が漏れを見つける）。
//
//   - confidential：購入の手続きを始める（その Org の契約と金額が動く入り口）。請求書を読む（取引の中身）。
//     使用量を報告する・読む（請求の額が動く）。クレジットを買う・残高を読む
//   - restricted：顧客ポータルを開く（支払い方法や請求先を変え、契約を止められる画面への入り口）
var Sensitivity = baseline.Tiers{
	"POST /v1/checkout": baseline.TierConfidential,
	"POST /v1/portal":   baseline.TierRestricted,

	"GET /v1/invoices":                baseline.TierConfidential,
	"GET /v1/invoices/{id}":           baseline.TierConfidential,
	"POST /v1/invoices/{id}/document": baseline.TierConfidential,

	"POST /v1/usage": baseline.TierConfidential,
	"GET /v1/usage":  baseline.TierConfidential,

	"POST /v1/credits/checkout": baseline.TierConfidential,
	"GET /v1/credits":           baseline.TierConfidential,
}

// SensitivityCatalog は検知（baseline.Config.Sensitivity）に渡す重要度の表。
func SensitivityCatalog() baseline.Catalog {
	return baseline.Catalog{UsageService: Sensitivity}
}
