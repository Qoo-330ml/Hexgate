#!/usr/bin/env bash
set -euo pipefail

# ==============================================================================
# Hexgate Rust (hexgate-rs) 容器入口脚本
# 1:1 对齐 Go 版 entrypoint.sh 运维体验，零 Caddy / 零 FFmpeg，单二进制直起
# ==============================================================================

# 1. 时区配置（对齐 TZ 环境变量）
export TZ="${TZ:-Asia/Shanghai}"
if [ "$(id -u)" -eq 0 ] && [ -f "/usr/share/zoneinfo/${TZ}" ]; then
    ln -snf "/usr/share/zoneinfo/${TZ}" /etc/localtime 2>/dev/null || true
    printf '%s\n' "${TZ}" > /etc/timezone 2>/dev/null || true
fi

# 2. 环境变量默认值与 Go -> Rust 兼容桥接
# 优先级：显式 HEXGATE_CONFIG > 非默认 CONFIG_PATH > 旧版 CADDY_CONFIG > /data/config.yaml
if [ -n "${HEXGATE_CONFIG:-}" ]; then
    CONFIG_PATH="${HEXGATE_CONFIG}"
elif [ -n "${CONFIG_PATH:-}" ] && [ "${CONFIG_PATH}" != "/data/config.yaml" ]; then
    :
elif [ -n "${CADDY_CONFIG:-}" ]; then
    CONFIG_PATH="${CADDY_CONFIG}"
else
    CONFIG_PATH="${CONFIG_PATH:-/data/config.yaml}"
fi

SERVER_PORT="${SERVER_PORT:-2084}"
# 仅在用户显式传入 HEXGATE_PLAYBACK_ADDR 时透传环境变量覆盖 config.yaml 的 system.playback_port；
# 未设置时由 hexgate-rs 按 config.yaml (system.playback_port / server.playback_listen_addr) 或默认 :2083 监听
HEXGATE_PLAYBACK_ADDR_SET=0
if [ "${HEXGATE_PLAYBACK_ADDR+x}" = "x" ]; then
    HEXGATE_PLAYBACK_ADDR_SET=1
fi
HEXGATE_WEB_DIST="${HEXGATE_WEB_DIST:-/app/frontend/dist}"
HEXGATE_LOG_DIR="${HEXGATE_LOG_DIR:-${CADDY_LOG_DIR:-/data/log}}"
HEXGATE_LOG_FILE="${HEXGATE_LOG_FILE:-${HEXGATE_LOG_DIR}/server.log}"

HEXGATE_DATA_DIR="${HEXGATE_DATA_DIR:-$(dirname "${CONFIG_PATH}")}"
HEXGATE_DB="${HEXGATE_DB:-${HEXGATE_DATA_DIR}/hexgate.db}"
HEXGATE_AVATARS_DIR="${HEXGATE_AVATARS_DIR:-${HEXGATE_DATA_DIR}/avatars}"
HEXGATE_PLUGIN_STATE_DIR="${HEXGATE_PLUGIN_STATE_DIR:-${HEXGATE_DATA_DIR}/plugins/state}"

# 若用户仅设置了 Go 风格的 HEXGATE_LOG_LEVEL，自动桥接至 tracing 的 RUST_LOG
if [ -z "${RUST_LOG:-}" ] && [ -n "${HEXGATE_LOG_LEVEL:-}" ]; then
    RUST_LOG="${HEXGATE_LOG_LEVEL}"
else
    RUST_LOG="${RUST_LOG:-info}"
fi

export CONFIG_PATH \
    SERVER_PORT \
    HEXGATE_CONFIG="${CONFIG_PATH}" \
    HEXGATE_DATA_DIR \
    HEXGATE_DB \
    HEXGATE_WEB_DIST \
    HEXGATE_AVATARS_DIR \
    HEXGATE_LOG_DIR \
    HEXGATE_LOG_FILE \
    HEXGATE_PLUGIN_STATE_DIR \
    RUST_LOG
if [ "${HEXGATE_PLAYBACK_ADDR_SET}" -eq 1 ]; then
    export HEXGATE_PLAYBACK_ADDR
fi

HEXGATE_LOG_FILE_LOWER="$(printf '%s' "${HEXGATE_LOG_FILE}" | tr '[:upper:]' '[:lower:]')"
HEXGATE_LOG_FILE_IS_SPECIAL=0
case "${HEXGATE_LOG_FILE_LOWER}" in
    ""|"none"|"off"|"stdout"|"-")
        HEXGATE_LOG_FILE_IS_SPECIAL=1
        ;;
esac

# 3. 自动创建核心持久化目录
mkdir_dirs=(
    "${HEXGATE_DATA_DIR}"
    "$(dirname "${CONFIG_PATH}")"
    "$(dirname "${HEXGATE_DB}")"
    "${HEXGATE_AVATARS_DIR}"
    "${HEXGATE_LOG_DIR}"
    "${HEXGATE_PLUGIN_STATE_DIR}"
)
if [ "${HEXGATE_LOG_FILE_IS_SPECIAL}" -eq 0 ]; then
    mkdir_dirs+=("$(dirname "${HEXGATE_LOG_FILE}")")
fi
mkdir -p "${mkdir_dirs[@]}"

# 挂载点目录尽力创建（非 root 或只读根文件系统时不阻断启动）
mkdir -p /data /strm /media 2>/dev/null || true

# 4. 首次启动自动从模板初始化 config.yaml（与 Go 版一致）
EXAMPLE_CONFIG="/data/config.example.yaml"
FALLBACK_EXAMPLE="/app/config.example.yaml"
if [ ! -f "${CONFIG_PATH}" ]; then
    if [ -f "${EXAMPLE_CONFIG}" ]; then
        echo "◈ Hexgate · 未检测到配置，已从 ${EXAMPLE_CONFIG} 初始化 ${CONFIG_PATH}"
        cp "${EXAMPLE_CONFIG}" "${CONFIG_PATH}"
    elif [ -f "${FALLBACK_EXAMPLE}" ]; then
        echo "◈ Hexgate · 未检测到配置，已从内置模板初始化 ${CONFIG_PATH}"
        cp "${FALLBACK_EXAMPLE}" "${CONFIG_PATH}"
    else
        echo "◈ Hexgate · 未检测到配置文件与模板，将由 hexgate-rs 使用内置默认配置启动"
    fi
fi

# 5. 非 root 权限降权（PUID / PGID）与数据目录权限修复
PUID="${PUID:-0}"
PGID="${PGID:-0}"
CURRENT_UID="$(id -u)"
CURRENT_GID="$(id -g)"
DROP_PRIVS=0
RUN_UID="${CURRENT_UID}"
RUN_GID="${CURRENT_GID}"

if [ "${CURRENT_UID}" -eq 0 ] && { [ "${PUID}" != "0" ] || [ "${PGID}" != "0" ]; }; then
    if ! [[ "${PUID}" =~ ^[0-9]+$ ]] || ! [[ "${PGID}" =~ ^[0-9]+$ ]]; then
        echo "◈ Hexgate · [错误] PUID (${PUID}) 与 PGID (${PGID}) 必须为非负整数" >&2
        exit 1
    fi

    if ! getent group "${PGID}" >/dev/null 2>&1; then
        groupadd -o -g "${PGID}" hexgate 2>/dev/null || true
    fi
    if ! getent passwd "${PUID}" >/dev/null 2>&1; then
        useradd -o -u "${PUID}" -g "${PGID}" -d "${HEXGATE_DATA_DIR}" -s /usr/sbin/nologin -M hexgate 2>/dev/null || true
    fi

    # 仅对 Hexgate 自身数据/头像/日志/状态目录执行递归权限修复，绝不递归 chown /media 或海量 /strm
    fix_dirs=(
        "${HEXGATE_DATA_DIR}"
        "$(dirname "${CONFIG_PATH}")"
        "$(dirname "${HEXGATE_DB}")"
        "${HEXGATE_AVATARS_DIR}"
        "${HEXGATE_LOG_DIR}"
        "${HEXGATE_PLUGIN_STATE_DIR}"
    )
    if [ "${HEXGATE_LOG_FILE_IS_SPECIAL}" -eq 0 ]; then
        fix_dirs+=("$(dirname "${HEXGATE_LOG_FILE}")")
    fi
    if [ "${HEXGATE_DATA_DIR}" != "/data" ]; then
        fix_dirs=("/data" "${fix_dirs[@]}")
    fi

    chown_targets=()
    for d in "${fix_dirs[@]}"; do
        [ -d "${d}" ] || continue
        already_covered=0
        if [ "${#chown_targets[@]}" -gt 0 ]; then
            for existing in "${chown_targets[@]}"; do
                if [ "${d}" = "${existing}" ] || [[ "${d}" == "${existing}/"* ]]; then
                    already_covered=1
                    break
                fi
            done
        fi
        if [ "${already_covered}" -eq 0 ]; then
            chown_targets+=("${d}")
        fi
    done

    if [ "${#chown_targets[@]}" -gt 0 ]; then
        for target in "${chown_targets[@]}"; do
            if ! chown -R "${PUID}:${PGID}" "${target}" 2>/dev/null; then
                echo "◈ Hexgate · [警告] 修复目录权限失败（可能是只读或 SMB/CIFS 挂载）：${target}" >&2
            fi
        done
    fi

    # 对 /strm 仅尝试修正顶层目录属主，避免海量 .strm 文件拖慢容器启动
    if [ -d /strm ]; then
        chown "${PUID}:${PGID}" /strm 2>/dev/null || true
    fi

    export HOME="${HEXGATE_DATA_DIR}"
    DROP_PRIVS=1
    RUN_UID="${PUID}"
    RUN_GID="${PGID}"
fi

# 6. 启动横幅与运行信息
case "${SERVER_PORT}" in
    *:*) SERVER_LISTEN_DISPLAY="${SERVER_PORT}" ;;
    *)   SERVER_LISTEN_DISPLAY=":${SERVER_PORT}" ;;
esac
if [ "${HEXGATE_PLAYBACK_ADDR_SET}" -eq 1 ]; then
    PLAYBACK_LISTEN_DISPLAY="${HEXGATE_PLAYBACK_ADDR:-disabled}"
else
    PLAYBACK_LISTEN_DISPLAY="config system.playback_port (default 0.0.0.0:2083)"
fi
echo "========================================================================"
echo "◈ Hexgate Rust (hexgate-rs)"
echo "  Architecture : Native Axum 302/Emby Proxy, Zero Caddy, Zero FFmpeg"
echo "  Admin/Portal : ${SERVER_LISTEN_DISPLAY} (默认账号 admin / admin123)"
echo "  Playback 302 : ${PLAYBACK_LISTEN_DISPLAY}"
echo "  Config File  : ${CONFIG_PATH}"
echo "  SQLite DB    : ${HEXGATE_DB}"
echo "  Web SPA Dist : ${HEXGATE_WEB_DIST}"
echo "  Avatars Dir  : ${HEXGATE_AVATARS_DIR}"
echo "  Log File     : ${HEXGATE_LOG_FILE} (RUST_LOG=${RUST_LOG})"
echo "  Timezone/ID  : TZ=${TZ} | UID:GID=${RUN_UID}:${RUN_GID}"
echo "========================================================================"

# 7. 默认命令与 exec 启动（确保 PID 1 / tini 将 SIGTERM/SIGINT 无损透传给 hexgate-rs 触发优雅停机）
if [ "$#" -eq 0 ]; then
    set -- /usr/local/bin/hexgate-rs
fi

if [ "${DROP_PRIVS}" -eq 1 ]; then
    exec gosu "${PUID}:${PGID}" "$@"
else
    exec "$@"
fi
