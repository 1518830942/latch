# Latch — 纯 Go 原生跨平台桌面效率启动器与个人效率台（零 WebView）

Latch（原 MyBox）是一款基于 [`github.com/egoist/mygo`](https://github.com/egoist/mygo) **纯原生 GPU 界面引擎（`mygo/ui`，零 WebView、零 Node.js、零 CGO）** 打造的跨平台个人效率启动器与桌面工具台，支持 **macOS / Windows / Linux**，常驻系统托盘，默认按 **`Alt + Space`**（Mac 上为 **`⌥ Option + Space`**）一扣即启、用完即隐。

## 核心能力一览

1. **Super Input 超级指令框 + 全键盘闭环**
   - 直接打字搜索本机应用与插件指令；
   - 敲 **`/`**（兼容中文输入法句首 `、` 或 `／`）秒切模块，敲 **`@`** 直达插件或指定归档项目；
   - 拖入文件、粘贴截图或粘贴抖音/知乎/小红书分享链接自动变成**上下文胶囊**，按回车一步完成归档、记待办或收进收藏夹；
   - 零行尾杂乱按钮，按 **`Tab`** 或 **`⌘K` / `Ctrl+K`** 呼出可筛选动作面板，按 **`⌘Z` / `Ctrl+Z`** 7 秒内真撤销。
2. **中英文双语拼音应用启动**
   - 自动读取 macOS `.app` 包内中文名并内置跨三端常用软件双语别名（敲 `weixin` / `wx` / `微信` / `wechat` 均直达微信），支持前缀习惯记忆与常用频次加权。
3. **类 Everything 极速本地文件搜索**
   - 纯 Go 64 位字符位图索引 + `CRC32C` 校验二进制快照 + 实时目录变更监听，支持中文拼音、`ext:pdf`、`dir:`、`file:` 过滤，一键打开、定位目录、归档或转待办。
4. **部门 / 项目平铺多版本归档**
   - 直接映射本地「部门 / 项目」文件夹，所有历史版本均为真实文件平铺存放（如 `总体方案_v1.0.docx`、`总体方案_v2.0.docx`），自动递增版本号、绝不覆盖旧文件，随时切换当前使用版本。
5. **极简万能待办**
   - 仅保留「待办 / 已完成」清爽双态，支持剪贴板截图（内联缩略图 + 原生大图灯箱）、本地文件与网址挂载；删除待办绝不触碰硬盘原文件。
6. **抖音 / 知乎 / 小红书收藏箱 + 7 天防吃灰提醒**
   - 粘贴分享口令或导入浏览器书签 HTML 自动提取链接并剥离追踪参数去重，超过 7 天未读自动提示，可一键转入待办。
7. **类 uTools 原生 JS 插件系统 + 内置双插件**
   - 纯 Go `Goja` 权限隔离沙箱，内置 **B 站音乐**（纯 Go `mygo/audio` 跨平台流式音频播放 + 桌面置顶迷你悬浮窗）与 **速记便签**（主面板与置顶便签小窗双向同步），同时支持导入本地自定义 `plugin.json + main.js` 插件。
8. **智能网络分流 + 应用内一键自动更新**
   - 国内服务强制直连绕过代理，GitHub 更新与海外链接自动读取系统代理（双击图标启动同样生效）；内置 Ed25519 签名校验、增量差分升级与异常自动回滚。

## 下载与安装

前往 [GitHub Releases](https://github.com/1518830942/latch/releases/latest) 下载对应系统的原生安装包：

- **macOS**：Apple Silicon（M 系列芯片）下载 `latch-<ver>-arm64.dmg`，Intel 芯片下载 `latch-<ver>-amd64.dmg`，拖入「应用程序」打开（首次打开若遇未公证提示，前往「系统设置 → 隐私与安全性」点「仍要打开」，或终端运行 `xattr -cr /Applications/Latch.app`）。之后新版本均可在软件「设置 → 版本与软件更新」中一键原地升级。
- **Windows**：下载 `latch-setup-<ver>-amd64.exe`（或 ARM64 设备 `latch-setup-<ver>-arm64.exe`）安装向导，或下载免安装便携包 `latch-<ver>-windows-<arch>-portable.zip`（内置版本元数据、应用图标与原地增量更新能力）。
- **Linux**：提供 `amd64` 与 `arm64` 架构的 `.deb`、`.rpm` 与 `.tar.gz`（仅依赖基础 GTK，零 WebKitGTK 依赖）。

> **旧版 MyBox 无缝迁移**：首次启动 Latch 时若检测到本机原有的 `MyBox` 数据目录，会自动将配置、应用常用记录、待办与截图、收藏箱、归档项目及插件数据无损迁移到 `Latch` 目录，同时保留原 `MyBox` 目录不动作为备份。

## 本地开发与全量门禁验证

环境仅需 **Go 1.27+**（无需 Node.js、无需 CGO）：

```bash
# 运行架构安全守卫 + 三端 go vet + 全包 -race 竞态测试与真人全流程仿真 + 三端交叉编译
./scripts/check.sh

# 直接编译并运行本机原生客户端
CGO_ENABLED=0 go build -o build/latch .
./build/latch
```

## 工程文档

- 历史踩坑复盘与防呆台账：[docs/RETROSPECTIVE.md](docs/RETROSPECTIVE.md)
- 架构与交互设计规范：[docs/SPEC.md](docs/SPEC.md)
- 研发过程与实测日志：[docs/PROCESS_LOG.md](docs/PROCESS_LOG.md)
- 版本变更记录：[CHANGELOG.md](CHANGELOG.md)
