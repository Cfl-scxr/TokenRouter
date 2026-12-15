#!/usr/bin/env bash
# 网关停机升级的本地三处快照/回退入口（PG 数据目录 + Redis /data + 网关 /app/data）。
#
# 设计边界：
#   * 只操作现有容器与挂载目录，不创建新服务、不修改部署拓扑；
#   * 只使用本机 docker/tar/sha256sum/pg_dump/redis-cli，不访问模型、上游或外网，
#     因此停库、切换和回退都不依赖模型在线；
#   * 快照要求网关已停写并排空；回退要求网关已停止，恢复完成后由操作者验证再放流；
#   * 三处数据（PG/Redis/网关）必须全部提供，缺一处即拒绝执行，避免出现“半套备份”；
#   * 备份目录以 0700 创建，只允许当前持有人读取，脚本不回显数据库角色、密码或库名。
#
# 角色与库：
#   PostgreSQL 逻辑备份在容器内执行，角色与库默认取自容器自身的 POSTGRES_USER /
#   POSTGRES_DB 环境；容器未配置时用 --pg-dump-user / --pg-dump-db 显式给出，
#   两者都只在容器内展开，脚本不记录、不回显角色名或库名。数据目录必须是容器实际挂载到宿主机的
#   路径（bind mount 的 Source，或 `docker volume inspect -f '{{.Mountpoint}}'`
#   的结果），脚本会先与 docker inspect 的挂载清单核对，不一致即中断。
#
# 用法：
#   gateway-state.sh snapshot --bundle DIR \
#       --pg-container NAME --pg-data DIR \
#       --redis-container NAME --redis-data DIR \
#       --app-container NAME --app-data DIR \
#       [--pg-exec-user postgres] [--pg-dump-user ROLE] [--pg-dump-db DB]
#
#   gateway-state.sh verify --bundle DIR
#
#   gateway-state.sh restore --bundle DIR --confirm \
#       --pg-container NAME --pg-data DIR \
#       --redis-container NAME --redis-data DIR \
#       --app-container NAME --app-data DIR \
#       [--pg-exec-user postgres] [--start-app]
#
# 说明：
#   * snapshot 先做容器内 pg_dump 逻辑备份，再停止 PG/Redis，对三个数据目录打
#     tar（同一停写点），逐个核对摘要与文件清单，最后恢复 PG/Redis 运行；任何
#     摘要或清单缺失都会中断，并保留已生成的文件供排查。
#   * restore 先校验 SHA256SUMS 与三处 tar 齐全，再停止 PG/Redis，把现有目录改名
#     为 <path>.pre-restore.<stamp> 后按原属主解包，最后启动 PG/Redis 并等待就绪。
#     任一步失败即退出，旧目录保留，可在本机再次执行或人工恢复（不依赖网络）。
#   * 恢复完成后脚本只报告就绪状态；启动网关、抽样验证和放流由操作者按
#     docs/operations/upgrade_notes.md 的顺序执行。
#   * 以 root 执行，以保留 postgres/redis 数据文件属主。

set -euo pipefail
umask 077

die() { echo "ERROR: $*" >&2; exit 1; }
log() { printf '[%s] %s\n' "$(date -Is)" "$*"; }
need() { command -v "$1" >/dev/null 2>&1 || die "缺少命令: $1"; }

MODE="${1:-}"
[ -n "$MODE" ] || { sed -n '2,55p' "$0"; exit 2; }
shift || true

BUNDLE=""
PG_C=""; PG_DATA=""; PG_EXEC_USER="postgres"; PG_DUMP_USER=""; PG_DUMP_DB=""
REDIS_C=""; REDIS_DATA=""
APP_C=""; APP_DATA=""
START_APP=0; CONFIRM=0

while [ $# -gt 0 ]; do
    case "$1" in
        --bundle) BUNDLE="${2:-}"; shift 2 ;;
        --pg-container) PG_C="${2:-}"; shift 2 ;;
        --pg-data) PG_DATA="${2:-}"; shift 2 ;;
        --pg-exec-user) PG_EXEC_USER="${2:-}"; shift 2 ;;
        --pg-dump-user) PG_DUMP_USER="${2:-}"; shift 2 ;;
        --pg-dump-db) PG_DUMP_DB="${2:-}"; shift 2 ;;
        --redis-container) REDIS_C="${2:-}"; shift 2 ;;
        --redis-data) REDIS_DATA="${2:-}"; shift 2 ;;
        --app-container) APP_C="${2:-}"; shift 2 ;;
        --app-data) APP_DATA="${2:-}"; shift 2 ;;
        --start-app) START_APP=1; shift ;;
        --confirm) CONFIRM=1; shift ;;
        -h|--help) sed -n '2,55p' "$0"; exit 0 ;;
        *) die "未知参数: $1" ;;
    esac
done

need docker; need tar; need sha256sum
[ -n "$BUNDLE" ] || die "必须提供 --bundle"
[ -n "$PG_EXEC_USER" ] || die "--pg-exec-user 不能为空"

require_scope() {
    [ -n "$PG_C" ] && [ -n "$PG_DATA" ] || die "必须同时提供 --pg-container 与 --pg-data"
    [ -n "$REDIS_C" ] && [ -n "$REDIS_DATA" ] || die "必须同时提供 --redis-container 与 --redis-data"
    [ -n "$APP_C" ] && [ -n "$APP_DATA" ] || die "必须同时提供 --app-container 与 --app-data"
    [ -d "$PG_DATA" ] || die "PostgreSQL 数据目录不存在: $PG_DATA"
    [ -d "$REDIS_DATA" ] || die "Redis 数据目录不存在: $REDIS_DATA"
    [ -d "$APP_DATA" ] || die "网关数据目录不存在: $APP_DATA"
}

container_running() {
    local name="$1" state
    state=$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null || echo false)
    [ "$state" = "true" ]
}

# verify_mount 确认给出的宿主机目录就是容器的实际挂载来源，避免把错误的目录
# 打进备份或解包到未挂载的位置。比对使用 realpath，命名卷取其 Mountpoint。
verify_mount() {
    local container="$1" dir="$2" label="$3" src real_dir matched=0
    real_dir=$(realpath -e "$dir")
    while IFS= read -r src; do
        [ -n "$src" ] || continue
        if [ "$(realpath -m "$src")" = "$real_dir" ]; then
            matched=1
            break
        fi
    done < <(docker inspect -f '{{range .Mounts}}{{.Source}}{{"\n"}}{{end}}' "$container")
    [ "$matched" = 1 ] || die "$label 目录 $dir 不是容器 $container 的挂载来源；请用 docker inspect 核对后再执行"
}

verify_all_mounts() {
    verify_mount "$PG_C" "$PG_DATA" "PostgreSQL"
    verify_mount "$REDIS_C" "$REDIS_DATA" "Redis"
    verify_mount "$APP_C" "$APP_DATA" "网关"
}

stop_container() {
    local name="$1"
    if container_running "$name"; then
        log "停止容器 $name"
        docker stop -t 60 "$name" >/dev/null
    else
        log "容器 $name 已停止"
    fi
}

start_container() {
    local name="$1"
    log "启动容器 $name"
    docker start "$name" >/dev/null
}

wait_pg() {
    local i
    for i in $(seq 1 60); do
        if docker exec -u "$PG_EXEC_USER" "$PG_C" sh -c 'pg_isready -q -h 127.0.0.1 -d "${POSTGRES_DB:-postgres}"' >/dev/null 2>&1; then
            log "PostgreSQL 就绪"
            return 0
        fi
        sleep 1
    done
    die "PostgreSQL 未在 60 秒内就绪"
}

wait_redis() {
    local i
    for i in $(seq 1 30); do
        if docker exec "$REDIS_C" redis-cli ping 2>/dev/null | grep -q PONG; then
            log "Redis 就绪"
            return 0
        fi
        sleep 1
    done
    die "Redis 未在 30 秒内就绪"
}

EXPECTED_DUMP="pg-dump.dump"
EXPECTED_TARS="pg-data.tar redis-data.tar app-data.tar"
PG_DUMP_PATH="/tmp/gateway-state.dump"

# dump_database 在容器内执行 pg_dump。角色和库优先取显式参数，其次取容器自身的
# POSTGRES_USER / POSTGRES_DB；两者都只在容器内展开，脚本不记录也不回显其值。
# 容器内固定路径先清掉上一次失败残留，任何失败都中断并清空半成品。
dump_database() {
    local role="$1" database="$2"
    log "逻辑备份数据库（角色与库取自容器环境或显式参数）"
    docker exec "$PG_C" rm -f "$PG_DUMP_PATH" >/dev/null 2>&1 || true
    if ! docker exec -u "$PG_EXEC_USER" "$PG_C" sh -c '
        set -e
        role="${1:-${POSTGRES_USER:-}}"
        db="${2:-${POSTGRES_DB:-}}"
        [ -n "$role" ] || { echo "未提供角色：请在容器配置 POSTGRES_USER 或用 --pg-dump-user 指定" >&2; exit 1; }
        [ -n "$db" ] || { echo "未提供库：请在容器配置 POSTGRES_DB 或用 --pg-dump-db 指定" >&2; exit 1; }
        exec pg_dump -U "$role" -Fc -d "$db" -f "$3"
    ' sh "$role" "$database" "$PG_DUMP_PATH"; then
        docker exec "$PG_C" rm -f "$PG_DUMP_PATH" >/dev/null 2>&1 || true
        die "pg_dump 失败（原因见上方容器输出，脚本不回显角色与库名）"
    fi
    docker cp "$PG_C:$PG_DUMP_PATH" "$BUNDLE/$EXPECTED_DUMP" >/dev/null
    chmod 600 "$BUNDLE/$EXPECTED_DUMP"
    docker exec "$PG_C" rm -f "$PG_DUMP_PATH" >/dev/null 2>&1 || true
}

write_meta() {
    local stopped_at="$1"
    {
        echo "created_at=$(date -Is)"
        echo "write_stop_at=$stopped_at"
        echo "pg_container=$PG_C"
        echo "pg_data=$PG_DATA"
        echo "pg_dump_user_set=$([ -n "$PG_DUMP_USER" ] && echo yes || echo container-default)"
        echo "pg_dump_db_set=$([ -n "$PG_DUMP_DB" ] && echo yes || echo container-default)"
        echo "redis_container=$REDIS_C"
        echo "redis_data=$REDIS_DATA"
        echo "app_container=$APP_C"
        echo "app_data=$APP_DATA"
        if [ -f "$APP_DATA/config.yaml" ]; then
            echo "app_config_sha256=$(sha256sum "$APP_DATA/config.yaml" | awk '{print $1}')"
        fi
    } > "$BUNDLE/meta.txt"
    chmod 600 "$BUNDLE/meta.txt"
}

# write_checksums 按固定清单生成摘要，避免 glob 漏项产生“空摘要却校验通过”。
write_checksums() {
    ( cd "$BUNDLE" && sha256sum "$EXPECTED_DUMP" $EXPECTED_TARS > SHA256SUMS )
    chmod 600 "$BUNDLE/SHA256SUMS"
}

# verify_bundle 校验摘要文件与三处产物齐全，并逐个回读摘要；任何缺失或摘要
# 失败都以非零退出，调用方在快照、校验和回退三处都依赖它。
verify_bundle() {
    local name
    [ -f "$BUNDLE/SHA256SUMS" ] || die "缺少 $BUNDLE/SHA256SUMS"
    [ -s "$BUNDLE/SHA256SUMS" ] || die "$BUNDLE/SHA256SUMS 为空，拒绝继续"
    [ -f "$BUNDLE/$EXPECTED_DUMP" ] || die "备份缺少 $EXPECTED_DUMP"
    for name in $EXPECTED_TARS; do
        [ -f "$BUNDLE/$name" ] || die "备份缺少 $name"
        [ -s "$BUNDLE/$name" ] || die "$name 为空，拒绝继续"
    done
    log "校验备份摘要"
    ( cd "$BUNDLE" && sha256sum -c SHA256SUMS )
}

snapshot() {
    if [ -e "$BUNDLE" ] && [ -n "$(ls -A "$BUNDLE" 2>/dev/null || true)" ]; then
        die "备份目录非空: $BUNDLE"
    fi
    install -d -m 700 "$BUNDLE"
    chmod 700 "$BUNDLE"

    verify_all_mounts
    if container_running "$APP_C"; then
        die "网关容器 $APP_C 仍在运行：请先停止网关写入并确认在途请求排空"
    fi

    local stopped_at
    stopped_at=$(date -Is)

    dump_database "$PG_DUMP_USER" "$PG_DUMP_DB"

    stop_container "$PG_C"
    stop_container "$REDIS_C"

    log "打包 PostgreSQL 数据目录 $PG_DATA"
    tar --numeric-owner -C "$PG_DATA" -cpf "$BUNDLE/pg-data.tar" .
    log "打包 Redis 数据目录 $REDIS_DATA"
    tar --numeric-owner -C "$REDIS_DATA" -cpf "$BUNDLE/redis-data.tar" .
    log "打包网关数据目录 $APP_DATA"
    tar --numeric-owner -C "$APP_DATA" -cpf "$BUNDLE/app-data.tar" .

    write_meta "$stopped_at"
    write_checksums
    verify_bundle

    start_container "$PG_C"; wait_pg
    start_container "$REDIS_C"; wait_redis
    log "快照完成：$BUNDLE（网关保持停写；验证后启动新版本）"
}

restore() {
    [ "$CONFIRM" = "1" ] || die "恢复会替换数据目录，必须显式传 --confirm"
    verify_bundle
    verify_all_mounts
    if container_running "$APP_C"; then
        die "网关容器 $APP_C 仍在运行：请先停止网关（本脚本不替代优雅停写）"
    fi

    stop_container "$PG_C"
    stop_container "$REDIS_C"

    local stamp dir tarfile label
    stamp=$(date +%Y%m%dT%H%M%S)
    for pair in "pg:$PG_DATA:pg-data.tar" "redis:$REDIS_DATA:redis-data.tar" "app:$APP_DATA:app-data.tar"; do
        IFS=: read -r label dir tarfile <<<"$pair"
        [ -f "$BUNDLE/$tarfile" ] || die "备份缺少 $tarfile"
        if [ -e "$dir" ]; then
            log "保留现有 $label 目录为 $dir.pre-restore.$stamp"
            mv "$dir" "$dir.pre-restore.$stamp"
        fi
        mkdir -p "$dir"
        log "解包 $tarfile -> $dir"
        tar --numeric-owner -C "$dir" -xpf "$BUNDLE/$tarfile"
    done

    start_container "$PG_C"; wait_pg
    start_container "$REDIS_C"; wait_redis
    if [ "$START_APP" = "1" ]; then
        start_container "$APP_C"
    fi
    log "恢复完成。请先在本地核对 PG/Redis/配置摘要与业务抽样，再启动网关并放流。"
}

case "$MODE" in
    snapshot) require_scope; snapshot ;;
    verify) verify_bundle ;;
    restore) require_scope; restore ;;
    *) die "未知模式: $MODE（可用: snapshot、verify、restore）" ;;
esac
