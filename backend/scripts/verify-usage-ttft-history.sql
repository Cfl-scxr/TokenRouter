-- 迁移 298 后的历史首 token 延迟复核脚本。
--
-- 用法：
--   psql -v ON_ERROR_STOP=1 \
--        -v expected_rows='<迁移前输出的 preserved_rows>' \
--        -v expected_digest='<迁移前输出的 preserved_digest>' \
--        -v allow_stale=0 \
--        -f backend/scripts/verify-usage-ttft-history.sql
--
-- 校验项：
--   1. usage_logs.timings 已存在、first_token_ms 已删除（迁移 298 已生效）；
--   2. 保留表行数与摘要和迁移前完全一致；
--   3. 保留表每一行仍能按 id 关联到 usage_logs。
--
-- 说明：用量明细会按 usage.retention.logs_days 清理，保留表不随行删除联动；
-- 清理后残留行数通过 stale_rows 报告。切换验收时应为 0；日常巡检可传
-- -v allow_stale=1 只报告不中断。

\set ON_ERROR_STOP on
\if :{?expected_rows}
\else
    \echo '缺少 -v expected_rows'
    \quit 3
\endif
\if :{?expected_digest}
\else
    \echo '缺少 -v expected_digest'
    \quit 3
\endif
\if :{?allow_stale}
\else
    \set allow_stale 0
\endif

BEGIN;
CREATE TEMP TABLE ttft_expect (
    expected_rows bigint NOT NULL,
    expected_digest text NOT NULL,
    allow_stale boolean NOT NULL
);
INSERT INTO ttft_expect VALUES (:'expected_rows'::bigint, :'expected_digest'::text, :'allow_stale'::boolean);

DO $$
DECLARE
    actual_rows bigint;
    actual_digest text;
    stale_rows bigint;
    expected ttft_expect%ROWTYPE;
BEGIN
    SELECT * INTO expected FROM ttft_expect;
    IF NOT EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public' AND table_name = 'usage_logs' AND column_name = 'timings'
    ) THEN
        RAISE EXCEPTION 'usage_logs.timings 不存在：迁移 298 尚未执行';
    END IF;
    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public' AND table_name = 'usage_logs' AND column_name = 'first_token_ms'
    ) THEN
        RAISE EXCEPTION 'usage_logs.first_token_ms 仍存在：迁移 298 尚未执行';
    END IF;
    SELECT count(*) INTO actual_rows FROM public.wukong_usage_ttft_history;
    SELECT encode(sha256(convert_to(coalesce(string_agg(usage_log_id::text || ':' || first_token_ms::text, ',' ORDER BY usage_log_id), ''), 'UTF8')), 'hex')
    INTO actual_digest
    FROM public.wukong_usage_ttft_history;
    IF actual_rows <> expected.expected_rows OR actual_digest <> expected.expected_digest THEN
        RAISE EXCEPTION '保留表复核失败：rows % <> %, digest % <> %',
            actual_rows, expected.expected_rows, actual_digest, expected.expected_digest;
    END IF;
    SELECT count(*) INTO stale_rows
    FROM public.wukong_usage_ttft_history h
    WHERE NOT EXISTS (SELECT 1 FROM public.usage_logs u WHERE u.id = h.usage_log_id);
    RAISE NOTICE 'preserved_rows=%, preserved_digest=%, stale_rows=%', actual_rows, actual_digest, stale_rows;
    IF stale_rows > 0 AND NOT expected.allow_stale THEN
        RAISE EXCEPTION '保留表有 % 行已无对应 usage_logs 记录；如为保留策略清理后的巡检，加 -v allow_stale=1', stale_rows;
    END IF;
END $$;
ROLLBACK;
