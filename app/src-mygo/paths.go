package main

import (
	"os"
	"path/filepath"
	"runtime"

	"github.com/egoist/mygo"
)

// identifier 沿用已发布版本的目录名，升级后继续使用原有的登录会话和日志。
const identifier = "zju.idol.karamas"

type directories struct{ data, cache, logs string }

func appDirectories() directories {
	name := identifier
	// 开发版与安装版分开保存数据。
	if mygo.IsDev() {
		name += ".dev"
	}
	config, _ := os.UserConfigDir()
	cache, _ := os.UserCacheDir()
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "android":
		// 应用数据目录下的 no_backup 不参与系统备份，登录凭据放在这里；日志沿用原来的位置。
		root := filepath.Dir(config)
		return directories{
			data:  filepath.Join(root, "no_backup"),
			cache: cache,
			logs:  filepath.Join(root, "logs"),
		}
	case "darwin":
		return directories{
			data:  filepath.Join(config, name),
			cache: filepath.Join(cache, name),
			logs:  filepath.Join(home, "Library", "Logs", name),
		}
	case "windows":
		return directories{
			data:  filepath.Join(config, name),
			cache: filepath.Join(cache, name),
			logs:  filepath.Join(cache, name, "logs"),
		}
	default:
		data := os.Getenv("XDG_DATA_HOME")
		if data == "" {
			data = filepath.Join(home, ".local", "share")
		}
		return directories{
			data:  filepath.Join(data, name),
			cache: filepath.Join(cache, name),
			logs:  filepath.Join(data, name, "logs"),
		}
	}
}
