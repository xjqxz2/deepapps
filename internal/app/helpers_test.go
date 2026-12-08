package app

import (
	"errors"
	"os"

	"deepapps/internal/event"
)

// isErr 是 errors.Is 的短别名，让断言行更短更易读。
func isErr(err, target error) bool { return errors.Is(err, target) }

// listDirs 列出目录下的子目录名（源码目录里只会有 r1、r2… 与临时目录）。
func listDirs(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// 编译期引用，确保 event 包在测试里被显式使用（避免 import 被误删后逻辑漂移）。
var _ = event.ReasonTTLExpired
