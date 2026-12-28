# billing

決済サービスの契約の状態を受け取り、利用権の反映先に送るサーバー。決済サービスも反映先も固定せず、設定で選ぶ。

- 決済サービス: Stripe、PAY.JP
- 反映先: [iam](https://github.com/imohiyoko/iam) の利用権の管理 API、署名付きの汎用 Webhook、反映しない
- 営業側（CRM）: 署名付きの汎用 Webhook、送らない

> 実験段階。契約の状態の反映・購入の入り口・[突き合わせ](#突き合わせ)・[請求書と税](#請求書と税)まではある。返金の操作は決済サービスの画面で行う。
> 本番で使う前に、使う決済サービスのテスト環境で、購入から解約までを通して確かめること。

## 役割

- **決済**: 決済サービスとの連携（支払いの受け付け、結果の受け取り）
- **請求書・返金・税**: 決済サービスにできることは任せ、できないことは billing が補う（[請求書と税](#請求書と税)）

支払いの結果は、反映先を通して利用権に反映する。

## しくみ

```
決済サービス ──Webhook──▶ Provider（provider/）──Snapshot──▶ Service ──Op──▶ outbox ──▶ Sink（sink/）──▶ 反映先
```

1. **Provider** が Webhook の真正性を確かめ、契約の状態をスナップショット（`billing.Snapshot`）に揃える。
   差分ではなく状態を渡すので、イベントが前後しても古いものを捨てるだけで済む。
2. **Service** がスナップショットと今の記録を比べ、反映先に送る操作（付ける・一時停止・戻す・シート数・終える）を
   決め、契約の記録と一緒に 1 つのトランザクションで待ち行列（outbox）に積む。
3. **Dispatch** が待ち行列を順に **Sink** に送る。同じ契約の操作は順番を守り、失敗したら間隔を空けて送り直す。
   やり直しても直らない失敗（シートが足りない、設定の誤り）は外して記録する。

| 決済サービスの状態 | 反映先への操作 |
| --- | --- |
| 始まった | 付ける（`grant`） |
| シート数・追加のサービスアカウントの数が変わった | 数を変える（`set_seats`。追加のサービスアカウントは 0 にもできる） |
| 再試行も尽きて未払い | 一時停止（`suspend`、理由 `unpaid`） |
| 支払いが入った | 戻す（`resume`） |
| プランが変わった | 新しいプランで付けてから、古い方を終える |
| 解約した・終わった | 終える（`end`）。期間の終わりまで使える解約は、その時刻に終える |

### 決済サービスごとの注意

- **Stripe**: 契約の品目は、プランの品目と、追加のサービスアカウントの枠の品目の 2 つまで（下の「サービスアカウントの枠」）。
  再試行が尽きたときの扱いは、Stripe の設定で「未払い（unpaid）にする」を選ぶ
  （「解約する」だと一時停止を飛ばしてすぐ終わる）。購入の入り口で、契約のメタデータに `org_id`（と必要なら
  `payer_org_id`）を書く。
- **PAY.JP**: 定期課金（API v1）に数量が無いので、シート数は契約のメタデータ `seats`、追加のサービスアカウントの数は
  `machine_seats` から読む（枠の料金はプランの金額に含める）。
  Webhook には署名が無く、アカウントごとのトークン（`X-Payjp-Webhook-Token`）で確かめる。

### サービスアカウントの枠

iam はサービスアカウントを人のシートと別の枠で数える（iam の ADR 0148）。無料枠は iam のプランと設定が持ち、billing は
買い足した分（iam の `machine_seats`）だけを売る。価格とプランの対応に、プランに足す枠の価格を `role: machine_seats` で
書く。

```json
{"prices": [
  {"provider": "stripe", "price": "price_pro", "plan": "pln_pro"},
  {"provider": "stripe", "price": "price_pro_sa", "plan": "pln_pro", "role": "machine_seats"}
]}
```

契約の品目のうち、プランの価格がちょうど 1 つ、そのプランの枠の価格が多くて 1 つであること（違えば反映しない）。
減らすのを次の更新日にするには、Stripe の設定で日割りせず期間の終わりに変える（人のシートと同じ）。

### 顧客と外部の ID

billing の顧客は、負担する相手（`payer_org_id`）1 つに対応する。顧客と契約には、外部のシステムの ID を
種類ごとにいくつでも付けられる（決済サービスの顧客、営業側の取引先・商談など）。名前や連絡先は持たない。

決済サービスの顧客 ID は自動で顧客に付く。ほかの ID は、契約のメタデータに次のキーで書く。

| キー | 付く先 | 例 |
| --- | --- | --- |
| `customer_ref.<system>.<kind>` | 顧客 | `customer_ref.salesforce.account` |
| `subscription_ref.<system>.<kind>` | 契約 | `subscription_ref.salesforce.opportunity` |

1 つの ID は最初に付けた持ち主にだけ付き、後から別の持ち主には付け替えない。

### 請求書と税

請求書と返金の書類の記録を、負担する相手（`payer_org_id`）ごとに持ち、[API](#請求書の-api) で読める。書類を出すのは、
出せる決済サービスなら決済サービス、出せなければ billing。

| | Stripe | PAY.JP |
| --- | --- | --- |
| 請求書を出す | Stripe。billing は番号・金額・税・状態の写しを持つ | billing が、定期課金の支払いごとに発行する |
| 返金の書類 | Stripe のクレジットノートの写し | billing が、返金ごとに発行する |
| 税の計算 | Stripe（Stripe Tax か、Stripe に作った税率） | 受け取った税込みの額から billing が割り戻す |

**税務の判断はしない。** 適格請求書（インボイス）の記載事項に合わせて作ってあるが、自分の取引に合うかは税理士などに確かめること。

#### Stripe

- 決済画面で税を付けるには、`STRIPE_AUTOMATIC_TAX=true`（Stripe Tax に任せる。有料）か、`STRIPE_TAX_RATES`（Stripe に作った
  税率の ID。国内だけに売り、税率が 1 つならこれで足りる）のどちらかを設定する。どちらも無ければ税は付かない。
  すでにある契約には付かないので、Stripe の画面で契約に税率を付ける。
- `STRIPE_TAX_ID_COLLECTION=true` にすると、決済画面で会社名と税の番号を入れてもらえる（対応する国だけ）。
- 適格請求書にするには、Stripe の請求書の設定で、登録番号（JP TRN）を既定の税務番号にし、税の端数処理を明細ごとではなく
  小計に対して行うようにする（明細ごとの端数処理は認められない）。
- 返金は、支払いの返金だけで済ませず、請求書のクレジットノートを発行する。支払いだけを返金したものは、ここの記録に載らない。
- Webhook のエンドポイントに `invoice.finalized`・`invoice.paid`・`invoice.voided`・`invoice.marked_uncollectible`・`invoice.updated`・
  `credit_note.created`・`credit_note.voided` を足す。制限付きキーには Invoices と Credit notes の読み取りを足す（無いと、
  請求書の突き合わせが失敗する）。クレジットノートには契約が載っていないので、元の請求書が記録に無いとき（この版より前の請求書など）は
  `STRIPE_SECRET_KEY` で読んで見分ける（無いと、その Webhook を失敗で返す）。

#### PAY.JP（billing が発行する）

- `BILLING_ISSUER_NAME` を設定すると発行を始める。無ければ新しくは発行しない（発行済みの請求書の返金には書類を出す）。
- 同じ PAY.JP のアカウントに billing と関係ない定期課金があるなら、`PAYJP_SECRET_KEY` も設定する。契約のメタデータを読んで見分け、
  その支払いは無視する（消された契約は見分けられないので、記録せずに警告のログを出す。キーが無いと見分けられず、Webhook を失敗で返す）。
- `BILLING_ISSUER_SINCE` の日より前の支払いには発行しない。登録番号と税率が有効になった日にする。その日からの支払いのうち
  取り込めていないものは、突き合わせ（`PAYJP_SECRET_KEY` が要る）で 181 日前まで発行する。
- 登録番号と税率を設定すると適格請求書・適格返還請求書になる。税額は 1 つの書類につき 1 回だけ端数処理する。
- 番号・発行者・税率は発行したときの値で固定し、設定を変えても発行済みの書類は変わらない。税率を変えるときは、変わる前の
  支払いが取り込まれてから、`BILLING_ISSUER_SINCE` も変わる日に進める（前の支払いに新しい税率を書かないため）。
- 取引の内容には、支払いのときのプランの名前を書く。価格とプランの対応に `"plans": [{"plan": "pln_pro", "name": "Pro プラン"}]` を足す
  （無ければプランの ID）。支払いのときのプランを言い切れないとき（契約を後から取り込んだときや、
  支払いと同じ頃の契約のイベントが届いていないとき、変更のイベントを取りこぼしたかもしれないときなど）は `409 description_required` を
  返すので、`description` で内容を渡す。渡した内容は記録し、次からもそれを書く（訂正するときも同じ）。
  Org に属する呼び出し元は渡せない。プランの名前の設定を変えると、
  内容を渡していない発行済みの書類の表示も変わるので、名前を変えるときは新しいプランの ID にする。
- billing は名前を持たないので、宛名は書類を出すときに呼ぶ側が渡す。渡した宛名は記録しない。発行者には書類の写しを保存する
  義務があるので、相手に渡した書類は呼ぶ側で保存する。
- 定期課金でない支払いは扱わない。日本円だけを扱う。

### 反映先

- **iam**（`BILLING_SINK=iam`）: `/v1/admin/entitlements` の下だけを使い、iam の内部には依存しない。
  利用権は `source=subscription`、`source_ref=<決済サービス>:<契約 ID>` で付ける。API キーは権限
  `entitlements:manage` だけを持つサービスアカウントのものにする。
- **webhook**（`BILLING_SINK=webhook`）: 操作を JSON で利用者の URL に POST する。本文と署名の形は
  [`sink/webhook`](sink/webhook/webhook.go) の先頭に書いてある。受け取る側は `id` で重複を捨てる。
- **none**（`BILLING_SINK=none`）: どこにも送らない。

### 営業側（CRM）

契約の出来事（`subscription.started`・`changed`・`suspended`・`resumed`・`ended`）を、顧客と契約の外部の ID を
添えて営業側に送る。営業側はその ID で取引先や商談を見つけて更新する。見込み客や商談そのものは営業側に置き、
billing には持たない。

- **webhook**（`BILLING_CRM=webhook`）: JSON で自前の CRM に POST する。本文の形は
  [`crm/webhook`](crm/webhook/webhook.go) の先頭に、署名は利用権の Webhook と同じ。
- Salesforce などは `billing.CRM`（`Notify`）を実装して `crm/<名前>` に足す。

営業側に送れなくても、利用権の反映は止めない（送り先ごとに順番と再送を持つ）。

## 設定

環境変数で渡す。決済サービスは、シークレットを設定したものだけが有効になる（両方でもよい）。

| 名前 | 内容 |
| --- | --- |
| `BILLING_ADDR` | 待ち受けるアドレス（既定 `:8080`） |
| `BILLING_DATABASE_URL` | PostgreSQL の接続先。表は起動時に作る。無ければメモリに持つ（再起動で消える） |
| `BILLING_CATALOG` | 価格とプランの対応のファイル（[例](example.catalog.json)） |
| `STRIPE_WEBHOOK_SECRET` | Stripe の Webhook の署名シークレット（`whsec_...`） |
| `STRIPE_SECRET_KEY` | 決済画面と顧客ポータルを作るときの Stripe の API キー。権限を絞った制限付きキー（`rk_...`）を勧める |
| `STRIPE_AUTOMATIC_TAX` | `true` で、決済画面の税の計算を Stripe Tax に任せる（既定は `false`） |
| `STRIPE_TAX_RATES` | 契約に付ける Stripe の税率の ID（`txr_...`、カンマ区切り）。`STRIPE_AUTOMATIC_TAX` とは一緒に使えない |
| `STRIPE_TAX_ID_COLLECTION` | `true` で、決済画面で会社名と税の番号を入れてもらう（既定は `false`） |
| `BILLING_ISSUER_NAME` | billing が発行する請求書の発行者の名前。無ければ発行しない |
| `BILLING_ISSUER_SINCE` | この日（日本時間、`2026-12-01` の形）からの支払いに発行する。`BILLING_ISSUER_NAME` を使うときに要る |
| `BILLING_ISSUER_REGISTRATION_NUMBER` | 適格請求書発行事業者の登録番号（`T` と 13 桁） |
| `BILLING_ISSUER_TAX_RATE` | 消費税率（`10` など）。無ければ書類に税を書かない（免税事業者） |
| `BILLING_ISSUER_TAX_ROUNDING` | 税額の端数処理。`floor`（切り捨て、既定）、`ceil`（切り上げ）、`round`（四捨五入） |
| `BILLING_API_KEY` | 購入の入り口の API の固定の鍵 |
| `BILLING_INTROSPECTION_URL` | 購入の入り口の API をトークンで守るときの、イントロスペクション（RFC 7662）のエンドポイント |
| `BILLING_INTROSPECTION_CLIENT_ID`、`BILLING_INTROSPECTION_CLIENT_SECRET` | イントロスペクションに使う連携先の認証情報 |
| `BILLING_INTROSPECTION_AUDIENCE` | billing のリソースの URI。トークンの `aud` にこれが要る |
| `PAYJP_WEBHOOK_TOKEN` | PAY.JP の Webhook のトークン（`whook_...`） |
| `PAYJP_SECRET_KEY` | 突き合わせと、支払いの定期課金を調べるときの PAY.JP の API キー（無ければ突き合わせない） |
| `BILLING_RECONCILE_INTERVAL` | 突き合わせの間隔（既定 `1h`、`0` で止める） |
| `BILLING_SINK` | `iam`、`webhook`、`none` |
| `IAM_BASE_URL`、`IAM_API_KEY` | `BILLING_SINK=iam` のとき |
| `SINK_WEBHOOK_URL`、`SINK_WEBHOOK_SECRET` | `BILLING_SINK=webhook` のとき |
| `BILLING_CRM` | `webhook` か `none`（既定） |
| `CRM_WEBHOOK_URL`、`CRM_WEBHOOK_SECRET` | `BILLING_CRM=webhook` のとき |
| `BILLING_USAGE` | 購入の入り口の API の呼び出しのまとめ。`ocsf`、`json`、`off`（既定） |
| `BILLING_USAGE_FILE` | まとめの出力先のファイル（無ければ標準出力） |
| `BILLING_USAGE_PREFIX_KEY` | 接続元の範囲を HMAC にする鍵のファイル。`BILLING_USAGE` を使うときに要る。無ければ最初の起動で作る |
| `BILLING_USAGE_DETECTOR_DIR` | 使い方の変化の検知の、呼び出し元ごとのいつもの値を置くディレクトリ（無ければ検知しない） |
| `BILLING_USAGE_DETECTOR_KEY` | いつもの値に使う鍵のファイル。`BILLING_USAGE_DETECTOR_DIR` を使うときに要る。無ければ最初の起動で作る |

Webhook の受け口は `POST /webhooks/stripe` と `POST /webhooks/payjp`。

### 購入の入り口の API

自分のアプリや営業側のシステムのサーバーから、`Authorization: Bearer <鍵かトークン>` を付けて呼ぶ。
ブラウザから直接は呼ばない。`BILLING_API_KEY` も `BILLING_INTROSPECTION_URL` も無ければ API を出さない。

- 固定の鍵（`BILLING_API_KEY`）: すべての API とすべての Org を扱える。iam などの認可サーバーが無い構成向け。
- トークン（`BILLING_INTROSPECTION_URL`）: 認可サーバーのイントロスペクションで確かめる。`aud` に
  `BILLING_INTROSPECTION_AUDIENCE` があり、API ごとのスコープ（`/v1/checkout` は `billing:checkout`、`/v1/portal` は
  `billing:portal`、`/v1/invoices` は `billing:invoices`）が要る。トークンに `org_id` があれば、その Org の契約だけを扱える。送信者制約（DPoP・mTLS）の付いた
  トークンは受けない。
  iam なら、billing をリソースとして登録し（スコープ `billing:checkout`・`billing:portal`・`billing:invoices`）、呼び出す側のサービスアカウントに
  `resource` を付けてトークンを出させる。イントロスペクションには billing 用の機密の連携先を使い、リソースの
  `introspection_clients` に載せる。

```http
POST /v1/checkout
{"provider": "stripe", "plan_id": "pln_pro", "quantity": 5, "machine_seats": 2, "org_id": "org_1",
 "success_url": "https://app.example/done", "cancel_url": "https://app.example/cancel",
 "customer_refs": [{"system": "salesforce", "kind": "account", "id": "001..."}],
 "subscription_refs": [{"system": "salesforce", "kind": "opportunity", "id": "006..."}]}
→ {"url": "https://checkout.stripe.com/..."}

POST /v1/portal
{"provider": "stripe", "org_id": "org_1", "return_url": "https://app.example/settings"}
→ {"url": "https://billing.stripe.com/..."}
```

`plan_id` は設定の価格とプランの対応から価格に引き直す（同じプランに価格が 2 つ以上あると使えない）。
`machine_seats`（省けば 0）が 1 以上なら、プランの枠の価格を 2 つ目の品目にする。
`org_id` と外部の ID は契約のメタデータに書かれ、Webhook で戻ってきたときに顧客と契約に付く。
PAY.JP は API v1 にこの形の決済画面が無いので、`501 unsupported` を返す。

```sh
go run ./cmd/billing
```

### 請求書の API

認証は購入の入り口の API と同じ。金額は通貨の最小単位（日本円なら円）で、返金の書類も正の数。

```http
GET /v1/invoices?org_id=org_1&from=2026-12-01T00:00:00%2B09:00&to=2027-01-01T00:00:00%2B09:00&limit=50
→ {"invoices": [{"id": "payjp:ch_...", "kind": "invoice", "provider": "payjp", "payer_org_id": "org_1", "number": "INV-000001",
     "status": "paid", "currency": "jpy", "total": 1100, "tax": 100, "taxes": [{"rate_percent": "10", "taxable": 1000, ...}], ...}],
   "next_after": ""}

GET /v1/invoices/{id}

POST /v1/invoices/{id}/document
{"recipient": "買い手株式会社 御中"}
→ {"html": "<!DOCTYPE html>..."}   billing が発行した書類（印刷や PDF にできる HTML）
→ {"url": "https://pay.stripe.com/..."}   決済サービスの PDF。期限があるので、保存せずに毎回呼ぶ
```

- 一覧は新しい順。`next_after` が空でなければ、`after` に入れて次を読む。`org_id` は負担する相手で、省くとすべて（Org に属する
  呼び出し元は自分の Org だけ）。
- `kind` は `invoice` か `credit_note`（返金。`original_id` が元の請求書）。`status` は `open`・`paid`・`uncollectible`・`void`、返金の
  書類は `issued`・`void`。
- Stripe の税率は ID（`rate_id`）だけが分かり、`rate_percent` は付かない。
- `recipient` は billing が発行した書類だけに要る。敬称も含めてそのまま宛名になる。
- `description`（省ける）は取引の内容。billing が発行した書類だけに使い、Org に属する呼び出し元は `403` になる。

### 呼び出しのまとめと使い方の変化の検知

`BILLING_USAGE` を付けると、購入の入り口の API の呼び出しを、呼び出し元・操作・連携先・UA の種類・接続元の範囲ごとに
1 時間ずつまとめて出す（imohiyoko-go の `usage`。`ocsf` なら OCSF の API Activity）。SIEM に入れて調べる。
確かめられた呼び出し元だけを数える（トークンが通らない呼び出しは数えず、スコープが足りない呼び出しは失敗として数える）。
5xx で終わった呼び出し（決済サービスの不調や、PAY.JP の checkout の `501` など）は billing の側の都合なので、成功にも失敗にも数えない。

`BILLING_USAGE_DETECTOR_DIR` も付けると、まとめを呼び出し元ごとのいつもの値と比べ、いつもと違う使い方（初めての接続元、
初めての操作、急な増加など）を見つけて、ログと、まとめと同じ出力（OCSF の Detection Finding）に出す（`usage/baseline`）。
操作の重要度は [`httpapi/usage.go`](httpapi/usage.go)（購入の手続きは confidential、顧客ポータルは restricted）。
呼び出し元はサービスアカウントや連携先なので、iam には知らせない（答える本人がいない）。

### 突き合わせ

Webhook の取りこぼしや反映の失敗で生まれたずれを、`BILLING_RECONCILE_INTERVAL` ごとに見つけて直す。結果はログに出る。

- 決済サービスとの突き合わせ: API キー（`STRIPE_SECRET_KEY`・`PAYJP_SECRET_KEY`）がある決済サービスの契約の一覧を読み、
  記録と違う契約を、読み始めた時刻のスナップショットとして取り込む。その後に届いたイベントの方が勝つ。
  記録に無い契約は使える状態のものだけを取り込む。billing では使える状態なのに一覧に無い契約は、直さずに
  `missing` としてログに出す（人が見る）。
- 請求書の突き合わせ: 決済サービスの一覧（Stripe は 60 日、PAY.JP は 181 日以内）を読み、取りこぼした請求書と返金を足す。PAY.JP の
  返金の日付はイベントから読み、分からない返金は書類を作らずに `errors` としてログに出す（人が見る）。
- 反映先との突き合わせ: 反映先が読めるとき（`iam`）、利用権を記録に合わせる操作を積む。付いていない・止まっていない・
  席の数が違う・終えていない利用権を直す。反映先への操作が待ちの契約は、送り終えれば合うので見ない。
  ただし、反映先で人が終えた利用権は付け直さず、未払い以外の理由で人が止めた利用権は再開しない（不正利用などで先に止めることが
  あるため）。どちらも `held` としてログに出す。契約が続いているなら、決済サービス側で止めるかを人が決める。

## 決済サービスや反映先を足す

- 決済サービス: `billing.Provider`（`ParseWebhook` と `Capabilities`）を実装して `provider/<名前>` に置き、
  `cmd/billing` で設定から選べるようにする。
- 営業側: `billing.CRM`（`Notify`）を実装して `crm/<名前>` に置く。
- 反映先: `billing.Sink`（`Apply`）を実装して `sink/<名前>` に置く。同じ操作を何度受けても結果が同じになるようにし、
  やり直しても直らない失敗は `billing.Permanent` で包んで返す。
- 突き合わせ: 決済サービスは `billing.SubscriptionLister`、反映先は `billing.SinkReader` を実装すると対象になる。
- 請求書: 決済サービスは `billing.InvoiceProvider`（Webhook）と `billing.InvoiceLister`（突き合わせ）を実装する。書類を出せるなら
  `billing.InvoiceLinker` を、出せないなら支払いを `Unissued` で渡し、`billing.RefundHistorian` を実装する。

## 開発への参加

足りないものや不具合があれば、気軽に Issue や Pull Request をください（[CONTRIBUTING.md](CONTRIBUTING.md)）。脆弱性は公開の場所に書かず、[SECURITY.md](SECURITY.md) の方法で報告してください。

## ライセンス

[Apache License 2.0](LICENSE)
