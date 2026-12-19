package main

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// loadDotEnv 讀取目前資料夾的 .env，只設定還沒有值的變數（已設定的環境變數優先）。
// 必須在定義旗標之前呼叫：旗標的預設值是在定義當下讀 os.Getenv。
func loadDotEnv(name string) {
	f, err := os.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "gogo: 無法讀取 %s：%v\n", name, err)
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			fmt.Fprintf(os.Stderr, "gogo: %s 第 %d 行不是 KEY=VALUE，略過\n", name, n)
			continue
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
			val = val[1 : len(val)-1]
		}
		if _, set := os.LookupEnv(key); !set {
			_ = os.Setenv(key, val) // 只有 key 含 "=" 或 NUL 才會失敗，上面已排除前者
		}
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "gogo: 讀取 %s：%v\n", name, err)
	}
}
