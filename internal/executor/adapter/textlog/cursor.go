package textlog

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
)

// cursor 是续读游标（ADR-5 + 二期 §6.1 代际校验）。
// opaque 对外；o 是"最后返回行的行尾偏移"，续读从该偏移继续，天然无重无漏。
// S/M 为文件 size + mtime 代际指纹：日志轮转产生同名新文件时，续读校验失败并要求重新查询
// （老游标缺 S/M 时跳过校验，向后兼容）。
type cursor struct {
	F string `json:"f"` // 文件基名
	O int64  `json:"o"` // 字节偏移
	S int64  `json:"s,omitempty"` // 文件 size（代际指纹）
	M int64  `json:"m,omitempty"` // mtime unix 秒（代际指纹）
	T string `json:"t"`           // 最后返回行归一化 ts
	L int64  `json:"l"`           // 最后返回行行号
}

func encodeCursor(c cursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string) (cursor, error) {
	var c cursor
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return c, fmt.Errorf("cursor 格式非法")
	}
	if err := json.Unmarshal(raw, &c); err != nil || c.F == "" || c.O < 0 {
		return c, fmt.Errorf("cursor 内容非法")
	}
	return c, nil
}
