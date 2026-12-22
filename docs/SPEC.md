# Latch（原 MyBox）架构与交互设计规范（Clean-Slate Spec）

## 1. 产品定位与技术基线

- **产品定位**：跨平台纯原生个人桌面效率盒子（对标 uTools + Raycast + Everything 核心高频工作流），支持 **macOS / Windows / Linux**，常驻系统托盘，默认 **`Alt+Space`**（macOS 即 `⌥ Option + Space`，不与 Spotlight `⌘+Space` 冲突）秒级呼出与隐藏。
- **技术基线**：
  - **100% 纯 Go 零 CGO、零 WebView、零 Node.js**：基于 `github.com/egoist/mygo v1.0.0-beta.13` 原生 GPU UI（`mygo/ui`）、纯 Go 跨端音频流解码器（`mygo/audio` + `mp4`/`aac`/`flac`/`mp3`）、原生系统代理识别（`mygo/netproxy`）、纯 Go SQLite（`modernc.org/sqlite`）与纯 Go JS 引擎（`github.com/dop251/goja`）。
  - **应用内签名差分更新**：内置 `mygo.Updater` Ed25519 签名校验、增量 `.delta` 更新与启动失败自动回滚。

---

## 2. 交互与视觉准则（Super Input + 全键盘闭环）

1. **Super Input 超级指令框（唯一视觉与键盘中心）**
   - **直接输入**：默认检索已安装应用（含中英文双语别名、全拼/简拼、Alfred 前缀吸附、MRU 频次）与已启用插件触发词；零命中时自动提供「记为新待办」与「搜索本地文件」零死胡同兜底。
   - **`/` 斜杠切模块**（行首兼容中文输入法 `、` 与 `／`）：`/yy` 应用、`/wj` 文件搜索、`/gd` 部门归档、`/db` 待办、`/sc` 三端收藏、`/cj` 插件中心、`/gx` 检查更新、`/sz` 设置。
   - **`@` 唤起插件或锁定归档项目**：如 `@bz` B 站音乐、`@bq` 速记便签、`@官网改版` 直接筛选或投递至目标项目。
   - **内联上下文胶囊（零弹窗 Object-Action）**：拖入单/多文件、粘贴截图或粘贴抖音/知乎/小红书分享文案链接，自动生成行内胶囊并列出一步回车推荐动作（如自动递增版本号归档到项目、一键挂载为待办、去重收入收藏夹）；支持二段 `Backspace` 防误删、`⌘Z`/`Ctrl+Z` 还原链接文本、`⌘⇧V`/`Ctrl+Shift+V` 纯文本粘贴。
2. **全键盘闭环与分层快捷键隔离**
   - 列表行采用**单轴无框高对比扁平行**（去除每行卡片边框与行尾杂乱按钮墙），使用 `ui.NewSelector` 实现方向键 `0` 节点重建。
   - 统一快捷键：`↑/↓` 选行、`↵` 主动作、`⌘↵`/`Ctrl+Enter` 次动作、`Tab` 或 `⌘K`/`Ctrl+K` 打开可拼音筛选的**动作面板**、`⌘1~9`/`Ctrl+1~9` 直达前 9 项、`⌘C`/`Ctrl+C` 复制当前项路径或链接、`⌘⌫`/`Ctrl+Backspace` 删除待办/收藏、`⌘Z`/`Ctrl+Z` 7 秒内真撤销、`Esc` 逐层退回（浮层 → 抽屉 → 插件 → 清空胶囊/输入 → 收起窗口），失焦超过设定时长下次呼出自动回到首页。
   - 键帽与系统词按平台自动切换（macOS `⌘`/`⌥`/`访达`、Windows `Ctrl+`/`Alt+`/`资源管理器`、Linux `Ctrl+`/`Alt+`/`文件管理器`）。
3. **底部动态岛状态栏（`1 主 + 1 副 + N`）**
   - 统一仲裁错误提醒、1.8 秒操作回执、应用更新进度、文件索引进度与后台音乐播放状态；390px 窄屏自动弹性省略，绝不挤压右侧快捷键提示。

---

## 3. 七大核心模块与洁净分层结构

```text
latch/
├── main.go                         # 过滤 -psn_ 参数、run() 保证 defer 刷盘清理、WhenReady 后异步预热
├── mygo.json                       # 跨平台打包与签名更新配置（linux.webview = false）
├── builtin-plugins/
│   ├── bili-music/                 # 首方 JS 插件：B 站音乐搜索 + 纯 Go 音频流迷你悬浮播放器
│   └── quick-notes/                # 首方 JS 插件：速记便签 + 双向实时同步置顶悬浮便签
├── internal/
│   ├── snapcache/                  # 偶稳态 Seqlock 快照镜像、无锁查询缓存、panic 安全 SingleFlight
│   ├── store/                      # SQLite WAL 读写分离、URI 安全转义、Migration、GetSetting/SetSetting
│   ├── netutil/                    # 国内强制直连 + mygo/netproxy.System 系统代理 + 防 SSRF + 三端分享口令解析
│   ├── osopen/                     # 跨平台唯一安全打开/定位/启动器（零 cmd /c，兼容虚拟路径）
│   ├── pinyin/                     # 汉字多音字全拼/简拼预构建、64 位字符掩码拒筛、封顶模糊打分
│   ├── media/                      # 127.0.0.1 随机端口 + 32B 随机 Token 本地媒体与图标内存缓存服务
│   ├── service/
│   │   ├── settings/               # 原子配置快照、全局热键改绑回滚、开机自启联动
│   │   ├── updater/                # MyGo 签名差分更新、进度回调、启动确认回滚与便携版发布页兜底
│   │   ├── apps/                   # 应用枚举、纯 Go .app 本地化解析、跨端双语别名、前缀吸附、非阻塞图标缓存
│   │   ├── filesearch/             # 64 位字符位图索引、相对路径排除、CRC32C 二进制快照 + WAL、实时目录监听
│   │   ├── vault/                  # 部门/项目目录绑定、平铺真实多版本文件、O_EXCL 零覆盖归档与事务回滚
│   │   ├── todo/                   # 待办/已完成双态、托管截图与外部原文件严格隔离、真撤销恢复
│   │   ├── favorites/              # 抖音/知乎/小红书口令链接与书签 HTML 导入、去重归一化、满 7 天积灰提醒
│   │   └── plugins/                # Goja 沙箱、单调时钟超时中断、权限白名单、B 站音频流与 mygo/audio 播放引擎
│   ├── desktop/                    # 单实例锁、托盘（含左键单击）、精简系统菜单、面板显隐与文件拖入钩子
│   └── nativeui/                   # 暖灰双色主题、Super Input、动作面板、动态岛、7 大视图、悬浮窗与 E2E 真人仿真测试
└── scripts/
    └── check.sh                    # 架构与安全机械守卫、三端 go vet、全包 -race 测试、三端交叉编译
```
