-- 通用聚合排序使用 ICU 的非确定性比较。没有 ICU 的库保留原有查询能力，
-- 按 unicode-en-US 显式排序时由编译器报告依赖不可用。
DO $query_collation$
BEGIN
    IF current_setting('server_encoding') = 'UTF8' THEN
        CREATE COLLATION IF NOT EXISTS public.tier0_unicode_en_us (
            provider = icu,
            locale = 'en-US',
            deterministic = false
        );
    END IF;
EXCEPTION
    WHEN feature_not_supported THEN
        -- 不带 ICU 的 PostgreSQL 也可能登记 unicode 排序规则占位符。
        NULL;
END;
$query_collation$;
