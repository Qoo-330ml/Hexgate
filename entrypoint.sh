#!/bin/sh

CONFIG_FILE="${HEXGATE_CONFIG:-${CADDY_CONFIG:-/data/config.yaml}}"
CADDYFILE="${CADDY_FILE:-/data/Caddyfile}"
LOG_DIR="${CADDY_LOG_DIR:-/data/log}"
EXAMPLE_CONFIG="/data/config.example.yaml"
FALLBACK_EXAMPLE="/app/config.example.yaml"

echo "◈ Hexgate · 容器启动"

mkdir -p "$(dirname "$CONFIG_FILE")" "$(dirname "$CADDYFILE")" "$LOG_DIR" \
    /data/plugins/drivers /data/plugins/sources /data/plugins/downloaders /data/plugins/staging /data/plugins/state \
    /strm /media

if [ ! -f "$CONFIG_FILE" ]; then
    if [ -f "$EXAMPLE_CONFIG" ]; then
        echo "◈ Hexgate · 未检测到配置，已从 $EXAMPLE_CONFIG 初始化 config.yaml"
        cp "$EXAMPLE_CONFIG" "$CONFIG_FILE"
    elif [ -f "$FALLBACK_EXAMPLE" ]; then
        echo "◈ Hexgate · 未检测到配置，已从内置模板初始化 config.yaml"
        cp "$FALLBACK_EXAMPLE" "$CONFIG_FILE"
    else
        echo "◈ Hexgate · [错误] 未找到配置文件模板，无法启动"
        exit 1
    fi
fi

echo "◈ Hexgate · 配置文件：$CONFIG_FILE"

if [ "${AUTO_GEN_CADDYFILE}" != "false" ] || [ ! -f "$CADDYFILE" ]; then
    echo "◈ Hexgate · 生成 Caddyfile..."
    if ! /usr/local/bin/hexgate-server -generate-caddyfile -config "$CONFIG_FILE" -out "$CADDYFILE" -log-dir "$LOG_DIR"; then
        echo "◈ Hexgate · [错误] Caddyfile 生成失败，请检查配置文件：$CONFIG_FILE"
        exit 1
    fi
fi

if [ ! -f "$CADDYFILE" ]; then
    echo "◈ Hexgate · [错误] 未找到 Caddyfile：$CADDYFILE"
    exit 1
fi
echo "◈ Hexgate · 路由配置：$CADDYFILE"

echo "◈ Hexgate · 启动管理后台服务（:2084）..."
# 显式传递 CONFIG_PATH 与 HEXGATE_LOG_FILE，并由 PID 1 转发 SIGTERM/SIGINT 以保障双方优雅退出。
CONFIG_PATH="$CONFIG_FILE" HEXGATE_LOG_FILE="${HEXGATE_LOG_FILE:-${LOG_DIR}/server.log}" /usr/local/bin/hexgate-server &
SERVER_PID=$!
sleep 2

if ! kill -0 "$SERVER_PID" 2>/dev/null; then
    echo "◈ Hexgate · [错误] 管理后台服务启动失败"
    wait "$SERVER_PID" || true
    exit 1
fi

echo "◈ Hexgate · 服务就绪（管理面板 http://你的IP:2084，默认账号 admin / admin123）"
echo "◈ Hexgate · 启动 Caddy 网关..."
if [ "$1" = "caddy" ] && [ "$2" = "run" ] && [ "$3" = "--config" ] && [ "$4" = "/data/Caddyfile" ] && [ "$CADDYFILE" != "/data/Caddyfile" ]; then
    shift 4
    set -- caddy run --config "$CADDYFILE" "$@"
fi
"$@" &
CADDY_PID=$!

shutdown_services() {
    echo "◈ Hexgate · 收到退出信号，正在优雅关闭 Caddy 与管理服务..."
    kill -TERM "$CADDY_PID" "$SERVER_PID" 2>/dev/null || true
    wait "$CADDY_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
    exit 0
}
trap shutdown_services TERM INT

while kill -0 "$SERVER_PID" 2>/dev/null && kill -0 "$CADDY_PID" 2>/dev/null; do
    sleep 1
done

kill -TERM "$CADDY_PID" "$SERVER_PID" 2>/dev/null || true
wait "$CADDY_PID" 2>/dev/null || true
wait "$SERVER_PID" 2>/dev/null || true
exit 1
