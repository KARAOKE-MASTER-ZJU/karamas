# 应用层架构

`app/` 包含 Vue 3 前端（`src/`）与 MyGO 外壳（`src-mygo/`），负责界面交互、页面命令、窗口管理及平台能力接入；投屏逻辑位于仓库根目录的 `core/`。环境准备、构建和检查命令见根目录[开发说明](../DEVELOP.md)。

## 前端分层与约定

```text
src/
├── pages/        # 页面编排，不直接调用外壳命令
├── components/   # 展示与交互组件，优先通过 props 和 emit 通信
├── composables/  # 轮询、快捷键、媒体查询和布局等副作用逻辑
├── stores/       # Pinia 状态（连接会话、播放输出、偏好、登录、日志、更新）
├── services/     # 集中封装外壳命令、事件及平台能力
└── types/        # 前后端共享的数据结构定义
```

开发时需遵守以下边界：

- **外壳调用收敛在 `services/`**：所有命令和事件订阅集中在 `src/services/`（核心投屏命令在 `casting.ts`），页面和组件不直接拼命令名。只有 `platform.ts` 引用 `mygo-runtime`，其他文件通过它的 `invoke`、`listen` 和 `emit` 调用外壳。`isTauri()` 沿用 Rust 版的名称，表示是否运行在应用内；返回 `false` 时，服务层拦截外壳调用或返回降级值，保证浏览器预览可用。
- **统一错误处理**：命令失败统一返回 `{ code, message }`，前端经 `errorMessage()` 提取文案，通过 `useOperationNotice` 弹出 Toast。
- **播放状态轮询与防竞态**：`useCastingRuntime` 每秒轮询 `poll_playback`（只读核心缓存）并转发后台歌单同步错误。`useCastingStore` 通过递增 `revision` 丢弃过期的轮询回包，新增会改变播放状态或会话的控制方法时需维护该计数。
- **`PlaybackPage` 常驻文档**：`App.vue` 通过 `v-show` 控制 `PlaybackPage` 可见性而不销毁组件，确保切换页面时本机 `<video>` 元素和播放不断开。

## 本机播放输出

本机播放支持内嵌、独立窗口（仅桌面端）和外接显示器全屏，并支持多屏编号识别。切换位置时不重建播放器，播放文档始终留在最初的主窗口里：

```mermaid
flowchart LR
    embedded["主窗口<br/>控制界面和播放画面"]
    document["主窗口<br/>只显示播放画面（videoOnly）"]
    controller["控制窗口<br/>/?playback-controller"]

    embedded -->|切到独立窗口或外接屏| document
    embedded -->|在原位置打开| controller
    controller <-->|castingConnection 事件同步| document
```

- **切出内嵌**：`output.go` 先通知播放文档进入 `videoOnly` 布局，再打开控制窗口。桌面端把主窗口移到播放位置（`output_desktop.go`）；Android 把主窗口的页面移到外接屏（`output_android.go`），控制窗口留在手机上。
- **返回内嵌**：主窗口回到控制窗口的位置，控制窗口关闭。
- **跨窗口同步**：`services/castingConnection.ts` 只同步连接选择、本机播放命令标识和本机播放器回传；播放状态和媒体信息由两个窗口各自向核心读取。
- **开发注意**：改动本机播放、偏好恢复或连接状态时，需确认 `isPlaybackController` 与 `videoOnly` 两条路径，避免在控制窗口中创建第二个播放器或遗漏同步。

## MyGO 外壳（`src-mygo/`）

`main.go` 完成初始化，`App` 的导出方法就是页面可调用的命令：页面命令 `start_casting` 对应方法 `StartCasting`。新增命令时在 `App` 上添加方法，并在 `app/src/services/` 中暴露对应函数。命令参数合成一个对象传入，`Channel` 单独排在后面。

平台差异按文件名后缀拆分：`_desktop.go`、`_android.go` 和 `_darwin.go`。

外壳遵守以下约束：

- **命令只做转发**：校验参数、调用 `core/` 或平台模块、返回结果，不堆叠投屏逻辑。`App` 只保存接入所需的资源，播放状态由核心持有。
- **错误带错误码**：用 `failure(code, message)` 返回需要页面区分处理的错误，`encodeErrors` 统一编码后交给页面。
- **退出不等待**：退出时放弃当前会话、取消扫码登录并写完日志，不等待正在进行的启动。

## 平台差异与存储

- **数据目录**：沿用已发布版本的目录名和文件格式，升级后保留登录会话和日志。开发版使用带 `.dev` 后缀的目录。
- **登录凭据**：`store.go` 将哔哩哔哩会话加密写入应用数据目录，旧版明文文件迁移后删除。
- **Android 接入**：`android/` 是一个 MyGO 插件，Go 侧接口在 `android.go`，Kotlin 实现在 `kotlin/`，负责网络与组播访问、外接屏、播放服务和 APK 安装。
- **应用内更新**：桌面端由 MyGO 校验签名并替换应用文件，Android 端下载 APK 后拉起系统安装。更新源配置与测试见[发布说明](../docs/RELEASE.md)。
