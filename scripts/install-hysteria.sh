#!/usr/bin/env bash
# ============================================================
# Hysteria2 独立安装适配器 (install-hysteria.sh)
# ============================================================
# 核心实现是 `trojan hysteria apply/remove/...`（Go 唯一引擎）。
# 本脚本只负责从 config.conf 解析 hy2_* 参数并转发，不维护第二套下载/配置/systemd 逻辑。
#
# 用法:
#   sudo bash install-hysteria.sh --config=config.conf apply
#   sudo bash install-hysteria.sh --config=config.conf remove
#   sudo bash install-hysteria.sh --config=config.conf status
#   sudo bash install-hysteria.sh --config=config.conf start|stop|restart
# ============================================================

set -euo pipefail

CONFIG_FILE="config.conf"
DEPLOY_DIR="/mnt/trojan-go"
TROJAN_BIN="${DEPLOY_DIR}/bin/trojan"
ACTION="apply"

usage() {
    cat <<EOF
用法: sudo bash install-hysteria.sh --config=<config.conf> [apply|remove|status|start|stop|restart]

从 config.conf 读取 hy2_* 参数，调用 trojan hysteria 子命令管理 Hysteria2。
EOF
}

for arg in "$@"; do
    case "$arg" in
        --config=*) CONFIG_FILE="${arg#*=}" ;;
        apply|remove|status|start|stop|restart) ACTION="$arg" ;;
        -h|--help) usage; exit 0 ;;
    esac
done

if [[ ! -f "$CONFIG_FILE" ]]; then
    echo "配置文件不存在: $CONFIG_FILE" >&2
    exit 1
fi

# 从 config.conf 读取 key=value（不存在则用默认值）
get_conf() {
    local key="$1" default="$2" val
    val=$(grep -E "^${key}=" "$CONFIG_FILE" | head -1 | cut -d= -f2- | xargs 2>/dev/null || true)
    echo "${val:-$default}"
}

HY2_PORT=$(get_conf hy2_port 443)
HY2_UP=$(get_conf hy2_up_mbps 100)
HY2_DOWN=$(get_conf hy2_down_mbps 500)
HY2_MASQUERADE=$(get_conf hy2_masquerade "https://www.bilibili.com")

CERT_PATH="${DEPLOY_DIR}/certs/fullchain.crt"
KEY_PATH="${DEPLOY_DIR}/certs/private.key"

if [[ ! -x "$TROJAN_BIN" ]]; then
    echo "trojan 可执行文件不存在: $TROJAN_BIN（请先部署 trojan-go）" >&2
    exit 1
fi

case "$ACTION" in
    apply)
        if [[ ! -f "$CERT_PATH" || ! -f "$KEY_PATH" ]]; then
            echo "证书不存在: $CERT_PATH / $KEY_PATH" >&2
            exit 1
        fi
        exec "$TROJAN_BIN" hysteria apply \
            --listen "$HY2_PORT" \
            --cert "$CERT_PATH" \
            --key "$KEY_PATH" \
            --up "$HY2_UP" \
            --down "$HY2_DOWN" \
            --masquerade "$HY2_MASQUERADE" \
            --deploy-path "$DEPLOY_DIR"
        ;;
    remove)
        exec "$TROJAN_BIN" hysteria remove
        ;;
    status)
        exec "$TROJAN_BIN" hysteria status
        ;;
    start|stop|restart)
        exec "$TROJAN_BIN" hysteria "$ACTION"
        ;;
    *)
        usage
        exit 1
        ;;
esac
