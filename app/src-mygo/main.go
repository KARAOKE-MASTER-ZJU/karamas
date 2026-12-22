// Command karamas 是 KARAM@S 的应用外壳：创建窗口，把前端命令转给投屏核心，并接入各平台能力。
package main

import (
	stdlog "log"

	"github.com/egoist/mygo"

	"karamas/app/src-mygo/logs"
	"karamas/core/config"
	"karamas/core/log"
)

const appName = "KARAM@S"

var logger = log.New("APP")

func main() {
	startup := newStartupTimer()
	if version := mygo.App.Version(); version != "" {
		config.Version = version
	}
	directories := appDirectories()
	mygo.App.SetPath(mygo.PathUserData, directories.data)
	records := logs.Start(directories.logs)
	app := newApp(directories, records, startup)

	mygo.Intercept(encodeErrors)
	mygo.BindAs("App", app)
	mygo.App.OnQuit(func() {
		app.shutdown()
		records.Flush()
	})
	app.watchPlatform()
	mygo.App.WhenReady(func() {
		startup.watch(app.output.OpenMain().Page())
		startup.ready()
	})
	if err := mygo.App.Run(); err != nil {
		stdlog.Fatal(err)
	}
}
