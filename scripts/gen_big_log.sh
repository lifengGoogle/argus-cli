#!/usr/bin/env bash
# 合成 big.log（AC-16 字节预算 / §6.3 性能）。默认 1GB，SIZE_GB=5 可放大。
# 输出不入库（.gitignore 已排除 testdata/logs/big.log）。
set -euo pipefail
OUT=${1:-testdata/logs/big.log}
SIZE_GB=${SIZE_GB:-1}
python3 -I - "$OUT" "$SIZE_GB" <<'PY'
import sys
out_path, gb = sys.argv[1], float(sys.argv[2])
target = int(gb * 1024 ** 3)
avg_line = 128  # 与真实设备日志量级相当
total = target // avg_line
written = 0
with open(out_path, "w", encoding="utf-8") as f:
    day = 1
    for i in range(total):
        if i and i % (total // 3 or 1) == 0 and day < 3:
            day += 1
        h, m, s = (i // 3600) % 24, (i // 60) % 60, i % 60
        level = ("DEBUG", "INFO", "INFO", "INFO", "WARN", "INFO", "ERROR", "INFO")[i % 8]
        line = (f"2026-12-0{day}T{h:02d}:{m:02d}:{s:02d}.000+08:00 {level} dev-east-{(i % 3) + 1:02d} "
                f"gen-src seq={i} payload=padding-padding-padding-padding-padding\n")
        written += len(line.encode())
        f.write(line)
print(f"{out_path}: {total} 行, {written / 1024 ** 3:.2f} GB")
PY
