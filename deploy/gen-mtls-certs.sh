#!/usr/bin/env bash
# 签发边界 2（Gateway ↔ Executor）内网私有 mTLS 证书（PRE-5 / 生产接入企业 CA 前的标准模板）。
# 用法：./deploy/gen-mtls-certs.sh <输出目录> [executor_ip，默认 127.0.0.1]
set -euo pipefail

OUT_DIR="${1:?用法: $0 <out_dir> [executor_ip]}"
EXEC_IP="${2:-127.0.0.1}"
DAYS_CA=3650
DAYS_LEAF=365

mkdir -p "$OUT_DIR"
chmod 700 "$OUT_DIR"

# 1. 内部私有 CA
openssl genrsa -out "$OUT_DIR/ca.key" 4096 2>/dev/null
openssl req -x509 -new -nodes -key "$OUT_DIR/ca.key" -sha256 -days "$DAYS_CA" \
  -subj "/CN=argus-cli-internal-ca" -out "$OUT_DIR/ca.crt"

# 2. argus-executor 服务端证书（含 IP SAN，匹配边界 2 校验）
openssl genrsa -out "$OUT_DIR/executor.key" 2048 2>/dev/null
openssl req -new -key "$OUT_DIR/executor.key" \
  -subj "/CN=argus-executor" -out "$OUT_DIR/executor.csr"
cat > "$OUT_DIR/executor.ext" <<EOF
basicConstraints=CA:FALSE
keyUsage=digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=IP:${EXEC_IP},DNS:localhost
EOF
openssl x509 -req -in "$OUT_DIR/executor.csr" -CA "$OUT_DIR/ca.crt" -CAkey "$OUT_DIR/ca.key" \
  -CAcreateserial -out "$OUT_DIR/executor.crt" -days "$DAYS_LEAF" -sha256 -extfile "$OUT_DIR/executor.ext" 2>/dev/null

# 3. argus-gateway 客户端证书（CN 严格等于 argus-gateway，executor 白名单校验）
openssl genrsa -out "$OUT_DIR/gateway-client.key" 2048 2>/dev/null
openssl req -new -key "$OUT_DIR/gateway-client.key" \
  -subj "/CN=argus-gateway" -out "$OUT_DIR/gateway-client.csr"
cat > "$OUT_DIR/gateway-client.ext" <<EOF
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=clientAuth
EOF
openssl x509 -req -in "$OUT_DIR/gateway-client.csr" -CA "$OUT_DIR/ca.crt" -CAkey "$OUT_DIR/ca.key" \
  -CAcreateserial -out "$OUT_DIR/gateway-client.crt" -days "$DAYS_LEAF" -sha256 -extfile "$OUT_DIR/gateway-client.ext" 2>/dev/null

rm -f "$OUT_DIR"/*.csr "$OUT_DIR"/*.ext "$OUT_DIR"/*.srl
chmod 600 "$OUT_DIR"/*.key
chmod 644 "$OUT_DIR"/*.crt
echo "mTLS 证书已生成至 ${OUT_DIR}（SAN IP=${EXEC_IP}, Client CN=argus-gateway）"
