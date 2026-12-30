# 変更の記録

書き方と版の付け方は [VERSIONING.md](VERSIONING.md)。

## 未公開

- 人のトークンに求めるログインの強さを `BILLING_MIN_AAL` で決められる。足りなければ `401 insufficient_user_authentication`（RFC 9470）。設定しなければ今までどおり

## v0.1.0（2026-12-30）

最初の版。実験段階で、本番で使う前に決済サービスのテスト環境での確かめが要る（README）。

- Stripe と PAY.JP の契約の状態を受け取り、iam の利用権か Webhook に反映する
- 購入の入り口、請求書と税、従量課金、前払いのクレジット、突き合わせ
- API の定義 `api/openapi.json`
