# 开发说明

## 工程结构

应用由 Go 核心、[MyGO](https://github.com/egoist/mygo) 外壳和 Vue 前端组成，编译成单个程序。

```text
core/                    # 投屏核心，不依赖 MyGO
app/
├── src/                 # Vue 前端
├── src-mygo/            # MyGO 外壳：窗口、页面命令和平台接入
├── public/              # 前端静态资源
├── scripts/             # 版本和发布脚本
├── mygo.config.ts       # 应用信息和打包配置
├── package.json         # 应用版本、前端依赖和命令
└── vite.config.ts       # 前端构建配置
go.mod                   # Go 模块，包含 core 和 app/src-mygo
package.json             # 根目录命令入口和格式化工具
karamas_core/            # Rust 版核心库
app/src-tauri/           # Rust 版 Tauri 外壳
```

`karamas_core/` 和 `app/src-tauri/` 供对照 Rust 版的行为，不参与构建和检查，不要修改。

下文命令均在仓库根目录执行。前端构建产物位于 `app/dist/`，安装包位于 `app/build/<系统>-<架构>/`。

## 开发约定

外壳只负责转发页面命令和接入平台能力，投屏逻辑放在 `core/` 中。页面命令都是 `App` 的方法，按功能分文件放在 `app/src-mygo/`；不依赖 `App` 的功能拆成子包，子包返回普通错误，错误码由页面命令添加。应用层架构见[应用层架构说明](app/DEVELOP.md)，核心的代码结构、开发约定和调试方法见[投屏核心开发指南](core/DEVELOP.md)。

前端使用 Vue 3 和 Vue Router，TypeScript 开启严格模式。源码内部导入统一使用 `@/`；导入源码目录外的文件时使用相对路径。

共用样式放在全局，页面和组件的专用样式使用 `<style scoped>`。

## 本地运行

安装以下工具：

- Go 1.27.3 或更高版本。
- Node.js 24 或更高版本、pnpm 11。
- Linux 需要 GTK 4.14 和 WebKitGTK 6.0，Debian 13、Ubuntu 24.04 及更高版本可运行 `sudo apt install libwebkitgtk-6.0-4` 安装。
- Windows 10 需要 [WebView2 Runtime](https://developer.microsoft.com/microsoft-edge/webview2/)，Windows 11 已自带。

安装依赖并启动桌面应用：

```sh
pnpm install --frozen-lockfile
pnpm mygo dev
```

修改 Go 代码后应用自动重新编译并重启。`pnpm mygo doctor` 可检查本机环境。

## 开发与检查

| 命令                  | 用途                                        |
| --------------------- | ------------------------------------------- |
| `pnpm dev`            | 启动前端开发服务器                          |
| `pnpm mygo dev`       | 启动桌面应用调试                            |
| `pnpm mygo build`     | 构建当前系统的安装包                        |
| `pnpm check:all`      | 运行前端 lint、格式、类型检查及 Go 格式检查 |
| `pnpm fix:all`        | 自动修复前端 lint、格式及 Go 格式           |
| `pnpm build`          | 类型检查并构建前端                          |
| `go vet ./...`        | 检查 Go 代码                                |
| `go test -race ./...` | 运行 Go 测试，需要 C 编译器                 |

浏览器预览用于检查界面，投屏和登录需在应用中调试。

桌面端编译不依赖 C 编译器，任何系统都能检查其他平台的代码：

```sh
GOOS=windows go vet ./...
GOOS=darwin go vet ./...
```

提交前自动运行 `pnpm format:check`，提醒遗漏的格式问题。完整检查由 [CI](.github/workflows/ci.yml) 执行。

### 构建其他平台的安装包

用 `-platform` 指定目标，多个目标以逗号分隔：

```sh
pnpm mygo build -platform windows/amd64,linux/arm64
```

在 macOS 或 Linux 上制作 Windows 安装器需先安装 NSIS（`brew install makensis` 或 `sudo apt install nsis`）。macOS 应用的签名和 DMG 只能在 macOS 上制作。

## 发布

版本管理、签名密钥和更新源测试见[发布说明](docs/RELEASE.md)。

## 日志

在设置页调整日志记录级别，通过“运行日志”查看和导出当前记录。程序崩溃时另写入同一目录的 `panics.log`。历史文件的位置：

| 系统    | 目录                                             |
| ------- | ------------------------------------------------ |
| Windows | `%LOCALAPPDATA%\zju.idol.karamas\logs`           |
| macOS   | `~/Library/Logs/zju.idol.karamas`                |
| Linux   | `~/.local/share/zju.idol.karamas/logs`           |
| Android | 应用私有目录，用“运行日志”页的保存或分享功能导出 |

调试 DLNA 兼容性时，可在应用的“设置 → 诊断测试”中查看设备信息、测试播放控制和服务参数，并检查实际请求与响应。自动测试会控制实际设备，结束时停止播放。

## Android 开发

安装 Android Studio、JDK 17 或更高版本、Android SDK 36 和 NDK。使用自定义路径或特定版本时，可通过 `ANDROID_HOME`、`ANDROID_NDK_HOME`、`JAVA_HOME` 指定。

连接设备或启动模拟器后运行开发版，它与正式版可同时安装：

```sh
pnpm mygo dev -platform android
```

构建 arm64 APK：

```sh
pnpm mygo build -platform android/arm64
```

首次构建需要下载 Gradle 和 Maven 依赖，APK 输出到 `app/build/android/`。本地构建使用调试密钥签名，不能覆盖安装已发布的版本；正式签名见[发布说明](docs/RELEASE.md#android必填)。

原生代码位于 `app/src-mygo/android/kotlin/`，权限和服务在同目录上一级的 `mygo-plugin.json` 中声明。Gradle 工程由 MyGO 生成到 `app/.mygo/android/`，每次构建都会覆盖，不要在其中修改。

只检查 Android 目标的 Go 代码时，用 NDK 的编译器运行 `go vet`，命令见 [CI](.github/workflows/ci.yml) 的 `android` 任务。
