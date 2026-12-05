package main

import (
	"os"

	"argus/internal/cli"
)

// 退出码单点出口（§4.3：internal/** 禁止 os.Exit）。
func main() {
	os.Exit(cli.Run(os.Args[1:]))
}
