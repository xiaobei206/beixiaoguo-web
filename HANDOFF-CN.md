# 贝小果交接索引

## 2026-12-18 · v0.1.55 通用接力协议 v1（源码提交，CI / N1 实测待确认）

- N1 Go 局域网桥接与 Android / iOS / TV 共用协议字段：独立 `device_info/device_info_ack`；播放请求附带 `seriesTitle`、`senderName`、`senderDeviceId`、`senderDeviceType`、`senderPlatform`；回执返回 `state`、设备身份、剧名、集数和进度。
- TXT 缺失的 mDNS 服务仍进入待探测列表，TCP 探测受局域网 IP 校验、650ms 发现探测预算、连接超时和 8KiB 行长度限制保护；探测连接只发送 `device_info`，不会触发播放。
- N1 根据 `transferId` / 目标 ID 核对播放回执；接收端提供 `state` 时，只有 `playing` 算成功，重复/取消/失败状态不会被错误显示为成功。进度上限与 Android/iOS 统一为七天。
- 网页发送端增加浏览器平台、类型、名称与稳定本机 ID 元数据；接力成功回显优先采用接收端实际消息，并在收到确认后才暂停本机播放器。
- 此提交不等于 CI 已通过，也不等于 N1 已安装。需检查 Go race 单测、JS 语法/UI 冒烟、ARM64/AMD64 构建和真实设备互通。


| 文件 | 用途 |
|---|---|
| [README.md](README.md) | 项目定位、N1 安装和更新说明 |
| [docs/architecture.md](docs/architecture.md) | 架构、API、内存策略、CENC 与 TV 接力方案 |
| [DEVELOPMENT-LOG-CN.md](DEVELOPMENT-LOG-CN.md) | 累计开发日志 |
| [VERSION](VERSION) | 当前项目版本 |

## 当前状态

- **v0.1.41 修复候选正在 PR #1 中验证**：版本号提升至 0.1.41；除上一轮 v0.1.40 的 Route B、WASM 发布门禁、缓存/并发、CENC 只读、CSRF 与 N1 回滚修复外，本轮补齐 Range/HEAD 语义、HTTPS 反代 Origin、首装失败自启清理、播放器状态清理及排行榜默认筛选一致性。
- PR #1：Route B 可选播放路线与本轮稳定性修复。当前仍为 open PR；未合并 main、未创建正式 Release、未安装到 N1。CI 需以最新提交对应的 GitHub Actions 结果为准。
- v0.1.39 的 Route B 仍保持浏览器本地显式选择，默认使用 N1 兼容代理；Route B 依赖 CDN CORS Range。CF Next 的设备验证不能替代 N1 Web 的实机验收。
- 发布后需通过现有 N1 更新器安装 ARM64 包并重启，再核对 /api/v1/health 与网页页脚均为 0.1.41；之后分别验收默认代理与 Route B 主源/备源。



- **历史记录：v0.1.38 / openhongguo v1.0.8**：Go require/replace 已更新到自有 SDK v1.0.8（tag commit `1868fed07a6cbeb72fbef76d0730d89d7476ecde`）；同步网页页脚、CSS/JS 缓存参数、Go 默认版本及根目录 VERSION。正式 Release、CI 与 N1 实机安装需以本次 Actions/Release 结果复核。
  - SDK v1.0.8 增加 HEVC VPS/DPB 感知的 level 归一化，避免高参考帧 HEVC 流因 level 低估而无法解码。
  - 保留 MiniReel 独立播放身份、两小时缓存、V5 VideoTab 优先/有界回退、详情/分集链路、CENC/Range、缓存、预热和电视接力。
  - GitHub Release 不代表 N1 已安装；发布后仍须通过更新器替换 ARM64 二进制、重启，并核对网页页脚与 `/api/v1/health` 的版本，使用原失败内容实测。


- **v0.1.36 已正式发布（openhongguo v1.0.6）**：Go module 与 replace 指令均固定到自有 SDK v1.0.6；静态页脚、CSS/JS cache key、Go 默认版本及根目录 VERSION 统一为 0.1.36。详情/排行/弹幕签名映射和 VideoTab 优先播放、有界回退由 SDK v1.0.6 提供。
  - CI [#47256817221](https://github.com/xiaobei206/beixiaoguo-web/actions/runs/47256817221) 与 Release [#47256817267](https://github.com/xiaobei206/beixiaoguo-web/actions/runs/47256817267) 均成功。
  - [v0.1.36 Release](https://github.com/xiaobei206/beixiaoguo-web/releases/tag/v0.1.36)；N1 ARM64 包：[beixiaoguo-v0.1.36-linux-arm64](https://github.com/xiaobei206/beixiaoguo-web/releases/download/v0.1.36/beixiaoguo-v0.1.36-linux-arm64)，AMD64 包：[beixiaoguo-v0.1.36-linux-amd64](https://github.com/xiaobei206/beixiaoguo-web/releases/download/v0.1.36/beixiaoguo-v0.1.36-linux-amd64)，校验文件：[SHA256SUMS](https://github.com/xiaobei206/beixiaoguo-web/releases/download/v0.1.36/beixiaoguo-v0.1.36-SHA256SUMS.txt)。
  - 安装到 N1 需通过现有更新器替换服务二进制并重启；随后核对网页页脚和 `/api/v1/health` 的 version 都是 0.1.36。GitHub Release 不会自动替换 N1 上已安装的程序。

- **v0.1.34 已正式发布（旧包的网页标记仍为 0.1.28，已由 v0.1.35 修正）**：Release workflow Run [#47160411449](https://github.com/xiaobei206/beixiaoguo-web/actions/runs/47160411449) 成功；独立 CI Run [#47160411452](https://github.com/xiaobei206/beixiaoguo-web/actions/runs/47160411452) 成功。正式 Release：[v0.1.34](https://github.com/xiaobei206/beixiaoguo-web/releases/tag/v0.1.34)。ARM64/AMD64 与 SHA256 资产均已发布。用户已报告安装 v0.1.34；该版本静态 HTML 仍写 0.1.28，现应升级至 v0.1.35。

### 2026-12-04：网页剧集详情调用链与原生客户端对齐

- 用户报告：Android/iOS 更换匿名身份后已恢复播放，但 Cloudflare 与 N1 Web 仍有故障。
- 源码对照：原生 Android/iOS 详情页使用 `GetSeries` + `ListEpisodes`；原 N1 Web `seriesDetail` handler 仍用 `GetSeriesBatch`。
- 已提交代码：`eb4dc1cc7237c96ef73a39c4ce4393ac8e9c876a`；该代码提交的 CI Run [#47159272190](https://github.com/xiaobei206/beixiaoguo-web/actions/runs/47159272190) 已成功，交接文档提交 CI Run [#47159577505](https://github.com/xiaobei206/beixiaoguo-web/actions/runs/47159577505) 也已成功。N1 Web 详情 handler 现先调用 `GetSeries`，再调用 `ListEpisodes`，保留 `{series, episodes}` JSON contract。
- 错误处理对齐 Android：若仅分集请求返回 `sdk.ErrAnonymousLimited`，保留 series 并返回空 episodes；剧集详情自身失败、网络/限流/验证等其他分集错误仍向上层返回，不会伪装成空列表。
- 新增 Go 单测覆盖调用顺序、响应字段、匿名空分集容错、其他分集错误传播、剧集缺失时跳过分集调用。
- 原 `series-detail` API 缓存 TTL 为 24 小时；缓存保存在 N1 服务进程内存。部署新二进制时应重启服务，进程重启会清空旧 API cache。
- v0.1.34 的代码修复已发布并由用户安装，但前端页脚和资源缓存键漏同步；v0.1.35 已补齐。用户升级至 v0.1.35 后，应先核对 `/api/v1/health` 的 `version` 与网页页脚均为 0.1.35，再用原失败作品检查详情、分集和播放。

- **0.1.32 目标（2026-12-03）**：Go SDK 固定升级到自有 openhongguo v1.0.5，并新增 N1 服务进程级手动匿名身份更换；播放接口遇到 HTTP 200 + 业务码 110001 时，SDK 保留既有有上限的自动身份轮换；手动 ResetDevice 采用失败回滚。非播放 API 同码不触发自动轮换。
- 本轮只更新维护仓库代码、Go 测试和 ARM64/AMD64 Release；GitHub Release 不会自动替换 N1 上的 /usr/bin/beixiaoguo。发布后需通过既有 N1 更新脚本/更新器安装新二进制，并在真实 N1 上复测原失败剧集。
- 用户报告的共同错误在 Android trace 中已确认是播放详情接口业务错误（HTTP 200、125-byte JSON、110001），不是媒体 CDN Range/CENC 阶段；N1 此前版本仍锁定 v1.0.3，尚未实测 0.1.31 二进制。

- **0.1.28（开发完成，待 CI/Release）**：继续精修弹窗右上角关闭按钮：去掉圆圈外侧的方形粉色焦点框，把粉色直接放到圆形边框上；聚焦时也仅改变圆形边框颜色。保留 0.1.27 的正圆和居中 X 样式，播放、全屏与切集不变。

- **0.1.27（开发完成，待 CI/Release）**：修复详情、安装、投屏和设置弹窗右上角关闭按钮在 iOS 上外圈变椭圆、叉号视觉偏心的问题。统一禁用原生按钮外观、固定 34×34px 正圆、清除内边距，并用 CSS 双线绘制居中的叉号；增加 UI 冒烟断言。播放、全屏与切集逻辑不变，仍需真实 iPhone/iOS Safari 验收。

- **0.1.26（开发完成，待 CI/Release）**：修复系统全屏入口。恢复桌面浏览器原生视频控件的全屏按钮；自定义系统全屏按钮使用标准 Fullscreen API，并兼容 WebKit 前缀；iPhone 改走视频元素 `webkitEnterFullscreen()` 原生全屏，监听进入/退出事件同步按钮和关闭操作。增加桌面标准 API、视频元素回退与 iPhone 原生全屏自动化覆盖；仍需桌面及 iPhone 实机验收。

- **0.1.25（开发完成，待 CI/Release）**：网页全屏默认隐藏顶部控制栏，点按画面唤出、约 3.5 秒无操作自动收起；工具栏浮层化、不再挤占画面高度，同时隐藏底部状态行。保留触摸切集与长按临时倍速，需手机横屏验收。

- **0.1.24（已发布，CI/Release 全部成功）**：针对 0.1.23 实测仍显示按钮，改为 JS 同步切换导航栏 hidden 属性、CSS 强制隐藏，并为 CSS/JS 加版本参数破缓存；UI 冒烟已验证进入全屏隐藏、退出全屏恢复。需用户在手机网页全屏实测。\n- **0.1.23（已发布，CI/Release 全部成功）**：网页全屏隐藏上一集 / 下一集按钮，给横屏视频释放纵向空间；上滑 / 下滑切集保留，退出全屏恢复按钮。需浏览器实机确认横屏布局。\n- **0.1.22（已发布，CI/Release 全部成功）**：针对 iOS 锁屏灰色封面，将详情页已加载的封面在浏览器内存中转为 512×512 JPEG 数据图，附显式尺寸和 MIME；保留 N1 代理绝对 URL 备用，并在详情封面稍后加载时刷新锁屏元数据。需用户在真实 iPhone 锁屏验收。
- **0.1.21（已发布）**：接入 Media Session 锁屏媒体信息与原生控制，显示当前短剧名称和集数；支持播放/暂停、上一集/下一集、进度跳转；切集更新元数据，关闭播放器清理残留信息。

- **0.1.18（已发布）**：移除播放画面常驻手势说明和长按文字遮罩，移除工具栏额外的按住 2× 按钮；修复 touchmove 取消长按却同时阻断上/下滑切集的回归。保留直接长按视频临时 2× 与松手恢复。

- **0.1.20（已发布）**：恢复独立画中画入口并增加 iOS standalone 能力检测与 Safari 提示；修复 PiP 页面辅助按住 2× 未绑定的问题；播放状态随真实倍速事件即时刷新，覆盖 3×、临时 2× 与恢复。CI、UI 冒烟测试、ARM64/AMD64 构建及正式 Release 均成功。
- **0.1.19（已发布）**：修复搜索结果封面 URL 丢失；用户主动浏览目录、搜索、榜单、新剧与热搜时对已返回批次全量并发预取封面。
- **0.1.18（已发布）**：移除常驻手势说明与长按遮罩，修复触摸滑动取消长按时误阻断上下滑切集。

- **0.1.16（已发布）**：新增独立网页全屏，避免依赖浏览器原生 Fullscreen API；原入口保留为系统全屏，补充 Esc/退出操作、移动安全区布局与自动化冒烟测试。

- **0.1.15（已发布）**：修复部分作品详情偶发请求失败，合并作品详情与分集为单次 SDK 上游请求，增加失败重试入口和前端交互回归测试。

- **0.1.14（已发布）**：修复首页初始化中断，首次打开自动加载推荐列表；修复右上角设置按钮无响应；增加浏览器启动冒烟测试，验证首页首次目录请求和设置弹窗入口。

- **0.1.13（已发布）**：右上角新增运行时缓存/预热设置；图片 RAM 224MiB + 4GiB 闪存可调，RAM 闲置 7 天淘汰、闪存默认 90 天 LRU；API RAM 64MiB / 4096 条，文字只驻留 RAM、重启后由预热重建；启动与每小时预热 6 个发现频道、排行榜、当日上新各 100 条及热搜；后台 API 1 槽/10 秒超时/1.2 秒间隔、图片 2 槽/15 秒超时；播放期间暂停、前台优先、设置无需认证（按家庭 LAN 使用）。需 CI、发布以及 N1 实际启动/播放抢占验收。

- **0.1.12（已发布）**：图片缓存扩为 224 MiB RAM + 1 GiB 持久缓存，采用 RAM → 磁盘 → CDN 读取顺序，30 天 LRU、服务重启复用、CDN 故障旧图兜底；图片 8 并发/64 排队，片库 API 4 并发/24 排队；health 暴露缓存容量与队列指标。

- **0.1.11**：修复媒体 CDN 返回空/短 Range 正文却带有效 `Content-Range` 时，媒体代理仍提前向浏览器提交 200/206 的问题；先核验长度并预读首段，坏节点自动切换备用源。SDK V5 空响应兜底已在固定依赖中并有 SDK 回归测试。

- **0.1.10**：修复高频切换栏目/筛选/分页导致过期请求积压；浏览器取消旧列表 fetch，服务端并发名额等待纳入 25 秒总超时，排队超时返回 504。新增队列截止时间测试，需在 N1 实机复测。

- **0.1.9**：N1 / iStoreOS 改用原生 procd 服务，程序安装到持久化 `/usr/bin/beixiaoguo`，开机自动启动；异常退出无限重试，并增加每 15 秒一次、连续失败 3 次触发重启的健康监控。日志留在 OpenWrt RAM 日志缓冲。
- **0.1.8**：修复顶部搜索按钮在窄屏被压缩后文字竖排；按钮固定宽度、不换行，输入框弹性缩放。

- **0.1.7**：多季短剧详情页通过新增 seasons API 列出全部季，当前季高亮、已上线季可点选切换、无可用剧集的季置灰；季列表异步加载且可重试。
- **0.1.6**：首次打开发现、搜索、排行榜和新剧时主动逐页预载，目标至少 100 部；每页返回即追加渲染，达到目标后按滚动位置续载；封面独立懒加载。保留真实筛选 TAG、游标、缓存和去重。上游不足 100 部时以接口实际返回为准。

- **0.1.4**：红果 HEIC 封面优先请求官方 JPEG CDN 变体；只接受有效 JPEG 文件头用于变体响应，失败回退原始 URL，使用现有 RAM 缓存。CI 自动化通过后仍需 N1 浏览器实机确认封面可见。

- **0.1.3**：N1 更新器按当前架构选择 SHA256 校验项，避免缺少另一架构文件时误报；校验失败不会停止旧服务。

- **0.1.2**：mDNS 分阶段解析与结束竞态修复；图片 CDN 重定向支持并增加可诊断日志。
- 播放器 / CENC Range 代理：第一版已接通，待 N1 实机播放验收。
- 图片代理：0.1.4 已加入官方 JPEG 变体和失败回退，待 Android/iOS 浏览器实机确认封面显示。
- 页面切换缓存、播放器倍速/切集/自动连播：第一版已接入，待实机验收。
- hongguoTV mDNS / protocol v1 一次性交接：Go 侧已接入，待同网段电视实机验收。
- HLS/DASH 与播放地址过期后的自动刷新：未实现。
- N1 实机运行和手机浏览器端到端验收：待完成。

## 发布流程

- 当前版本从根目录 VERSION 读取。
- 修改 VERSION 后，GitHub Actions Release 工作流会测试、交叉编译、创建 vX.Y.Z 标签并发布正式 Release。
- 正式 Release 附 ARM64、AMD64 二进制及 SHA256SUMS；N1 更新脚本通过 SHA-256 校验后部署到持久化 /usr/bin，并注册 /etc/init.d procd 服务。运行日志留在 RAM 日志缓冲。
- CI artifact 只用于临时构建验证，不再作为正式安装入口。

## 最近自动化验证

- v0.1.9 推送到 main 后，Release 工作流将运行 Go 测试、浏览器 JavaScript 语法检查、三个 Shell 脚本语法检查，以及 AMD64 / ARM64 交叉编译。
- 自动化通过不等于已在 N1 实机重启验收；以 Release 成功发布及后续 N1 重启测试分别确认。
