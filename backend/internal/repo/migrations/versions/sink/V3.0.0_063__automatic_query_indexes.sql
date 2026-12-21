-- UNS 自动索引（只优化 public.uns_record）：查询形状统计、索引使用快照、顾问记录与顾问进度。
-- 这些表只保存字段路径、计数和耗时，不保存查询值或业务数据；保留期由顾问任务清理。

-- 查询形状按 (集合, 形状哈希, 小时) 聚合：各副本在内存里先聚合，每分钟批量 upsert 一次（各列累加）。
-- shape 只含路径与 schema 类型：{op, eq, in, range, sort:[{field,direction}], noIndexable, types}。
-- shape_hash='writes' 是保留行：只记该集合这一小时的写入次数（calls），用于读写比。
-- histogram 是固定上界（毫秒）的计数：1,2,5,10,20,50,100,200,500,1000,2000,5000,10000,+inf，共 14 格，用来估算 p95。
-- 保留 14 天。
CREATE TABLE IF NOT EXISTS public.uns_query_shape_stat (
    collection_id TEXT             NOT NULL,
    shape_hash    TEXT             NOT NULL,
    bucket        BIGINT           NOT NULL,
    shape         JSONB            NOT NULL DEFAULT '{}'::jsonb,
    calls         BIGINT           NOT NULL DEFAULT 0,
    total_ms      DOUBLE PRECISION NOT NULL DEFAULT 0,
    max_ms        DOUBLE PRECISION NOT NULL DEFAULT 0,
    histogram     BIGINT[]         NOT NULL DEFAULT '{0,0,0,0,0,0,0,0,0,0,0,0,0,0}',
    timeouts      BIGINT           NOT NULL DEFAULT 0,
    rows_returned BIGINT           NOT NULL DEFAULT 0,
    updated_at    BIGINT           NOT NULL,
    PRIMARY KEY (collection_id, shape_hash, bucket),
    CHECK (cardinality(histogram) = 14)
);
CREATE INDEX IF NOT EXISTS idx_uns_query_shape_stat_bucket ON public.uns_query_shape_stat (bucket);

-- 物理索引使用快照：每天一次读 pg_stat_user_indexes.idx_scan。
-- scan_delta 是与上一次快照的差；读数比上一次小（统计被重置）时为 NULL，当天不计入「连续未使用」。
-- day 是 UTC 当天零点（Unix 毫秒）；index_id 是对应的 index_state 任务 ID（不是平台任务的索引为空，只做参考）。
-- 保留 30 天。
CREATE TABLE IF NOT EXISTS public.uns_index_usage (
    index_name    TEXT   NOT NULL,
    day           BIGINT NOT NULL,
    index_id      TEXT   NOT NULL DEFAULT '',
    collection_id TEXT   NOT NULL DEFAULT '',
    idx_scan      BIGINT NOT NULL,
    scan_delta    BIGINT,
    size_bytes    BIGINT NOT NULL DEFAULT 0,
    captured_at   BIGINT NOT NULL,
    PRIMARY KEY (index_name, day)
);
CREATE INDEX IF NOT EXISTS idx_uns_index_usage_index ON public.uns_index_usage (index_id, day);

-- 顾问记录：建议、执行过的动作、被删规格（7 天冷却、一键重建）和禁用的规格。
-- kind：create 新建 / drop 删除 / replace 重建 / disable 禁用规格。
-- status：proposed 只建议（advise 模式、超配额、体积或磁盘水位超限）/ applied 已执行 / skipped 验证不过 / failed 执行失败 / reverted 复核不过已撤回。
-- spec_key 是 AutoIndexSpecKey（列、方向、写法），spec 保存完整规格 {fields:[{field,direction,form}]}，删除后可按它重建。
-- index_id 是相关的 index_state 任务；replace 时 detail.replaces 列出被替换的旧任务。
-- expires_at：drop 为冷却截止（Unix 毫秒），disable 为 0（一直有效，启用时删除该行）。
-- 每个集合每个规格最多一条 disable。保留 30 天（disable 行和未过期的冷却行除外）。
CREATE TABLE IF NOT EXISTS public.uns_index_advice (
    id            TEXT   PRIMARY KEY,
    collection_id TEXT   NOT NULL,
    spec_key      TEXT   NOT NULL,
    kind          TEXT   NOT NULL CHECK (kind IN ('create', 'drop', 'replace', 'disable')),
    status        TEXT   NOT NULL CHECK (status IN ('proposed', 'applied', 'skipped', 'failed', 'reverted')),
    index_id      TEXT   NOT NULL DEFAULT '',
    spec          JSONB  NOT NULL,
    detail        JSONB  NOT NULL DEFAULT '{}'::jsonb,
    created_by    BIGINT NOT NULL DEFAULT 0,
    created_at    BIGINT NOT NULL,
    updated_at    BIGINT NOT NULL,
    expires_at    BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_uns_index_advice_spec ON public.uns_index_advice (collection_id, spec_key, kind);
CREATE INDEX IF NOT EXISTS idx_uns_index_advice_created ON public.uns_index_advice (created_at);
CREATE UNIQUE INDEX IF NOT EXISTS ux_uns_index_advice_disable ON public.uns_index_advice (collection_id, spec_key) WHERE kind = 'disable';

-- 顾问在每个租户库的进度，一个 scope 一行：advisor（每 15 分钟一轮）、usage（每天一次使用快照）、
-- drops（detail.day / detail.count：当晚已删数量，每晚最多 100）、takeover（存量普通索引接管完成时间）。
-- 多副本靠 PostgreSQL advisory lock 串行，这里只记时间，决定到没到期。
CREATE TABLE IF NOT EXISTS public.uns_index_advisor_state (
    scope       TEXT   PRIMARY KEY,
    last_run_at BIGINT NOT NULL DEFAULT 0,
    detail      JSONB  NOT NULL DEFAULT '{}'::jsonb,
    updated_at  BIGINT NOT NULL
);
