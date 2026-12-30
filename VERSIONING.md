# 版と互換性

版の付け方・壊れる変更の定義・版の出し方は、全リポジトリに共通の [imohiyoko-go の VERSIONING.md](https://github.com/imohiyoko/imohiyoko-go/blob/main/VERSIONING.md) に沿う。ここには、このリポジトリで約束するものだけを書く。

| 約束するもの | CI が比べるか |
|---|---|
| `/v1/...` の API（[`api/openapi.json`](api/openapi.json)） | はい |
| 決済サービス・反映先・営業側を足すための Go の公開 API（`internal` と `cmd` を除く） | はい |
| 反映先と営業側に送る Webhook の本文と署名 | いいえ |
| 環境変数と、価格とプランの対応のファイル（`BILLING_CATALOG`） | いいえ |
| データベースの表（前の版のデータを、新しい版が起動時に直して読む） | いいえ |

「いいえ」のものは、変えるときに人が見て、壊れるなら [CHANGELOG.md](CHANGELOG.md) に書く。
