# 変更の記録

書き方と版の付け方は [VERSIONING.md](VERSIONING.md)。

## 未公開

- 直した: 同じ秒に起きた Stripe の契約の変更が逆の順で届くと、席の数などが古い値に戻り、次の突き合わせまで直らなかった。時刻が同じときは、Stripe から契約の今の状態を読む（`STRIPE_SECRET_KEY` が要る。制限付きキーには Subscriptions の読み取り）
- 直した: 突き合わせを始めたのと同じ秒に起きた変更の通知を、古いものとして捨てることがあった
- 直した: `BILLING_DATABASE_URL` を設定しない（メモリに持つ）とき、起動し直した後の使用量の報告が、前と同じ識別子になって Stripe に黙って捨てられ、請求されなかった。PostgreSQL では起きない
- 足した: 決済サービスが任意で実装する `billing.SubscriptionReader` と、それを使う `Service.ApplyFrom`

## v0.1.0（2026-12-30）

最初の版。実験段階で、本番で使う前に決済サービスのテスト環境での確かめが要る（README）。

- Stripe と PAY.JP の契約の状態を受け取り、iam の利用権か Webhook に反映する
- 購入の入り口、請求書と税、従量課金、前払いのクレジット、突き合わせ
- API の定義 `api/openapi.json`
- 人のトークンに求めるログインの強さを `BILLING_MIN_AAL` で決められる。足りなければ `401 insufficient_user_authentication`（RFC 9470）。設定しなければ今までどおり
