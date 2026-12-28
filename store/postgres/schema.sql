-- billing の表。Migrate が起動のたびに流すので、何度流しても同じ結果になるように書く。

-- 処理済みの決済サービスのイベント（重複の判定）
create table if not exists billing_events (
    id         text primary key,
    seen_at    timestamptz not null default now()
);

-- 顧客。負担する相手（payer_org_id）1 つに 1 行。名前や連絡先は持たない
create table if not exists billing_customers (
    org_id     text primary key,
    created_at timestamptz not null default now()
);

-- 契約と、反映先に今どう伝えてあるか
create table if not exists billing_subscriptions (
    id            text primary key,          -- <決済サービス>:<契約 ID>
    provider      text not null,
    provider_id   text not null,
    customer_id   text not null default '',  -- 決済サービスの顧客 ID
    org_id        text not null default '',
    payer_org_id  text not null default '',
    plan_id       text not null default '',
    seats         integer not null default 0,
    status        text not null default '',
    ends_at       timestamptz,
    last_event_at timestamptz not null
);
-- 買い足したサービスアカウントの枠の数（後から足した列）
alter table billing_subscriptions add column if not exists machine_seats integer not null default 0;
-- プランの移り変わり（billing.PlanPeriod の JSON。後から足した列）
alter table billing_subscriptions add column if not exists plans jsonb not null default '[]';
create index if not exists billing_subscriptions_ends_at on billing_subscriptions (ends_at) where ends_at is not null;

-- 外部のシステムの ID（決済サービスの顧客、営業側の取引先・商談など）。1 つの ID の持ち主は 1 つだけ
create table if not exists billing_external_refs (
    system      text not null,
    kind        text not null,
    external_id text not null,
    owner_type  text not null check (owner_type in ('customer', 'subscription')),
    owner_id    text not null,
    created_at  timestamptz not null default now(),
    primary key (system, kind, external_id)
);
create index if not exists billing_external_refs_owner on billing_external_refs (owner_type, owner_id);

-- 反映先へ送る操作の待ち行列
create table if not exists billing_outbox (
    seq             bigserial primary key,
    key             text not null unique,
    source_ref      text not null,
    kind            text not null,
    payload         jsonb not null,
    attempts        integer not null default 0,
    next_attempt_at timestamptz not null,
    last_error      text not null default '',
    dead            boolean not null default false,
    created_at      timestamptz not null
);
create index if not exists billing_outbox_pending on billing_outbox (seq) where not dead;

-- 請求書と返金の書類。body は billing.Invoice の JSON。並べ替えの照合順はサーバーの設定に左右されないようにする
create table if not exists billing_invoices (
    id           text collate "C" primary key, -- <決済サービス>:<請求書や支払いの ID>
    payer_org_id text not null,
    issued_at    timestamptz not null,
    body         jsonb not null
);
create index if not exists billing_invoices_payer on billing_invoices (payer_org_id, issued_at desc, id desc);
create index if not exists billing_invoices_issued_at on billing_invoices (issued_at desc, id desc);

-- billing が発行する書類の番号（種類ごとの最後の番号）
create table if not exists billing_invoice_numbers (
    kind text primary key,
    last bigint not null
);

-- 従量の価格のメーター（後から足した列）
alter table billing_subscriptions add column if not exists meter text not null default '';
create index if not exists billing_subscriptions_meter_org on billing_subscriptions (meter, org_id) where meter <> '';
create index if not exists billing_subscriptions_meter_customer on billing_subscriptions (meter, provider, customer_id) where meter <> '';

-- 使用量の報告（契約・メーター・1 分ごとの合計）。決済サービスのメーターに送る
create table if not exists billing_meter_reports (
    id              text primary key,       -- 決済サービスに渡す識別子
    subscription_id text not null,
    meter           text not null,
    units           bigint not null,
    occurred_at     timestamptz not null,
    state           text not null default 'pending' check (state in ('pending', 'sent', 'dead')),
    attempts        integer not null default 0,
    next_attempt_at timestamptz not null,
    maybe_sent_at   timestamptz,            -- 届いたかもしれない最初の送信の時刻
    last_error      text not null default '',
    created_at      timestamptz not null
);
create index if not exists billing_meter_reports_pending on billing_meter_reports (next_attempt_at) where state = 'pending';

-- 使用量の記録。units は受け取ったときの重みで決めた単位数
create table if not exists billing_meter_events (
    org_id          text not null,
    event_id        text not null,          -- 連携先が付けた ID（重複の判定）
    subscription_id text not null,
    meter           text not null,
    operation       text not null,
    quantity        bigint not null,
    units           bigint not null,
    occurred_at     timestamptz not null,
    recorded_at     timestamptz not null,
    report_id       text references billing_meter_reports (id), -- 入れた報告。まだなら null
    primary key (org_id, event_id)
);
create index if not exists billing_meter_events_org on billing_meter_events (org_id, occurred_at);

-- 前払いのクレジット（まとまりごとの残高）。買ったもの（paid）と無償のもの（free、included）は kind で分ける
create table if not exists billing_credit_lots (
    id              text collate "C" primary key,
    org_id          text not null,
    payer_org_id    text not null,             -- 払った相手。プランの無料分では空
    kind            text not null check (kind in ('paid', 'free', 'included')),
    meter           text not null,
    subscription_id text not null,             -- プランの無料分の元の契約。買ったものでは空
    units           bigint not null,
    used            bigint not null default 0,
    revoked         bigint not null default 0, -- 返金で取り消した分
    revoked_at      timestamptz,
    amount          bigint not null,           -- 払った額（税込み、通貨の最小単位）
    currency        text not null,
    starts_at       timestamptz not null,
    expires_at      timestamptz not null,
    created_at      timestamptz not null
);
create index if not exists billing_credit_lots_org on billing_credit_lots (org_id, expires_at);

-- 使用量に充てたクレジット。過去のある時点の残高は、ここから計算できる
create table if not exists billing_credit_uses (
    lot_id   text collate "C" not null references billing_credit_lots (id),
    org_id   text not null,
    event_id text not null,
    units    bigint not null,
    used_at  timestamptz not null,
    primary key (lot_id, org_id, event_id)
);

create index if not exists billing_subscriptions_org on billing_subscriptions (org_id);

-- 使用量のうちクレジットで払った分（後から足した列）。subscription_id が空の使用量は、後払いにできないもの
alter table billing_meter_events add column if not exists credit_units bigint not null default 0;
drop index if exists billing_meter_events_unreported;
create index if not exists billing_meter_events_postpaid on billing_meter_events (occurred_at)
    where report_id is null and subscription_id <> '' and units > credit_units;
