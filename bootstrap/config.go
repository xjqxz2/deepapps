package bootstrap

import (
	"os"

	"deepapps/internal/config"
)

// loadConfig 加载配置。
//
// 配置目录查找顺序：DEEPAPPS_CONFIG_DIR → ./configs。
// 文件不存在时只走默认值 + 环境变量（容器里通常就是这种形态），
// 但 app.api_key 必须存在，否则 Validate 会直接拒绝启动。
func loadConfig() (*config.Config, error) {
	dir := os.Getenv("DEEPAPPS_CONFIG_DIR")
	if dir == "" {
		dir = "configs"
	}
	return config.Load(dir)
}
