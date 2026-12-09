#!/bin/sh

CONFIG_FILE="${HEXGATE_CONFIG:-${CADDY_CONFIG:-/data/config.yaml}}"
CADDYFILE="${CADDY_FILE:-/data/Caddyfile}"
LOG_DIR="${CADDY_LOG_DIR:-/data/log}"
EXAMPLE_CONFIG="/data/config.example.yaml"
FALLBACK_EXAMPLE="/app/config.example.yaml"

echo "=========================================="
echo "  Hexgate 容器启动"
echo "=========================================="

mkdir -p "$(dirname "$CONFIG_FILE")" "$(dirname "$CADDYFILE")" "$LOG_DIR" /strm /media

if [ ! -f "$CONFIG_FILE" ]; then
    if [ -f "$EXAMPLE_CONFIG" ]; then
        echo "📋 未检测到 config.yaml，从 $EXAMPLE_CONFIG 自动复制..."
        cp "$EXAMPLE_CONFIG" "$CONFIG_FILE"
    elif [ -f "$FALLBACK_EXAMPLE" ]; then
        echo "📋 未检测到 config.yaml，从内置模板自动复制..."
        cp "$FALLBACK_EXAMPLE" "$CONFIG_FILE"
    else
        echo "❌ 未找到配置文件模板，无法启动"
        exit 1
    fi
    echo "✅ config.yaml 已创建"
fi

echo "📄 配置文件: $CONFIG_FILE"

if [ "${AUTO_GEN_CADDYFILE}" != "false" ] || [ ! -f "$CADDYFILE" ]; then
    echo "🔧 自动生成 Caddyfile..."
    /usr/local/bin/hexgate-server -generate-caddyfile -config "$CONFIG_FILE" -out "$CADDYFILE" -log-dir "$LOG_DIR" || true
fi

if [ ! -f "$CADDYFILE" ]; then
    echo "⚠️ Caddyfile 生成失败，创建默认 Caddyfile..."
    cat > "$CADDYFILE" << 'EOF'
# 默认 Caddyfile（由系统自动生成）
# 请通过管理面板 http://你的IP:2084 完成配置后重新加载
:2083 {
	respond "Hexgate 服务正在初始化，请前往管理面板完成配置。" 200
}
EOF
    echo "✅ 默认 Caddyfile 已创建: $CADDYFILE"
else
    echo "📄 使用 Caddyfile: $CADDYFILE"
fi

echo "🌐 启动管理后台 API 服务 (端口 2084)..."
# 显式传递 CONFIG_PATH 与 HEXGATE_LOG_FILE，并由 PID 1 转发 SIGTERM/SIGINT 以保障双方优雅退出。
CONFIG_PATH="$CONFIG_FILE" HEXGATE_LOG_FILE="${HEXGATE_LOG_FILE:-${LOG_DIR}/server.log}" /usr/local/bin/hexgate-server &
SERVER_PID=$!
sleep 2

if ! kill -0 "$SERVER_PID" 2>/dev/null; then
    echo "❌ 管理后台 API 服务启动失败"
    wait "$SERVER_PID" || true
    exit 1
fi

echo ""
echo "=========================================="
echo "  🟢 服务已启动"
echo "  管理面板: http://你的IP:2084"
echo "  默认登录: admin / admin123"
echo "=========================================="
echo ""

echo "🚀 启动 Caddy..."
if [ "$1" = "caddy" ] && [ "$2" = "run" ] && [ "$3" = "--config" ] && [ "$4" = "/data/Caddyfile" ] && [ "$CADDYFILE" != "/data/Caddyfile" ]; then
    shift 4
    set -- caddy run --config "$CADDYFILE" "$@"
fi
"$@" &
CADDY_PID=$!

shutdown_services() {
    echo "🛑 收到退出信号，正在优雅关闭 Caddy 与管理服务..."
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
