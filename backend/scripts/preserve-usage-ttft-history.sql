-- 迁移 298 前的首 token 延迟历史保留脚本。
--
-- 背景：298_unify_usage_performance.sql 会删除 usage_logs.first_token_ms 并新增
-- timings JSONB，且不回填历史值；旧值只存在于该列中，迁移后无法恢复。
-- 本脚本在迁移前把非空历史值按 usage_logs.id 原样复制到独立表
-- public.wukong_usage_ttft_history，迁移后仍可按 id 只读关联查询。
--
-- 表结构（固定，不随上游迁移变化）：
--   usage_log_id bigint PRIMARY KEY   -- 对应 public.usage_logs.id，不设外键
--   first_token_ms integer NOT NULL   -- 仅保存非空历史值，0 也属于有效记录
--
-- 执行前提：
--   1. 已停止网关写入并确认在途请求排空；
--   2. 已完成并验证 PostgreSQL 备份；
--   3. usage_logs.first_token_ms 仍存在（即尚未执行迁移 298）。
--
-- 语义与中断：
--   * 整个脚本单事务执行；任一步失败即整体回滚，不留下半成品。
--   * 已存在的历史表逐行比对；任何行与 usage_logs 当前值不一致（含表中有行而
--     源值为 NULL、源行已不存在）都会抛错中断，绝不覆盖。
--   * 重复执行安全：只补齐缺失行，已有相同值不变。
--   * 结束时输出 preserved_rows 与 preserved_digest，供迁移后复核。
--
-- 回退：本表独立于应用与迁移，不影响旧程序；回退旧版本按通用规则恢复升级前
-- 数据库备份即可。仅在确认不再需要历史值时手工
-- DROP TABLE public.wukong_usage_ttft_history。

\set ON_ERROR_STOP on
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '10min';

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public' AND table_name = 'usage_logs' AND column_name = 'first_token_ms'
    ) THEN
        RAISE EXCEPTION 'usage_logs.first_token_ms 不存在：本脚本只能在迁移 298 之前执行';
    END IF;
END $$;

CREATE TABLE IF NOT EXISTS public.wukong_usage_ttft_history (
    usage_log_id bigint PRIMARY KEY,
    first_token_ms integer NOT NULL
);

-- 结构必须精确匹配，避免历史遗留表或手工改表造成错配。
DO $$
DECLARE
    col_count integer;
    pk_count integer;
BEGIN
    SELECT count(*) INTO col_count
    FROM information_schema.columns
    WHERE table_schema = 'public' AND table_name = 'wukong_usage_ttft_history';
    IF col_count <> 2
       OR NOT EXISTS (
           SELECT 1 FROM information_schema.columns
           WHERE table_schema = 'public' AND table_name = 'wukong_usage_ttft_history'
             AND column_name = 'usage_log_id' AND data_type = 'bigint' AND is_nullable = 'NO'
       )
       OR NOT EXISTS (
           SELECT 1 FROM information_schema.columns
           WHERE table_schema = 'public' AND table_name = 'wukong_usage_ttft_history'
             AND column_name = 'first_token_ms' AND data_type = 'integer' AND is_nullable = 'NO'
       )
    THEN
        RAISE EXCEPTION 'wukong_usage_ttft_history 结构不符：期望 (usage_log_id bigint NOT NULL, first_token_ms integer NOT NULL)';
    END IF;
    SELECT count(*) INTO pk_count
    FROM pg_constraint
    WHERE conrelid = 'public.wukong_usage_ttft_history'::regclass AND contype = 'p';
    IF pk_count <> 1 THEN
        RAISE EXCEPTION 'wukong_usage_ttft_history 缺少主键';
    END IF;
END $$;

-- 冲突检查必须在写入前完成：任何已存在但不一致的记录都中断。
DO $$
DECLARE
    conflicts bigint;
BEGIN
    SELECT count(*) INTO conflicts
    FROM public.wukong_usage_ttft_history h
    LEFT JOIN public.usage_logs u ON u.id = h.usage_log_id
    WHERE u.id IS NULL OR u.first_token_ms IS DISTINCT FROM h.first_token_ms;
    IF conflicts > 0 THEN
        RAISE EXCEPTION '历史保留冲突：% 行与 usage_logs 当前值不一致，未写入任何数据', conflicts;
    END IF;
END $$;

INSERT INTO public.wukong_usage_ttft_history (usage_log_id, first_token_ms)
SELECT id, first_token_ms
FROM public.usage_logs
WHERE first_token_ms IS NOT NULL
ON CONFLICT (usage_log_id) DO NOTHING;

-- 逐项双向核对：源非空行必须全部有同值记录，保留表不得多出任何行。
DO $$
DECLARE
    live_rows bigint;
    kept_rows bigint;
    missing bigint;
    extra bigint;
BEGIN
    SELECT count(*) INTO live_rows FROM public.usage_logs WHERE first_token_ms IS NOT NULL;
    SELECT count(*) INTO kept_rows FROM public.wukong_usage_ttft_history;
    SELECT count(*) INTO missing
    FROM public.usage_logs u
    WHERE u.first_token_ms IS NOT NULL
      AND NOT EXISTS (
          SELECT 1 FROM public.wukong_usage_ttft_history h
          WHERE h.usage_log_id = u.id AND h.first_token_ms = u.first_token_ms
      );
    SELECT count(*) INTO extra
    FROM public.wukong_usage_ttft_history h
    WHERE NOT EXISTS (
        SELECT 1 FROM public.usage_logs u
        WHERE u.id = h.usage_log_id AND u.first_token_ms IS NOT NULL AND u.first_token_ms = h.first_token_ms
    );
    IF live_rows <> kept_rows OR missing <> 0 OR extra <> 0 THEN
        RAISE EXCEPTION '双向核对失败：live=%, kept=%, missing=%, extra=%', live_rows, kept_rows, missing, extra;
    END IF;
END $$;

SELECT count(*) AS preserved_rows,
       encode(sha256(convert_to(coalesce(string_agg(usage_log_id::text || ':' || first_token_ms::text, ',' ORDER BY usage_log_id), ''), 'UTF8')), 'hex') AS preserved_digest
FROM public.wukong_usage_ttft_history;

COMMIT;
