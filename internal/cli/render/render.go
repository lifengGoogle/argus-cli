// Package render 是 CLI stdout 的唯一写入出口（§4.3 E6 / T1.5 / AC-15）。
// 任何非 pretty 输出严格为单行紧凑 JSON，无前缀、无进度条、无尾部多余空行。
package render

import (
	"encoding/json"
	"io"
	"os"
)

// WriteJSON 向 w 写入 JSON；pretty=false 时保证单行紧凑输出。
func WriteJSON(w io.Writer, v any, pretty bool) error {
	if w == nil {
		w = os.Stdout
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if pretty {
		enc.SetIndent("", "  ")
	}
	return enc.Encode(v)
}
