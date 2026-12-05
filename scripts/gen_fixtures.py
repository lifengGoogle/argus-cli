#!/usr/bin/env python3
"""生成 testdata/logs 测试夹具（IMPLEMENTATION-PLAN §5.2，M0/T0.5）。

基线：日志/l.log（64 行，5 段格式）。确定性输出，可重复执行。
用法：python3 -I scripts/gen_fixtures.py  （仓库根目录执行）
"""
import base64
import os
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SRC = os.path.join(ROOT, "日志", "l.log")
OUT = os.path.join(ROOT, "testdata", "logs")


def read_baseline():
    with open(SRC, encoding="utf-8") as f:
        return [l.rstrip("\n") for l in f if l.strip()]


def write(name, lines):
    path = os.path.join(OUT, name)
    with open(path, "w", encoding="utf-8") as f:
        f.write("\n".join(lines) + "\n")
    print(f"{name}: {len(lines)} 行")


def seg(ts, level, device, source, msg):
    return f"{ts} {level} {device} {source} {msg}"


def main():
    os.makedirs(OUT, exist_ok=True)
    baseline = read_baseline()
    write("basic.log", baseline)

    # fatal.log：FATAL 行 + 前后各 5 行上下文
    idx = next(i for i, l in enumerate(baseline) if " FATAL " in l)
    write("fatal.log", baseline[max(0, idx - 5): idx + 6])

    # same_ms.log：同一毫秒 50 条（游标翻页不重不漏 AC-05）
    write("same_ms.log", [
        seg("2026-12-03T10:00:00.000+08:00", "INFO", "dev-east-01", "seq-gen",
            f"row index={i:03d} payload=ok")
        for i in range(50)
    ])

    # longline.log：2MB 单行（超长行不导致整体失败 AC-11）
    blob = base64.b64encode(os.urandom(48)).decode() * 28000  # ~2.0MB
    write("longline.log", [
        seg("2026-12-03T08:00:00.000+08:00", "INFO", "dev-east-01", "bulk-loader", "start"),
        seg("2026-12-03T08:00:01.000+08:00", "INFO", "dev-east-01", "bulk-loader", blob),
        seg("2026-12-03T08:00:02.000+08:00", "INFO", "dev-east-01", "bulk-loader", "end"),
    ])

    # malformed.log：每 3 行 1 行坏（≈33%，超过 max_parse_error_ratio=10% → LOG_FORMAT_UNSUPPORTED AC-12）
    malformed = []
    for i in range(90):
        if i % 3 == 0:
            malformed.append(f"garbage line {i:03d} not a log record")
        else:
            malformed.append(seg(f"2026-12-03T11:{i // 60:02d}:{i % 60:02d}.000+08:00",
                                 "INFO", "dev-east-02", "app", f"normal record {i:03d}"))
    write("malformed.log", malformed)

    # no_match.log：合法但窗口内无关键词命中（空结果 ≠ 格式错配 AC-12）
    write("no_match.log", [
        seg(f"2026-12-03T07:{i:02d}:00.000+08:00", "INFO", "dev-east-03", "printer",
            f"calendar sync job {i} finished cleanly")
        for i in range(15)
    ])

    # trap.log：level 字段级等值匹配 + keyword 作用域回归锁（AC-07，不得删减）
    trap = [
        # message 含 "ERROR" 字样的 INFO 行 —— 不得被 --level ERROR 命中
        seg("2026-12-03T06:00:00.000+08:00", "INFO", "dev-east-01", "metrics",
            "error counter cleared, previous ERROR count=3"),
        seg("2026-12-03T06:01:00.000+08:00", "INFO", "dev-east-01", "metrics",
            "zero ERROR reported in last window"),
        seg("2026-12-03T06:02:00.000+08:00", "INFO", "dev-east-02", "selftest",
            "error injection test completed successfully"),
        # 设备名含关键词 error 的行 —— keyword=message 作用域不得命中
        seg("2026-12-03T06:03:00.000+08:00", "INFO", "dev-error-metrics", "probe",
            "all checks passed"),
        seg("2026-12-03T06:04:00.000+08:00", "WARN", "dev-error-metrics", "probe",
            "latency elevated p99=210ms"),
        # 真 ERROR：message 不含 error 字样 —— 必须命中
        seg("2026-12-03T06:05:00.000+08:00", "ERROR", "dev-east-01", "eth0-driver",
            "link down interface=eth0 carrier=0"),
        seg("2026-12-03T06:05:01.000+08:00", "ERROR", "dev-east-01", "bgp-daemon",
            "neighbor=10.20.1.1 state=Idle reason=interface_down"),
        seg("2026-12-03T06:06:00.000+08:00", "FATAL", "dev-east-02", "power-ctl",
            "dual psu failure detected psu-1=FAULT psu-2=OFFLINE"),
    ]
    write("trap.log", trap)

    # tz.log：同一时刻的多时区表达（时间归一化正确性）
    write("tz.log", [
        seg("2026-12-03T02:00:00.000Z", "INFO", "dev-east-01", "tz-probe", "utc form"),
        seg("2026-12-03T02:00:00.000+00:00", "INFO", "dev-east-01", "tz-probe", "explicit zero offset"),
        seg("2026-12-02T21:00:00.000-05:00", "INFO", "dev-east-01", "tz-probe", "us eastern form"),
        seg("2026-12-03T10:00:00.000+08:00", "INFO", "dev-east-01", "tz-probe", "beijing form"),
    ])

    print("完成。big.log 请按需执行 scripts/gen_big_log.sh（1GB，不入库）")


if __name__ == "__main__":
    sys.exit(main())
