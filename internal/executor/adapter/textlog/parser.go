// Package textlog 实现形态 A（文本日志）的安全只读适配器（ADR-7）。
// 行契约固定 5 段：`<ts> <LEVEL> <device> <source> <message...>`；
// 匹配一律纯子串/字段比较，禁止 regexp（§4.3）。
package textlog

import (
	"time"
)

// CST 是输出归一化时区（北京时间）。
var CST = time.FixedZone("CST", 8*3600)

// levels 与 rank（--min-level 阈值语义用，B12）。
var levels = map[string]int{"DEBUG": 0, "INFO": 1, "WARN": 2, "ERROR": 3, "FATAL": 4}

// Entry 是解析后的单条日志。
type Entry struct {
	TS      time.Time
	TSNorm  string // 归一化 +08:00 输出
	Level   string
	Device  string
	Source  string
	Message string
}

// Parse 按 ADR-7 固定 5 段解析一行。任何一段不满足契约即失败（计入 parse_errors）。
func Parse(line string) (*Entry, bool) {
	// SplitN(5)：message 可含空格，前 4 段不得含空格。
	var ts, level, device, source, msg string
	rest := line
	for i := 0; i < 4; i++ {
		idx := -1
		for j := 0; j < len(rest); j++ {
			if rest[j] == ' ' {
				idx = j
				break
			}
		}
		if idx < 0 {
			return nil, false
		}
		switch i {
		case 0:
			ts = rest[:idx]
		case 1:
			level = rest[:idx]
		case 2:
			device = rest[:idx]
		case 3:
			source = rest[:idx]
		}
		rest = rest[idx+1:]
	}
	msg = rest

	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return nil, false
	}
	if _, ok := levels[level]; !ok {
		return nil, false
	}
	if device == "" || source == "" {
		return nil, false
	}
	return &Entry{
		TS:      t,
		TSNorm:  t.In(CST).Format("2006-01-02T15:04:05.000Z07:00"),
		Level:   level,
		Device:  device,
		Source:  source,
		Message: msg,
	}, true
}

// LevelRank 返回级别序（未知级别为 -1）。
func LevelRank(l string) int { return levels[l] }
