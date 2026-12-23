# 投屏核心开发指南

`core/` 是 KARAM@S 的投屏核心，使用 Go 编写，负责同步点歌台歌单、解析和代理媒体，并控制 DLNA 设备、小电视和本机播放器。核心不依赖应用框架，由 `app/src-mygo/` 中的外壳调用。

本文介绍核心的代码结构、运行流程和开发约定。环境准备、应用调试和打包见[开发说明](../DEVELOP.md)，前端与外壳见[应用层架构](../app/DEVELOP.md)。下文命令均在仓库根目录执行。

## 代码结构

```text
core/
├── engine/           # 主入口，管理投屏会话，协调歌单、投屏器和媒体服务
├── playlist/         # 歌单同步、切歌请求和网页遥控连接
├── cast/             # 投屏器接口，以及共用的计时、重试和格式回退
│   ├── dlna/         # DLNA 设备发现与控制
│   ├── bilibili/     # 小电视设备列表、投屏控制和状态回传
│   └── local/        # 本机播放器控制
├── sources/          # 识别歌曲地址，解析 A 站、YouTube、直播网页和通用链接
├── bilibili/         # 哔哩哔哩视频信息、取源和扫码登录
├── media/
│   ├── session/      # 当前歌曲的媒体会话：取源、准备、预取和失效
│   ├── server/       # 向播放端提供媒体的 HTTP 服务
│   ├── cache/        # 上游媒体的分块缓存
│   ├── virtualfile/  # 将多个上游文件映射为单个可定位的文件
│   ├── mp4/          # MP4 索引、音视频合并、声音偏移和 CENC 解密
│   ├── hls/          # HLS 清单生成、改写和分片读取
│   └── live/         # HLS 直播代理和 DASH 直播转换
├── diagnostics/      # DLNA 设备诊断
├── model/            # 清晰度、取源方式和选档规则
├── settings/         # 投屏期间可修改的 DLNA 选项
├── upstream/         # 访问互联网的 HTTP 客户端和媒体范围读取
├── lan/              # 局域网连接和系统网络信息
├── parallel/         # 可取消的并发执行和互斥锁
├── xmltree/          # 设备 XML 解析
├── config/           # 共用的网络超时和应用版本
└── log/              # 日志记录
```

各包的导出接口可以通过 `go doc` 查看：

```sh
go doc ./core/engine
go doc ./core/cast Caster
```

### 依赖关系

下图列出主要的依赖方向，省略了各层共用的基础包。

```mermaid
flowchart TD
    shell["app/src-mygo"] --> engine
    shell --> diagnostics
    engine --> playlist
    engine --> bilicast["cast/bilibili"]
    engine --> players["cast/dlna、cast/local"]
    players --> server["media/server"]
    diagnostics --> server
    server --> session["media/session"]
    session --> sources
    session --> formats["media/mp4、hls、live、cache"]
    sources --> bilibili
    sources --> formats
    bilicast --> bilibili
```

新增代码时遵守以下规则：

- `core/` 不引用 MyGO 和 `app/` 中的包。窗口、系统权限和数据目录等平台能力由外壳提供。
- `media/` 不引用 `engine` 和 `cast`，媒体处理与投屏方式相互独立。
- `model`、`parallel`、`log`、`config` 和 `xmltree` 是基础包，不引用其他核心包。

## 接入核心

核心的主入口是 `engine.Controller`，定义在 `core/engine/controller.go` 中。`core/` 没有集中导出接口的文件，外壳按功能直接引用各个包：

| 功能                                     | 包              | 主要接口                                                             |
| ---------------------------------------- | --------------- | -------------------------------------------------------------------- |
| 启动和停止投屏                           | `engine`        | `NewController`、`Controller`                                        |
| 播放控制和状态查询                       | `engine`        | `Engine`，通过 `Controller.Current` 获取                             |
| 搜索 DLNA 设备                           | `cast/dlna`     | `Discover`、`DeviceFromURL`                                          |
| 查询小电视设备                           | `cast/bilibili` | `Devices`                                                            |
| 哔哩哔哩扫码登录、小电视清晰度和视频封面 | `bilibili`      | `Login`、`Qualities`、`Cover`                                        |
| 请求点歌台接口                           | `playlist`      | `Do`                                                                 |
| DLNA 设备诊断                            | `diagnostics`   | `NewTester`、`DescribeDevice`、`DescribeService`、`Query`、`Latency` |

### 初始化

外壳通过以下接口提供运行环境：

| 接口                  | 用途                                                                        | 调用时机           |
| --------------------- | --------------------------------------------------------------------------- | ------------------ |
| `log.SetSink`         | 接管日志。未设置时输出到标准错误                                            | 启动时             |
| `config.Version`      | 设置应用版本，用于点歌台请求的 User-Agent                                   | 启动时             |
| `cache.SetRoot`       | 设置媒体缓存目录。Android 必须设置，其他平台未设置时使用系统临时目录        | 首次准备媒体前     |
| `bilibili.SetSession` | 设置哔哩哔哩登录会话。核心只在内存中使用，持久化由外壳负责                  | 登录状态变化时     |
| `lan.Update`          | 报告系统网络信息，使设备连接和联网请求使用各自的网络。只有 Android 需要调用 | 系统网络状态变化时 |

### 管理投屏会话

`engine.Controller` 同一时间只保留一个投屏会话：

- `StartDLNA`、`StartBilibili` 和 `StartLocal` 结束当前会话，再建立新会话。
- `Current` 返回当前会话的 `Engine`，尚未连接时返回 `ErrNotConnected`。
- `Stop` 断开会话并释放媒体服务。应用退出时使用 `Abandon`，它不等待正在进行的启动。

播放控制和状态查询由 `Engine` 提供。`Engine.State` 只读取内存中的状态，不访问设备，可以定时调用。

本机播放时，核心通过 `StartLocal` 的 `send` 参数向播放器发送命令，外壳通过 `Engine.ReportLocal` 回传命令确认和播放进度。

## 运行流程

### 歌单同步与起播

```mermaid
sequenceDiagram
    participant Room as 点歌台
    participant Playlist as playlist
    participant Engine as engine
    participant Caster as 投屏器
    participant Player as 播放端

    Room-->>Playlist: WebSocket 歌单通知
    opt 通知没有可用摘要，或到达定时核对时间
        Playlist->>Room: HTTP 拉取歌单
        Room-->>Playlist: 当前歌曲和队列
    end
    opt 当前歌曲发生变化
        Playlist->>Engine: 通知换歌
        Engine->>Caster: PlaySong
        Caster->>Player: 准备媒体后发送播放命令
        Player-->>Caster: 命令结果
        Caster-->>Engine: 起播结果
        Engine->>Engine: 核对播放版本，确认起播
    end
```

歌单通知、定时核对和手动刷新使用同一套换歌规则。新的播放请求会取消正在进行的起播。

`playlist.Gate` 记录设备当前的歌曲、进度和播放版本。换歌后，`Gate` 屏蔽旧进度，直到新歌曲确认起播。

### 进度与自动切歌

会话每秒分别执行设备状态查询、进度采样和音量查询。三项任务互不等待，设备响应缓慢时进度采样仍会继续。

进度来自播放端：DLNA 定时查询设备，小电视接收广播回传，本机播放器主动上报。DLNA 和小电视在两次更新之间由 `cast.Timeline` 推算进度。

歌曲接近结束时，`Engine` 自动切歌，每次播放只触发一次：

- 已知下一首时，设备立即播放下一首，同时请求点歌台切歌。点歌台未确认时，以重新同步的歌单为准。
- 不知道下一首时，先请求点歌台切歌，再由歌单同步触发播放。

直播不触发自动切歌。

### 媒体准备与传输

DLNA 和本机播放的每次加载都会创建新的媒体会话。`Session.Prepare` 完成取源和准备，`media/server` 再把媒体提供给播放端。换歌后旧会话失效，访问旧地址返回 `410 Gone`。

取源方式有以下四种，均不重新编码：

| 取源方式 | 处理方式                                                      |
| -------- | ------------------------------------------------------------- |
| `mp4`    | 转发单个视频文件；调整声音偏移时改写文件头                    |
| `dash`   | 将分离的音视频映射为一个 MP4，准备阶段只下载元数据            |
| `ts`     | 转发单个 TS 文件，或将点播 HLS 的分片按顺序映射为一个 TS 文件 |
| `hls`    | 提供 HLS 清单，由播放端按需请求分片                           |

可用的取源方式取决于播放方式：

| 播放方式           | 可用的取源方式                                  | 媒体走向                                                  |
| ------------------ | ----------------------------------------------- | --------------------------------------------------------- |
| 本机播放           | `mp4`、`dash`、`hls`                            | 经本机媒体服务，仅监听回环地址                            |
| DLNA，开启反向代理 | `mp4`、`dash`、`ts`；开启“HLS 播放”后增加 `hls` | 经本机媒体服务                                            |
| DLNA，关闭反向代理 | `mp4`；开启“HLS 播放”后增加 `hls`               | 设备直连上游；由分轨生成的 HLS 清单和直播网页仍由本机提供 |
| 小电视             | 由设备决定                                      | 设备自行取流                                              |

HLS 和 DASH 直播始终以 `hls` 提供，不受“HLS 播放”开关影响。

取源方式的范围由 `model.Mode` 定义，选档规则由 `model.SelectChoice` 定义。播放端拒绝媒体时，`cast.LoadWithFallback` 换用下一种可用的取源方式。

## 开发约定

### 取消操作

可能等待网络、设备或锁的函数以 `context.Context` 作为首个参数。`Engine` 的导出方法按用途选择 context：

- 改变播放状态的命令使用 `e.command(ctx)`。命令只随会话结束而取消，页面关闭不会让操作停在中途。
- 查询使用 `e.bind(ctx)`，调用方取消或会话结束时立即返回。

### 加锁顺序

需要同时持有多把锁时，按以下顺序等待：

- `engine.Engine`：`playback`、`control`、`Gate`。
- `playlist.Manager`：`syncing`、`Gate`、`mu`。

进度采样使用 `TryLock`，有命令正在执行时跳过本次采样。

等待期间需要响应取消的锁使用 `parallel.Lock`，只保护内存数据的锁使用 `sync.Mutex`。除 `Lock` 和 `Unlock` 外，`Gate` 的方法都要求调用方已经持有锁，需要保持一致的多个操作应放在同一次加锁内完成。

### 丢弃过期结果

异步操作返回时，歌曲或播放位置可能已经改变。写入结果前，须核对操作开始时记录的标识：

| 标识                         | 核对对象                       |
| ---------------------------- | ------------------------------ |
| `Gate.Revision`              | 起播和定位结果                 |
| DLNA 投屏器的 `sequence`     | 媒体加载和定位请求             |
| `session.Session.Generation` | 播放端请求的媒体地址           |
| `local.Command.CommandID`    | 本机播放器回传的确认和播放状态 |

新增会改变歌曲或播放位置的操作时，同时更新对应的标识。

### 网络请求

- 访问局域网设备使用 `lan.Client`，访问互联网使用 `upstream.Client` 或由 `upstream.NewTransport` 创建的客户端。直接使用 `http.DefaultClient` 会使 Android 的双网分流失效。
- 读取媒体的指定范围使用 `upstream.FetchRange`，它会校验响应的范围和长度。
- 读取接口或清单的响应使用 `upstream.ReadBody` 限制大小。
- 返回请求错误前使用 `upstream.StripURL` 去掉地址，防止签名参数和登录凭据进入日志或界面。

### 错误处理

核心返回带中文说明的错误，外壳可以直接展示。需要由调用方区分处理的错误定义为导出的变量或类型，通过 `errors.Is` 或 `errors.AsType` 判断。页面使用的错误码由外壳添加，房间操作除外，它们返回自带错误码的 `playlist.Error`。

### 平台代码

平台差异按 Go 的文件名后缀拆分，例如 `bind_android.go` 和 `socket_windows.go`。修改后需检查其他目标平台，命令见[开发说明](../DEVELOP.md#开发与检查)。

## 常见改动

### 新增歌曲来源

1. 在 `sources/` 中识别歌曲地址并取得媒体地址。
2. 在 `sources.Qualities` 中返回可用的清晰度和取源方式。
3. 在 `media/session/resolve.go` 中准备媒体，用于反向代理和本机播放。
4. 在 `sources.ResolveDirect` 中返回设备可以直接访问的地址。音视频分离的来源还需加入 `sources.SupportsSplitTracks`。
5. 同一首歌有多种链接写法时，在 `playlist` 的 `songURL` 中统一格式。歌单同步根据统一后的地址判断是否换歌。

### 新增投屏方式

1. 在 `cast/` 下新建子包，实现 `cast.Caster`，并增加对应的 `cast.Kind`。嵌入 `cast.Unsupported` 可为可选能力提供默认实现。
2. 在 `engine.Controller` 中增加启动方法。由本机取源的投屏方式还需在 `Engine.mode` 中指定播放模式。
3. 在外壳的 `StartCasting` 中接入新的投屏目标。
4. 在[点歌台](https://github.com/KARAOKE-MASTER-ZJU/ktv-song-web)的遥控协议中增加对应的 `target.mode`。点歌台会拒绝使用未知取值的遥控注册。

### 新增控制命令

1. 在 `cast.Caster` 中增加方法，在 `cast.Unsupported` 中提供默认实现，再由支持该功能的投屏器实现。
2. 在 `Engine` 中增加对应方法，使用 `e.command(ctx)` 创建 context，并按约定的顺序加锁。操作成功后调用 `e.notify()`，向网页遥控上报最新状态。
3. 在外壳中增加页面命令，步骤见[应用层架构](../app/DEVELOP.md#mygo-外壳src-mygo)。
4. 需要支持网页遥控时，在 `engine/remote.go` 的 `execute` 中处理命令，并同步更新点歌台的遥控协议。

## 测试

运行全部核心测试，或只运行指定的测试：

```sh
go test -race ./core/...
go test -race -run TestRecast ./core/engine
```

编写测试时：

- 使用 `net/http/httptest` 模拟外部服务。`playlist/room_test.go` 提供模拟点歌台，`cast/bilibili/tv_test.go` 提供模拟小电视，可以直接复用。
- 使用 `testing/synctest` 测试超时、重试和定时任务，不等待真实时间。
- 新增长期测试前，先阅读[测试与检查](../AGENTS.md#测试与检查)中的要求。

访问真实接口的测试默认跳过。修改哔哩哔哩或 YouTube 取源后，设置 `KARAMAS_NETWORK_TEST` 运行：

```sh
KARAMAS_NETWORK_TEST=1 go test -v -run Network ./core/bilibili ./core/sources
```

YouTube 可能限制当前网络的访客，此时测试会提示“只允许读取视频开头”，更换网络或稍后重试即可。

## 调试

### 单独运行核心

核心可以脱离应用运行。将临时程序放在仓库外，再从仓库根目录启动，即可引用当前代码。以下示例查询歌曲可用的清晰度和取源方式：

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"karamas/core/sources"
)

func main() {
	qualities, err := sources.Qualities(context.Background(), os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	for _, quality := range qualities {
		fmt.Println(quality.Label, quality.Formats)
	}
}
```

```sh
go run /tmp/karamas-probe/main.go BV1GJ411x7h7
```

### 环境变量

| 变量                  | 用途                                                                  |
| --------------------- | --------------------------------------------------------------------- |
| `KTV_SYNC_MODE`       | 设为 `POLLING` 时使用 HTTP 轮询同步歌单，此时网页遥控不可用           |
| `KEEP_ALIVE_INTERVAL` | WebSocket 连接正常时，通过 HTTP 核对歌单的间隔，单位为秒，默认为 `30` |
| `KTV_NICKNAME`        | 连接点歌台 WebSocket 时使用的昵称                                     |

### 日志

每条日志都带有目标名称，可据此筛选：

| 目标                          | 内容                                                   |
| ----------------------------- | ------------------------------------------------------ |
| `ENGINE`                      | 会话启动、起播、重新投屏和自动切歌                     |
| `PLAYLIST`                    | 歌单同步、WebSocket 连接和网页遥控                     |
| `DLNA`                        | 设备控制命令和媒体加载，`trace` 级别包含设备的响应正文 |
| `DLNA_DISCOVERY`、`DLNA_SSDP` | 设备搜索和描述读取                                     |
| `DLNA1080`                    | 哔哩哔哩取源、媒体准备和媒体服务                       |
| `DLNA1080_CACHE`              | 媒体缓存                                               |
| `HLS`                         | HLS 清单准备、CDN 切换和重新取源                       |
| `YOUTUBE`                     | YouTube 取源                                           |
| `BILIBILI`                    | 哔哩哔哩接口和小电视控制命令                           |
| `BILI_BROADCAST`              | 小电视状态回传                                         |
| `CAST`                        | 设备请求超时后的重发                                   |
| `LAN`                         | 系统网络变化和 Android 网络绑定                        |

默认记录 `info` 及以上级别。应用中可在设置页调整，临时程序中调用 `log.SetLevel(log.Debug)`。

## 同步 Rust 版更新

`main` 分支维护 Rust 版，`go` 分支在 `main` 发布新版本后补齐功能。同步前，先查看两个版本之间核心和外壳的改动：

```sh
git diff v<上次同步的版本号> v<新版本号> -- karamas_core app/src-tauri
```

Go 版以功能和对外行为一致为目标，实现方式无须与 Rust 版相同。

功能补齐并通过检查后，在 `go` 分支创建并推送标签 `go-sync/v<版本号>`。[Go Sync Build](../.github/workflows/go-sync.yml) 会构建 arm64-v8a 测试包，并上传到该次运行的 Artifacts。
