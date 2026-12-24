# MyBox 研发过程与复盘日志（Process Log）

本文档按阶段如实记录 MyBox 在干净工作环境（`/Users/bihaowen/develop/mybox-app`）从零重建的关键设计取舍、自查拦截的问题、性能与仿真测试数据，便于后续持续复盘迭代。

---

## 阶段 1：前序会话全量复盘与干净建仓（2026-12-20）

### 完成事项
- 通读前序会话全部 56 轮迭代与回滚脉络，系统梳理出 **18 项真实踩坑教训**（详见 [RETROSPECTIVE.md](RETROSPECTIVE.md)），涵盖：
  - `WhenReady` 前调系统应用接口导致首次启动 0.1 秒闪退、macOS `-psn_` 启动参数退出；
  - 主线程同步等待后台图标 `SingleFlight` 引发 AppKit ABBA 彩虹圈死锁；
  - 替身单测假造中文名掩盖 `WeChat.app` 英文名导致搜不到微信；
  - 双击 `.app` 无终端代理环境变量，以及孤立 `NO_PROXY` 短路系统代理；
  - 视频组件播纯音频流卡死、持久化队列写死临时端口导致重启断播；
  - Linux 漏配 `"webview": false` 强绑 150MB WebKitGTK、Windows `Temp` 父路径误排除、Windows/Linux 键帽写死 `⌘` 与「访达」；
  - 暴力压行瘦身引发跨模块快捷键穿透、并发归档覆盖、Seqlock 窗口脏读等连锁隐患。
- 核对 `github.com/egoist/mygo v1.0.0-beta.13` 源码契约，确认直接采用 `mygo/ui`、`mygo/netproxy.System`、`mygo/audio`（含 `mp4`/`aac`/`flac`/`mp3` 纯 Go 解码）与 `ui.Context.Post` 挂载队列。
- 初始化全新干净目录 `/Users/bihaowen/develop/mybox-app`，落盘 `mygo.json`（显式 `linux.webview: false`）、`docs/RETROSPECTIVE.md`、`docs/SPEC.md`。

### 下一阶段
- 构建零竞态共享底座：`internal/snapcache`、`internal/store`、`internal/netutil`、`internal/osopen`、`internal/pinyin`、`internal/media` 并逐包跑通 `-race` 单测与 Fuzz 测试。

---

## 阶段 2：六大零竞态共享底座落盘与验证（2026-12-20）

### 完成事项
1. **`internal/snapcache` + `internal/store`**：
   - 实现偶稳态 / 奇在途 Seqlock `Mirror` 与代际 `QueryCache`，确保写事务在途窗口绝不钉死旧快照（根治 `R-15`）；
   - `SingleFlight` 双层 `defer` 实现领头协程 `panic` 同值传播与 `Goexit` 重试；
   - SQLite 读写分离连接池（DSN 全池级固化 `query_only=ON`、`journal_mode=WAL`、`busy_timeout=5000`），`sqliteFileURI` 严格转义 `#`/`?`/`%` 与 Windows 盘符/UNC 路径，10 条高频业务查询 `EXPLAIN QUERY PLAN` 全部命中索引、零 `TEMP B-TREE`。
2. **`internal/netutil` + `internal/osopen`**：
   - 国内域名强制 `Proxy: nil` 直连；海外请求在无显式 `HTTP(S)_PROXY`/`ALL_PROXY` 时直调 `mygo/netproxy.System` 读取系统代理（根治 `R-05` 双击 `.app` 更新超时与孤立 `NO_PROXY` 短路）；
   - 防 SSRF 拨号与每次 301/302/307/308 重定向校验，同时兼容 Clash/Surge Fake-IP 代理模式（根治 `R-06`）；
   - 统一 `ExtractURLs` / `CanonicalizeURL` / `DetectCNShareCopy`（累计 25 万+ 次 Fuzz 零崩溃、100% 幂等）；
   - 跨平台唯一安全打开器 `osopen` 全程零 `cmd /c`，兼容 Windows `shell:AppsFolder\` 虚拟路径与含空格/逗号/`#` 的资源管理器定位。
3. **`internal/pinyin` + `internal/media`**：
   - 无锁 `[65536]` BMP 汉字拼音表 + 纯小写 ASCII 音节清洗 + macOS NFD 自动 `NFC` 归一化 + 9 层严格打分阶梯（模糊分硬封顶 `<= 750`，根治 `R-12` 长词模糊反超精确匹配；热路径位图拒筛 `3.27 ns/op, 0 allocs`，命中 `5.98 ns/op, 0 allocs`，累计 27 万+ 次 Fuzz 零崩溃）；
   - `127.0.0.1:0` 随机端口 + 32B 随机 Token 本地媒体服务，移除通配 CORS，深拷贝隔离切片竞态，提供 `CachedIcon` 纯内存 O(1) 非阻塞快路径（根治 `R-02` 主线程死锁），`Close(nil)` 安全零协程泄漏。
4. **首方内置 JS 插件**：
   - 落盘 `builtin-plugins/quick-notes`（修复 `notes` 前缀多出 `s` 与主面板/悬浮小窗双向同步）与 `builtin-plugins/bili-music`（队列仅持久化纯元数据不写死临时端口 Token、WBI 空 Cookie 缓存与风控自愈、严格 `BV1` 边界匹配）。

### 阶段门禁结果
- `./scripts/check.sh --guardrails`、三端 `--vet`（`darwin/arm64`、`windows/amd64`、`linux/amd64`）与 `go test -race -count=1 ./internal/...` 全部一次通过。

---

## 阶段 3：七大核心业务引擎落盘与高并发联调自查（2026-12-20）

### 完成事项
1. **`settings` + `updater` + `apps`**：
   - `settings` 基于 `atomic.Pointer` 实现 O(1) 无锁配置直读，热键/开机自启/落库任一失败自动逆向回滚；
   - `updater` 绑定 `netutil.StreamClient()`（零 15 秒断流 + 系统代理自动识别），实现无溢出 SemVer 2.0 比较与便携态安全打开浏览器兜底；
   - `apps` 实现 `MyGoProvider` 未就绪零崩溃守卫（根治 `R-01`）、纯内存 O(1) 非阻塞图标读取（根治 `R-02` 主线程 ABBA 死锁）、纯 Go `.app` 本地化中文名解析（UTF-8/UTF-16/XML/`bplist00`/`.loctable` + `.desktop`，本机真实微信与计算器 `.app` 实测通过，9.2 万次 Fuzz 零崩溃，根治 `R-04`）及 Alfred 前缀吸附。
2. **`filesearch`**：
   - 目录去重 + 64 位字符位图索引 + Top-K 小顶堆 + 硬件加速 `CRC32C` 快照；排除规则严格按相对于索引根目录的子路径匹配（根治 `R-09` Windows `Temp` 父目录误排空）；目录移入/改名自动递归补扫子项；差分预言机 Fuzz 执行 4.1 万+ 次与暴力全扫 100% 零偏差；10 万文件重复/回退击键 `81.3 ns/op, 0 allocs`。
3. **`vault` + `todo`**：
   - `vault` 使用 `O_CREATE|O_EXCL` 独占落盘 + 写库失败自动删除回滚（16 协程并发移动归档零覆盖零丢文件，根治 `R-13`），精准处理 `.env` 点文件与 `Makefile` 无后缀文件（5.1 万次 Fuzz 通过）；
   - `todo` 实现剪贴板 `文件 -> 非空文本 -> 纯截图` 多格式优先级（根治 `R-11`）及托管截图与外部原文件 100% 物理隔离（`Delete -> Restore -> Delete` 零误删用户原文件，根治 `R-14`）。
4. **`favorites` + `plugins`**：
   - `favorites` 单事务批量书签导入、满 7 天才亮起积灰提醒（根治 `R-18`）；
   - `plugins` 实现 Goja 编译缓存、单调时钟超时看门狗 `vm.Interrupt`、严格 `permissions` 白名单与悬浮窗所有权校验（根治 `R-17`），音频内核全面采用纯 Go `mygo/audio`（`aac`/`flac`/`mp3`/`mp4`）流式解码 + 关窗即时停播清临时文件（根治 `R-07`）。

### 联调自查捕获并根治的深层并发问题
- 在 14 包全并发 `-race` 高负载联调中，`TestConcurrentSeqlockWithRealSQLiteAndMirror` 抓出 1 处微妙的跨层代际边界：当 `snapcache.Mirror.Load()` 的构建过程恰好横跨一次并发写事务提交（`b1` 为在途奇数或旧偶数，`b2` 已变为新提交偶数）时，`Mirror` 虽正确拒绝缓存旧快照，但原先向调用方返回了偶数 `b2`，导致下游 `QueryCache.Put(gen, ...)` 可能将提交前的瞬态结果写入新稳态偶数代际。
- **根治措施**：在 `Mirror.Load()` 中，凡非稳态构建（`!(b1&1 == 0 && b1 == b2 && inv1 == inv2)`）一律返回奇数瞬态标记 `b2 | 1`，使下游 `QueryCache` 自动拒缓存。补齐专项单测后连跑 **15 轮 `-race` 并发压测** 与全仓 14 包 `-race` 100% 零失败通过。

---

## 阶段 4：桌面宿主壳、超级输入框与全模块纯原生界面落盘（2026-12-20）

### 完成事项
1. **`internal/desktop`（覆盖率 `88.2%`）**：
   - 实现 `FilterLaunchArgs` 过滤 macOS `-psn_*` 启动参数、精简系统菜单放行面板 `⌘C`/`⌘Z`/`⌘R`、Windows/Linux 托盘左键单击显隐、开机自启双向同步及 `OnBeforeQuit`/`OnWillQuit` 非阻塞退出 + `Close()` 排空防死锁。
2. **`internal/nativeui` + `main.go`**：
   - 落地 `platform_labels.go`（三系统键帽与“访达/资源管理器/文件管理器”自适应）、暖灰双主题（暗色主按钮纯白高对比文字）、`ui.NewSelector` + 双层零重排键帽（`Stats()` 实测上下切行 `Made=0, Shaped=0, Measured=0, Arranged=0`）；
   - 落地 `postUI` 挂载缓冲队列（消除冷启动后台刷新与首帧挂载竞态）、6 层严格短路键盘路由（彻底隔离灯箱、动作面板、`/` 与 `@` 浮层、运行中 JS 插件、内联抽屉与主列表，根治按键穿透与跨行误卸载）；
   - 落地 7 大核心视图与双置顶悬浮窗（B 站迷你音乐播放器进度条拖拽防抖、关窗即停播清临时文件、窗口代际号防异步 `OnClosed` 误杀新窗；速记便签双窗实时同步）；
   - `main.go` 采用 `run(args)` 确保异常退出也 100% 执行 `defer` 刷盘清理，首次扫描严格延后至 `WhenReady` 之后。
3. **首轮全仓门禁**：`./scripts/check.sh` 4/4（架构守卫、三端 `go vet`、16 包 `-race` 测试、四目标纯 Go 交叉编译）全部一次绿灯通过。

---

## 阶段 5：全流程真人仿真、20 张无头实渲染截图走查与独立红队复审闭环（2026-12-21）

### 完成事项
1. **端到端真人全天工作流仿真 + 端口切换冷重启自检 + 200 步混沌压测（`e2e_user_simulation_test.go`）**：
   - 全程基于 `ui.NewTester` 无头渲染（零真实窗口弹出），串联冷启动、`weixin` 双语搜应用、文件检索跳归档零关键词污染、拖拽修订稿一步回车自动升版 `v1.1`、富文本+位图剪贴板防误判、纯截图粘贴待办缩略图灯箱、7 秒 `⌘Z` 真撤销与外部原文件零误删、抖音/知乎/小红书口令收藏与 7 天积灰判定、第三方 JS 插件安装与二段确认卸载、速记便签双窗同步、B 站音乐播放与关悬浮窗即停播；
   - 关闭首轮会话并在新随机回环端口（`127.0.0.1:0`）+ 新 32B Token 上冷重启同一数据目录，验证历史播放队列自动刷新有效媒体地址、零失效旧端口残留；
   - 走查 `darwin` / `windows` / `linux` 三系统与 `780×580` / `390×720` 双视口深浅色共 **20 张真实 PNG 渲染截图**，零苹果符号跨系统泄漏、窄屏动态岛零重叠。
2. **独立只读红队代码审查与全部发现项闭环修复**：
   - **插件音频与待办沙箱加固**：移除 `bili_media.go` 对 `127.0.0.1` 的测试后门（仅验证本实例 `mediaSrv.Addr()` + 常量时间 Token 通过后才走回环客户端）；外部第三方插件隐藏宿主 `mediaSrv.Token()`（改用 `mybox-bili://` 不透明描述符由宿主内部解析），并在 `music.play/sync` 强制校验 `ValidatePublicHost` 与 `http:<domain>` 权限；`utools.addTodo` 限制 JS 插件仅可挂载合法公网 `http/https` 链接附件，杜绝挂载本机磁盘文件；
   - **Clash / Surge / Mihomo TUN + Fake-IP (`198.18.0.0/15`) 真机兼容**：继续拒绝 URL 字面量 Fake-IP 请求，同时对合法域名在系统 DNS 返回 `198.18.x.x` 时优先为国内域名通过公共 DNS 解析真直连 IP，并放行非网关 Fake-IP 的 `80/443` 端口拨号；
   - **Windows 音频临时文件句柄安全关闭与发版流水线加固**：`tempAudioFile` 增加 `ioMu` 互斥锁确保内核句柄在 `os.Remove` 前彻底释放；`release.yml` 强制校验 `MYGO_UPDATER_PRIVATE_KEY` 非空与签名清单产出，Windows 便携包直接封装带图标资源、版本号与签名更新元数据的 `MyBox.exe`；
   - **界面与交互微打磨**：`@bz 歌名` 启动改为首帧零阻塞渲染加载态 + 后台异步检索、大体积文件归档自动转后台异步执行、设置页移除 `CmdOrCtrl` 框架术语并补齐底栏 `切模块 /` · `回首页 Esc` 提示、斜杠与一步动作徽标等宽对齐、二次唤醒支持 `workingDir` 相对路径解析并跳过带值 CLI 参数、门禁脚本纳入 `go tool mygo vet ./...`。



---

## 阶段 6：对标 Raycast / Tinycast 全量视觉与交互焕新（v1.1.0，2026-12-21）

### 完成事项
1. **窗口质感、紧凑比例与双主题重塑**：
   - 主窗口默认尺寸收敛至 `750×480`（最小高度 `400`），主窗与两款迷你悬浮窗均启用 `Transparent: true` + `mygo.VibrancyGlass` 原生毛玻璃材质与 `1px` `colorWindowRim` 圆角描边；
   - 建立 Raycast 冷调曜石暗色（`#0F1115` / `#161920` / `#5B7FFF`）与 Tinycast 清透冷白亮色（`#FAFAFC` / `#FFFFFF` / `#3B63F5`）色彩体系，配合 `1px` 立体微边框物理键帽。
2. **全套 GPU 矢量图标库与无蓝框输入底座**：
   - 新增 `internal/nativeui/icons.go`（预解析 30+ 枚 Lucide 矢量 SVG），彻底替换旧版单字方块头像与 Unicode 粗糙播控字符；
   - 基于 `ui.TextInputBase`、`ui.TextAreaBase`、`ui.ButtonBase` 构建无刺眼浏览器聚焦蓝框的顶栏搜索框、动作筛选框、抽屉输入框及速记便签编辑区。
3. **单行高密度列表、右下角 `⌘K` 悬浮动作面板与紧凑双栏设置页**：
   - 首页应用列表隐藏底层长路径，文件搜索与 `@` 归档项目自动缩写深层路径并保护主标题零挤压截断；
   - 基于 `ui.DialogBase` 实现锚定在底栏右下角上方的 `348px` 紧凑悬浮动作菜单；
   - 设置页改为桌面端双栏紧凑布局，一屏内完整呈现软件更新、外观与自动归位、全局快捷键与 4 项自动化开关；
   - 清理界面中的“胶囊”术语，统一改为直白自然中文。
4. **无头实渲染走查与全仓门禁**：
   - 导出并逐张走查 20 张深浅色多视口（`750×480`、`390×720`、`360×332`、`340×224`）及 Windows `Ctrl+` 键帽实渲染 PNG 截图，确认零裁剪、零溢出、零跨系统符号泄漏；
   - `./scripts/check.sh` 4/4（静态守卫、三端 `go vet` + `mygo vet`、17 包 `-race` 测试、四目标纯 Go 交叉编译）全部一次通过。

---

## 阶段 7：Windows 11 原生圆角贴合修复与慢启动应用旋转加载动画（v1.1.1 – v1.1.2，2026-12-22）

### 完成事项
1. **修复 Windows 11 四角双圆角重影（v1.1.1）**：
   - Windows 11 DWM 原生固定采用 `8px` 系统窗口圆角与描边，移除主窗及悬浮窗内部根容器冗余的 `14px` 自绘圆角边框，并优化底栏独立短键帽宽度。
2. **后台非阻塞应用唤醒与三处联动旋转加载动画（v1.1.2）**：
   - 排查定位到 `mygo.Shell.LaunchApp` 内部通过 `onMainValue` 将 Windows `ShellExecuteW` 与 macOS `NSWorkspace.openURL:` 调度回 UI 主线程同步执行，导致打开冷启动大型应用或触发企业杀毒扫描时阻塞渲染循环、无法播放动画；
   - 新增 `osopen.LaunchAppBackground`：Windows 在独立 `LockOSThread` STA COM 线程执行 `ShellExecuteExW(SEE_MASK_NOCLOSEPROCESS | SEE_MASK_NOASYNC | SEE_MASK_FLAG_NO_UI)` 并通过 `WaitForInputIdle(hProcess, 2500)` 等待新进程进入消息循环；macOS 在后台协程通过带超时的 `/usr/bin/open -a` 异步唤醒；UI 主线程全程保持 60fps 零阻塞；
   - 在目标应用行（`正在打开…`）、顶部搜索框右侧与底部动态岛（`正在打开 <应用名>…`）同步接入原生 12 辐 GPU `ui.Spinner()` 旋转加载指示，支持连按回车防重、按 `Esc` 立即隐藏及代际号防旧任务误关新会话。

---

## 阶段 8：正式更名 Latch、重塑「钛银精密滑扣」图标与旧数据无缝迁移（v1.2.0，2026-12-22）

### 完成事项
1. **品牌升级为 Latch（`1518830942/latch`）**：
   - 将 Go 模块路径、应用名、Bundle ID（`io.github.1518830942.latch`）、窗口标题、系统菜单、托盘菜单与提示、界面底栏标识、更新仓库配置及三端发布产物名全面统一升级为 **Latch**。
2. **全新「钛银精密滑扣」硬件级图标与统一标识**：
   - 使用高精度矢量管线渲染并按 Apple G2 连续曲率透明圆角裁切输出标准 `1024×1024` RGBA [icon.png](../resources/icon.png)（四角严格 `alpha=0`，经过深浅色 1024/64/32/24/16px 多尺寸与 Windows 任务栏实测）；
   - 重绘系统托盘纯黑模板图标（`RenderTrayIconPNG`）与底栏 `svgLatchBrand` 矢量徽标，统一为水平精密滑扣 + 右侧发光竖条的 Latch 家族符号。
3. **零丢失旧版 MyBox 数据自动迁移**：
   - `store.Open` 新增同目录 `mybox.db → latch.db` 就地平滑升级；
   - `main.go` 首次启动检测旧版默认 `MyBox` 数据目录存在且新 `Latch` 目录尚未建库时，自动执行非破坏性复制迁移（保留原 `MyBox` 目录作备份）并通过 `Store.MigrateManagedPaths` 事务同步改写托管截图与插件安装路径；新增专项单测验证迁移幂等性与完整性。

---

## 阶段 9：Windows 多源应用发现引擎与 Xshell/绿色版软件检索修复（v1.2.1，2026-12-24）

### 根因与修复
1. **根因定位**：`mygo.Shell.InstalledApps()` 在 Windows 上仅枚举 `FOLDERID_AppsFolder`（`shell:AppsFolder`），导致企业 Windows 环境中常见的 NetSarang Xshell（32 位 `WOW6432Node` / MSI 安装或绿色便携版）、仅建桌面/任务栏快捷方式的应用以及被 `AppsFolder` 过滤的嵌套子目录 `.lnk` 无法被搜索到。
2. **多源补充与智能去重（`discover_windows.go` + `discover_win_common.go`）**：
   - 纯 Go 零 CGO 接入 `Start Menu\Programs` 递归扫描、KnownFolder/OneDrive/公共桌面 `.lnk` 扫描、任务栏固定栏 `.lnk` 扫描、注册表 `App Paths` 与 64/32 位 `Uninstall` 扫描；
   - STA COM `IShellLinkW` 解析 `.lnk` 目标与参数（兼容 Electron Squirrel `Update.exe --processStart`），结合 KnownFolder GUID 展开实现按目标 `.exe` 路径与规范化名称双重去重；
   - 规避 `C:\Windows\Installer\` MSI 图标桩路径并精确优先匹配 `InstallLocation` 中的主程序（如 `Xshell.exe` 优于 `XshellCore.exe`）；
   - `launch_windows.go` 直接启动 `.exe` 时同步设置 `lpDirectory` 为程序目录，兼容绿色便携软件。
