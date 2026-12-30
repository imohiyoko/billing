# 開発への参加

billing に足りないもの、困ったこと、直したほうがよいところがあれば、気軽に Issue や Pull Request をください。小さな誤字の直しも歓迎します。日本語でも英語でもかまいません（Issues and pull requests in English are welcome）。

**脆弱性だけは、公開の Issue や Pull Request に書かないでください。** 報告の方法は [SECURITY.md](SECURITY.md) にあります。

## Issue

- **足りない機能**：何をしたいのか、今はどこで困っているのかを書いてください。作り方の案は無くてもかまいません
- **不具合**：使っている版（タグかコミット）、構成、再現の手順、期待した結果と実際の結果を書いてください。ログや設定を貼るときは、鍵・トークン・個人情報を消してください

## Pull Request

- 小さな直しは、Issue なしでそのまま送ってください
- 大きな機能や、API・設定・保存の形が変わるものは、先に Issue で相談してください。作ったあとで方針が合わないことを防ぐためです
- 1 つの Pull Request には 1 つの目的だけを入れ、何を・なぜ変えたかを書いてください
- 振る舞いを変えたら、テストと文書も一緒に直してください
- 使う側に影響する変更は [CHANGELOG.md](CHANGELOG.md) の「未公開」に 1 行書いてください。壊れる変更の扱いは [VERSIONING.md](VERSIONING.md) にあります
- CI が通り、メンテナーのレビューが済んだらマージします

## 手元での確かめ方

Go 1.27 以上が必要です。

```sh
go vet ./...
go test -race ./...
gofmt -l .   # 何も出なければよい
```

PostgreSQL のストアの契約テストは、接続先を渡したときだけ動きます（無ければ飛ばします）。ストアを変えたら、設定してからテストを動かしてください。

```sh
export BILLING_TEST_POSTGRES='postgres://billing:billing@127.0.0.1:5432/billing?sslmode=disable'
go test -race ./...
```

Stripe とのやり取りを変えたら、送る内容を Stripe の公式の API の定義と照らすテストも動かしてください（CI でも動きます）。鍵は要りません。

```sh
go run github.com/stripe/stripe-mock@v0.208.0 -http-port 12111 &   # 待ち受けが始まってから、次を動かす
BILLING_TEST_STRIPE_MOCK=http://127.0.0.1:12111 go test ./provider/stripe
```

本物の Stripe のテスト環境で、購入から突き合わせまでを通すテストもあります。テスト用の鍵（`sk_test_...`）が要り、本番の鍵では動きません。商品や顧客を作って片付けるので、専用のサンドボックスを使ってください。このリポジトリでは、シークレット `STRIPE_TEST_SECRET_KEY` があるときに GitHub Actions でも動きます。

```sh
BILLING_TEST_STRIPE_KEY=sk_test_... go test -count=1 -v -run TestLive -timeout 20m ./provider/stripe
```

## このリポジトリの決まり

- HTTP の API を変えたら、[api/openapi.json](api/openapi.json) も直してください。テストが、実際のやり取りをすべてこの定義と照らします
- 決済サービス・反映先・営業側を足すときは、README の「[決済サービスや反映先を足す](README.md#決済サービスや反映先を足す)」に沿ってください
- 特定の決済サービスや反映先の都合を、共通の部分（リポジトリの直下のパッケージ）に入れないでください
- テストや例に、本物の鍵や顧客の情報を入れないでください

## ライセンス

送ってもらった変更は、このリポジトリと同じ [Apache License 2.0](LICENSE) で提供されるものとして扱います（同ライセンスの第 5 条）。別の契約書（CLA）への署名は要りません。ほかから持ってきたコードを含むときは、出どころとライセンスを Pull Request に書いてください。
