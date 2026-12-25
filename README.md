<div align="center">

# 小程序工作台 · WMPFWorkbench-go

**脱离微信独立运行、支持 MCP 的小程序工作台**

<p>
  <img src="https://img.shields.io/badge/platform-Windows%20%2F%20Linux%20x64-0078D4?style=flat-square" alt="platform">
  <img src="https://img.shields.io/badge/Go-1.23%2B-00ADD8?style=flat-square&logo=go" alt="go">
  <img src="https://img.shields.io/badge/MCP-57%20tools-7C3AED?style=flat-square" alt="mcp">
  <img src="https://img.shields.io/badge/license-Apache--2.0-blue?style=flat-square" alt="license">
  </p>

  **扫码登录 · 小程序搜索 · 独立启动 · 运行时调试 · 代码还原 · 包导出 · Agent 接入**      

> 非官方个人学习与研究作品，与腾讯、微信无任何关联。

> [!IMPORTANT]
> 本仓库及其他关联仓库的全部内容**仅供学习与研究使用**。若腾讯官方通过邮件或其他正式渠道联系，要求删除仓库或相关发行物，作者将主动、立即删除，不另行通知。使用本项目即表示你已充分了解相关风险，并对自己的行为完全负责。

</div>

---

## 它解决什么问题

做小程序方向的测试，流程往往被切得很碎：找入口用一个工具，调试换一个窗口，想拿代码又得另想办法。

**小程序工作台把这些步骤连起来——从扫码登录到看到代码，中间不需要换程序。** 它把 WMPF 运行时自产宿主化，让小程序脱离微信客户端也能打开和调试，并把全部能力开放成 MCP 接口供 Agent 直接调用。此项目的意义在于提出一个新的方向，为什么小程序逆向时必须要手工在微信中操作？是否可以直接脱离微信？是否可以完全接入agent实现真正的完全自动化？

<div align="center">

| 扫码登录 | 检索 | 独立启动 | 运行时调试 | 代码还原 | 包导出 | Agent 接入 |
|:---:|:---:|:---:|:---:|:---:|:---:|:---:|
| 微信扫码<br>账号仅存本机 | 在线 + 本地<br>离线可查 | 自带宿主<br>脱离微信 | 页面/请求/异常<br>可求值 | 加密包离线<br>还原工程 | 任意小程序<br>在线下载 | 57 个工具<br>MCP 开放 |

</div>

---

## 微信搜索（可选组件）

「微信」搜索来源依赖一个独立分发的外部程序，工作台**不内置、不自动下载**：

1. 前往 [wx-search-dist](https://github.com/yiyihuohuo/wx-search-dist) 下载最新发行版，按平台选对应包：`wx-search-*-win-x64.zip` 或 `wx-search-*-linux-x64.zip`。
2. 放置并授权：
   - **Windows**：解压得到 `wx-search.exe`，放到 `<安装目录>/data/bin/wx-search.exe`。
   - **Linux**：解压得到 `wx-search`（无扩展名），赋予执行权限并放到可执行文件同目录、`bin/` 或 `<dataDir>/bin`（默认 `~/.wmpf-lab/bin`），例如：

     ```sh
     chmod +x wx-search
     mkdir -p ~/.wmpf-lab/bin
     cp -f wx-search ~/.wmpf-lab/bin/wx-search
     ```

   - 两平台均可用环境变量 `WMPF_WX_SEARCH` 指定绝对路径；Linux 主程序还支持 `-wx-search <路径>` 参数显式指定。查找顺序为：`WMPF_WX_SEARCH` / `-wx-search` → 可执行文件所在目录及其 `bin/` → `<dataDir>/bin` → `<dataDir>/bin/versions/*` → `PATH`。
3. 重启工作台。搜索来源出现「微信」，MCP 的 `search_mini_programs` 多出 `source=wechat` 且成为默认来源。
4. 删除该文件并重启，微信来源会完全消失，不需要改任何配置。

**风险提示**：该组件调用微信客户端同源接口，使用的是你的真实登录态。服务端有风控，**高频、连续或批量调用可能导致账号被临时限制**。请按需单次搜索、保持间隔，不要用于批量数据采集。工作台内置 10 分钟关键词缓存以避免重复请求。**下载并安装即表示你已知晓并自行承担上述风险。**

若不需要该能力，跳过本节即可，工作台的其余功能不受影响。

---

## 界面预览

<details>
<summary><b>点击展开界面截图（13 张）</b></summary>

<div align="center">

### 运行概览
服务状态、会话状态与 MCP 配置一键复制

<img src="docs/images/wx_00.png" alt="运行概览" width="860">

<br><br>

### 扫码与账号
扫码登录后的账号状态与摘要信息

<img src="docs/images/wx_01.png" alt="扫码与账号" width="860">

<br><br>

### 搜索与打开
在线搜索小程序并选中结果独立打开

<img src="docs/images/wx_02.png" alt="搜索与打开" width="860">

<br><br>

### 在线搜索结果
关键词搜索返回 AppID、名称、类型与匹配方式

<img src="docs/images/wx_03.png" alt="在线搜索结果" width="860">

<br><br>

### 启动后的会话与目标小程序
左侧为工作台会话状态，右侧为运行中的目标小程序；两者并排展示，不重叠

<img src="docs/images/wx_04.png" alt="启动后的会话" width="860">

<br><br>

### 云函数捕获
展示真实函数名、参数、返回值与耗时，支持显式重放

<img src="docs/images/wx_05.png" alt="云函数捕获" width="860">

<br><br>

### Userscript
持久脚本保存后按 AppID 自动注入；列表内可点「修改」把脚本载入编辑器就地改源码（MCP 对应 `userscript.get` / `userscript.update`）

<img src="docs/images/wx_06.png" alt="Userscript" width="860">

<br><br>

### wx API 抓包
按 HTTP 语义展示请求/响应，支持筛选、排序、分页、批量删除与重放

<img src="docs/images/wx_07.png" alt="wx API 抓包" width="860">

<br><br>

### 路由地图
主包/分包路由、分类、搜索与导航控制

<img src="docs/images/wx_08.png" alt="路由地图" width="860">

<br><br>

### 敏感扫描
默认扫描当前小程序源码，支持规则编辑与 HTML 报告

<img src="docs/images/wx_09.png" alt="敏感扫描" width="860">

<br><br>

### MCP 工具面板
57 项工具可搜索、分组、逐项或批量开关

<img src="docs/images/wx_10.png" alt="MCP 工具面板" width="860">

<br><br>

### 运行日志
启动链、登录状态与错误诊断集中展示

<img src="docs/images/wx_11.png" alt="运行日志" width="860">

<br><br>

### 关于
版本、主题切换与免责声明

<img src="docs/images/wx_12.png" alt="关于" width="860">

</div>

</details>

---

## 快速开始

### 1. 依赖

| 依赖 | 说明 |
|:---|:---|
| Windows 10/11 x64 / Linux x64 | 桌面端与 Linux 版分别提供，见下方 |
| **WMPF 运行时 5.10.7300.414** | **必需但不在本仓库分发**；Windows 与 Linux 运行库均可从专用仓库 [WMPF-Runtime](https://github.com/yiyihuohuo/WMPF-Runtime) 下载，详见下方 |
| Go 1.23+ | 构建登录服务与 MCP/GUI |
| Visual Studio 2022 x64 C++ 工具链 | 构建 Windows C++ 宿主与观测 worker（vswhere 自动查找） |
| WebView2 Runtime | Windows GUI 使用，系统通常已自带 |
| `wxapkg-dump.exe` | Release 包已内置；从源码构建需自行提供或配置 `dump_exe` |
| Chrome / Edge | GUI 打开 DevTools 时需要；系统默认浏览器用于最终展示页面 |

### 2. 运行时依赖（重要）

<details open>
<summary>本项目依赖一整套 WMPF 运行时（Windows 约 386 MB / Linux 约 345 MB），<b>不随主程序仓库或主程序 Release 分发</b>；已单独发布到 https://github.com/yiyihuohuo/WMPF-Runtime 的发行版包中。</summary>

**先澄清一个容易困惑的点：目录里有 `WeChatAppEx.exe`、`flue.dll`、`wxgame_client.dll` 等微信名字的文件，为什么还说"从应用宝 PC 获取"？**

WMPF 是微信团队开发的"小程序容器"引擎，以微信命名，但作为通用组件被打包进多个腾讯产品（微信桌面端、企业微信、应用宝 PC）。**同一套引擎，不同产品携带的版本不同**。本项目 `hostruntime/validate.go` 锁定了 5 个文件的 SHA-256（`flue.dll`、`wmpf_host_export_x64.dll`、`libamssdk.dll`、`pcyyb_sdk_dll.dll`、`WeChatAppEx.exe`），实测结果：

| 来源 | 校验结果 |
|---|---|
| 微信桌面端 4.2.0.52 RadiumWMPF（flue 2.5.8.26134） | 5 个文件全部不匹配 |
| 微信桌面端 3.x RadiumWMPF | 不匹配，且缺 3 个文件 |
| 企业微信 wmpf_Applet 2.1.4.x | 不匹配 |
| **应用宝 PC 的 `WmpfRuntime\5.10.7300.414\`** | **5/5 精确匹配** |

所以"应用宝"指的是**获取渠道**——只有这份 5.10.7300.414 能过校验并工作；文件名带 `WeChat` 是引擎产品命名，两者不矛盾。目录里的 `file_component.xml` 也标注了 `appClientId="UniWeChatWin"`、子插件 `PcYybSdk`（PC 应用宝 SDK），正是这套引擎被应用宝集成的证据。

**为什么必须是整目录，不是只拷几个 DLL**：`flue.dll`（201 MB）是 Chromium 级浏览器引擎，它启动时会拉起同目录的 `WeChatAppEx.exe`，并依赖图形栈（`libEGL`/`libGLESv2`/`vk_swiftshader`/`dxcompiler`）、资源包（`wmpf_resources.pak` 26 MB、各 `.pak`、`icudtl.dat`）。缺任何一项，renderer 起不来或 CDP 连不上。`validate.go` 只校验 5 个关键文件是**版本指纹**，但运行需要的是完整环境。

获取步骤（无需 Git LFS）：

1. 打开运行库专用仓库的发行版：https://github.com/yiyihuohuo/WMPF-Runtime/releases/tag/runtime-5.10.7300.414-full ；
2. 下载 Windows 发行版包 `WMPF-Runtime-5.10.7300.414-full.zip`（约 189 MB，解压后约 386 MB，含 `host\`、`runtime\` 及 `SHA256SUMS.txt`；完整包含 `flue.dll` 等大文件）；
3. 解压后在目录内执行 `sha256sum -c SHA256SUMS.txt` 校验；
4. 将 `host\` 与 `runtime\` 整体放到工作台根目录的 `runtime\5.10.7300.414\`，保持 `host/` 与 `runtime/` 结构不变。

也可以从应用宝 PC 安装目录中复制同版本目录，但发行版包更便于复现和校验。

没有该运行时，登录 / 搜索 / 源码还原可用，但 **独立启动与调试无法工作**。仓库 `.gitignore` 已排除 `runtime/`、`data/`、`dist/`、`build/`，这些运行态文件不会被提交。

</details>

### 3. Linux 运行库安装（Linux x64，可选）

Linux 版主程序（`linux/session`，发布包 `wmpf-gui-*-linux-x64.zip`）配套的运行时与 Windows 版同版本，但文件不同、不可混用，与 Windows 版一样通过 [WMPF-Runtime 发行版包](https://github.com/yiyihuohuo/WMPF-Runtime/releases/tag/runtime-5.10.7300.414-full) 分发：下载 `WMPF-Runtime-5.10.7300.414-linux-x64.zip`（约 152 MB，解压后约 345 MB，含 `host/`、`runtime/` 及 `SHA256SUMS.txt`，完整包含超过 100 MB 的 `WeChatAppEx`），无需 Git LFS。

安装步骤：

1. 下载并解压 Linux 发行版包，在解压目录校验完整性：

   ```sh
   sha256sum -c SHA256SUMS.txt
   ```

2. 将 `host/` 与 `runtime/` 整体复制到运行库根目录（默认 `/opt/wechat/RadiumWMPF`，即 `RadiumWMPF/` 下保持 `host/` 与 `runtime/` 结构）：

   ```sh
   sudo mkdir -p /opt/wechat/RadiumWMPF
   sudo cp -a host runtime /opt/wechat/RadiumWMPF/
   ```

3. 赋予可执行文件权限：

   ```sh
   sudo chmod +x /opt/wechat/RadiumWMPF/runtime/WeChatAppEx \
                /opt/wechat/RadiumWMPF/runtime/WeChatAppEx_sandbox \
                /opt/wechat/RadiumWMPF/runtime/crashpad_handler
   ```

4. 启动 Linux 主程序时默认读取 `/opt/wechat/RadiumWMPF`；若安装在其他位置，用 `-runtime` 指定该目录（程序会自动追加 `/runtime`）：

   ```sh
   ./wmpf-mcp -gui -runtime /opt/wechat/RadiumWMPF
   ```

未安装 Linux 运行时也能使用账号登录、目录检索、导出与离线解密；独立启动与调试需要该运行时。主程序自带 `wmpfhost`、`libwmpf_debug.so`、`libwmpf_jump.so`、`wx-dump`、`wxapkg-offline` 等 helper，首次启动会部署到 `<profile>/bin/versions/<version>/`，无需从运行库仓库单独获取。

### 4. 构建

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File native\build-release.ps1
```

脚本会先编译 C++ 宿主、Frida worker、wxapkg 工具并拷入 `native/internal/bundle/bin/`（`go:embed` 输入），再产出一个自包含的 **`wmpf-gui.exe`**：它同时提供桌面 GUI 与 MCP 服务（`-mcp stdio|http`）。`bundle/bin` 下的 exe 不入库，由构建脚本生成。

### 5. 使用

1. 运行构建出的 `wmpf-gui.exe`，在「运行概览」确认登录服务、MCP 服务均正常。
2. 在「扫码与账号」生成二维码，用微信扫码并在手机确认；账号保存到本机，每 5 分钟自动检查并按需更新票据。
3. 在「MCP 工具」查看工具列表、参数与启用条件；可搜索、分组、逐项或批量开关。禁用会同时约束发现与调用。
4. 在「搜索与打开」搜索小程序并选中结果独立打开；概览显示启动 / 登录 / 调试状态。可勾选「后台隐藏小程序窗口」，隐藏后仍可通过 CDP 调试。一次支持一个会话，默认最长 30 分钟。
5. 同一页面的「导出小程序包」区域可**导出任意小程序的完整 wxapkg**（输入 appid 或选中搜索结果，设置导出目录，可选版本类型 / 解包 / 美化）。导出为后台任务，界面显示真实的分包/文件进度；无需先成功启动该小程序。
6. 在概览复制 HTTP 或 stdio 配置给 Agent。推荐 HTTP，与 GUI 共用运行会话；stdio 会创建独立进程，共享账号与开关但会话独立。

> 端口：调试桥 `9421` / `62000`，MCP `18767`，登录服务 `18766`。端口占用时先停止服务并在概览更换后重启；启动日志会写明被占用的具体端口与占用情况。
>
> **MCP 监听地址**：在「运行概览 → 服务与端口」可选择 `127.0.0.1`（仅本机，默认）或 `0.0.0.0`（允许局域网访问）。保存后 MCP 服务会自动重启并立即按新地址监听。`0.0.0.0` 会把服务暴露到局域网，请确保 `mcp_token` 有效且仅在可信网络中使用；复制的 HTTP 配置仍以 `127.0.0.1` 为目标，跨设备访问时需手动改为运行机器的局域网 IP。

---

## 输入、坐标与鼠标占用

自动化点击默认**不移动系统鼠标、不抢焦点**，隐藏窗口同样可用：

| 路径 | 实现 | 适用 |
|:---|:---|:---|
| 元素点击 `applet.act(action="tap", ref/text=...)` | CDP `Input.dispatchMouseEvent` | 页面 WXML 控件（首选，不受 DPI 与窗口偏移影响） |
| 坐标点击 `tap_xy(coord_space="window")`，`input_mode=auto/message`（默认） | Win32 `PostMessageW` 投递给真正命中的渲染子窗 | 小游戏画布、原生标题栏/返回键/胶囊、原生菜单、原生确认弹窗（含「即将打开小程序」） |
| 坐标点击 `coord_space="webview"` 或 `input_mode="cdp"` | CDP 注入 | 只关心 WebView 内容、需要绕开窗口偏移时 |
| `input_mode="os"` | `SendInput` + 光标还原 | **默认禁用**；仅当 `WMPF_ALLOW_OS_INPUT=1` 且目标窗口位于该屏幕点最顶层时可用 |

`applet.screenshot` 返回的 `content_rect` 与 `geometry` 均为**窗口物理像素**（与 `tap_xy(coord_space="window")`、截图本身同一坐标空间），并附 `dpi_scale` 与 `viewport_css`。`geometry.stable=false` 表示活动 `page-frame` 未覆盖渲染区（页面过渡中或分屏布局），此时应按 `active_frame_rect` 使用相对坐标，或传 `require_stable=true` 让工具返回 `window_unstable` 而不是盲点。

`content_rect` 是 `window_physical` 坐标，不再随系统缩放比例漂移；外部工具（如 PowerShell/Python 的 `GetWindowRect`）若未声明 DPI 感知，看到的是逻辑像素，两者相差一个 `dpi_scale`。

---

## 诊断日志导出

**入口**：「关于」页 →「诊断日志」→「导出诊断日志（ZIP）」。选择保存位置后，会把最近一次启动失败会话打包成 ZIP；`failed_at`（支持多种时间格式）决定选取哪个会话，同秒时按文件 mtime、会话 ID 依次判定。

**包含文件**：`README.txt`、`manifest.json`（含全部文件清单、大小与 SHA-256；自身哈希按 sha256 字段填固定占位符时的规范化 JSON 计算）、`missing.txt`（仅缺失时）、`environment.json`、`runtime-files.json`、`bundle.json`、`processes.json`、`ports.json`、`events.jsonl`、`worker.json`、`failure.json`、`inputs/metadata.json`、`bridge.jsonl`、`attempt-2/worker.json`、`attempt-2/inputs/metadata.json`、`agent/*.log`、`devtools/*.log`、`ui-log.txt`。`environment.json` 记录 OS/架构、路径、环境变量覆盖、Runtime 指纹、bundle、进程、端口、sidecar 与账号摘要；`runtime-files.json` 记录 Runtime 全量文件的相对路径、大小、修改时间与 SHA-256，超过哈希预算时明确 `hash_complete=false`；`bundle.json` 记录 `data/bin` 下 exe/dll 的哈希；`processes.json` / `ports.json` 记录 tasklist 与 netstat 快照。`events.jsonl` / `bridge.jsonl` 优先取会话的 `observation/` 目录，不存在时回退到会话根目录；agent 日志按文件身份去重，时间窗为失败时间前 60 分钟到后 15 分钟。

**缺失容忍**：单个源文件或日志缺失、读取失败、超限时不会中断导出，原因写入 `manifest.json` 的 `missing_files` 与 `missing.txt`；其余文件照常打包。

**脱敏**：导出前移除 `uin`、`openid`、`unionid`、`sessionid`、`token`、`sign`、`cookie` 等账户标识与凭据（含 camelCase 键名及多键值 Cookie），并把本机路径替换为 `<APP_ROOT>` / `<TEMP>` / `<USER>`（大小写不敏感）；事件名、错误码和时间戳保留。

**大小限制**：整个归档最多 64 MiB；单个 agent / UI 日志只保留末尾 4 MiB 并标记 `truncated`；agent 日志最多 12 个，超出部分记入缺失清单。

---

## MCP 工具（57 个）

| 分组 | 工具 |
|:---|:---|
| 搜索与索引 | `search_mini_programs` · `get_app_detail` · `index` |
| 账号 | `login_status` |
| 运行时 | `launch` · `close_runtime` · `set_window_visibility` · `jump_mini_program` · `confirm_phone_dialog` · `platform.spoof` · `runtime_status` |
| 自动化 | `applet.inspect` · `applet.act` · `applet.batch` · `applet.recon` · `applet.screenshot` · `applet.trace` |
| 调试 | `cdp_local_targets` · `cdp_connect` · `cdp_select` · `cdp_evaluate` · `cdp_send` · `cdp.breakpoint` · `cdp_events` · `cdp_scripts` · `console.list` · `console.eval` · `fetch` |
| 网络 | `netlog` · `network` |
| 源码 | `decrypt_wxapkg` · `extract_api_surface` |
| 包导出 | `export_mini_program` · `export_status` · `package.resolve` |
| Userscript | `userscript.add` · `userscript.list` · `userscript.get` · `userscript.update` · `userscript.remove` · `userscript.enable` · `userscript.disable` · `userscript.reload` |
| 云函数捕获 | `cloud_capture.install` · `cloud_capture.list` · `cloud_capture.replay` · `cloud_capture.delete` |
| wx API 抓包 | `wxapi.capture` · `wxapi.list` · `wxapi.replay` · `wxapi.delete` |
| 路由 | `route.list` · `route.navigate` · `route.guard` |
| 敏感扫描 | `scan.rules` · `scan.run` · `scan.report` |

完整参数说明见 [MCP 工具说明](docs/MCP工具说明.md)。源码有两条路：`decrypt_wxapkg` 离线还原本机已有的 `wxapkg`；或经 `cdp_events` 取 `scriptId` 后用 `cdp_scripts` 分页读取运行时明文。`Page.getFrameTree` 因当前引擎已确认的崩溃问题明确禁用。

**任意小程序包导出**：`export_mini_program` 通过本地授权会话远程下载完整 `wxapkg`（按 `appid` 或 `username`，可选正式/体验/开发/预览版，可连带解包还原工程）。任务是**异步**的：提交立即返回 `task_id`，用 `export_status` 轮询进度与结果；进度为真实数据（来自 sidecar 事件流的分包/文件计数，而非估算）。该能力依赖 `wx-dump` sidecar（见 [REFERENCES.md](docs/REFERENCES.md)），并与"能否独立启动"无关——即使启动失败，只要远端有包仍可导出。

---

## 已知限制

- WMPF Runtime 版本与文件 SHA 精确绑定，其他版本不能替代；请从专用运行库仓库获取匹配版本，Windows 与 Linux 运行库不可混用。
- 部分小程序的 worker、插件与媒体能力以实际兼容情况为准；还原产物是运行时结果，不等同官方工程。
- 系统级对话框（文件选择/保存）、输入法候选、以及依赖真实光标坐标的控件不在自动化范围内；`input_mode="os"` 默认关闭。
- 页面切换瞬间的窗口截图可能包含过渡帧；用 `geometry.stable` 或 `require_stable=true` 判定，避免按旧坐标点击。
- 支持 Windows x64 与 Linux x64；Windows 端依赖 WebView2，两端独立启动与调试均需对应平台的 WMPF Runtime 与 `wx-dump` sidecar。

---

## 工程结构

```text
WMPFWorkbench-go/
  native/cmd/workbench-gui      单 exe：桌面 GUI + 内嵌 MCP 服务（stdio / HTTP）
  native/internal/launch        启动输入（登录票据与启动参数）准备
  native/internal/hostruntime   自产会话生命周期管理
  native/internal/bundle        内嵌 helper（go:embed，不入库）
  native/worker                 C++ Frida 观测 worker 源码
  native/services/login         Go 登录协议 / HTTP / 数据库
  hostcpp/                      C++ 自产宿主源码与构建脚本
  vendor/KillWxapkg/            Ackites/KillWxapkg (MIT) 离线解密源码
  tools/                        启动观测、调试桥与验证脚本
  data/ dist/ build/ out/       运行态与构建产物（.gitignore 排除，不提交）
```

## 致谢

感谢 [LINUX DO](https://linux.do/) 社区提供开放、友善的技术交流平台。

## 开源协议

本项目采用 **Apache-2.0** 授权（见 [LICENSE](LICENSE)、[NOTICE](NOTICE)）：可自由使用、修改、分发（含商业用途），并附带明确的专利授权；要求是保留版权声明、许可文本与 `NOTICE` 归属声明，修改文件需注明变更。

第三方依赖各自遵循其原许可：Frida 为 LGPL-2.1（静态链接，见 [FRIDA_RELINK.md](docs/FRIDA_RELINK.md)），KillWxapkg 为 MIT，其余见 [THIRD_PARTY_NOTICES.md](docs/THIRD_PARTY_NOTICES.md)。下方「免责声明」是使用责任声明，不构成对许可条款的额外限制——两者冲突时以 [LICENSE](LICENSE) 为准。

## 第三方组件与许可

本项目依赖 Wails v2（MIT）、gorilla/websocket（BSD-3）、MCP Go SDK（MIT）、modernc.org/sqlite（BSD-3）、**Frida（LGPL-2.1+，静态链接进观测 worker）**、KillWxapkg（MIT）、[wx-dump](https://github.com/yiyihuohuo/wx-dump)（授权登录与在线包导出的 sidecar；原始版本仓库已无法访问）等。完整清单见 [REFERENCES.md](docs/REFERENCES.md)，许可义务见 [THIRD_PARTY_NOTICES.md](docs/THIRD_PARTY_NOTICES.md)，Frida 的 LGPL 对应源码与可重链接指引见 [FRIDA_RELINK.md](docs/FRIDA_RELINK.md)。分发二进制前请自行核对相应许可义务。

## 隐私

本项目不上传任何账号、票据或日志。运行时的 `data/`（账号库、配置、会话）仅保存在本机且已被 `.gitignore` 排除。界面只显示脱敏后的账号标识，不提供完整 OpenID 复制入口；票据在会话结束时清理，操作日志对账号与 token 做脱敏。

---

**免责声明**

1. 本软件仅供个人学习、研究与安全技术交流使用，不得用于商业用途或任何非法目的。
2. 使用本软件分析的小程序、应用与数据，须为本人所有或已获得权利人明确授权；未经授权不得抓取、复制、存储或传播他人数据与个人信息。
3. 使用本软件应自行遵守《中华人民共和国网络安全法》《数据安全法》《个人信息保护法》等法律法规以及微信、腾讯的服务条款。因违规或不当使用产生的一切后果由使用者自行承担，开发者不承担任何直接或间接责任。
4. 本软件按「现状」提供，不附带任何明示或默示担保；使用前应自行评估风险并做好数据备份。
5. 本仓库及其关联仓库（含 `wx-search-dist`）的全部内容仅供学习研究使用。**若腾讯官方通过邮件或正式渠道联系要求删除，作者会主动删除仓库与发行物。**
6. **下载、安装、运行或以任何方式使用本项目的任何产物，即代表你已充分阅读并同意本声明，并对自己的行为与由此产生的一切后果完全负责。**

## 交流与反馈

- **公众号**：荧惑安全（工具更新、技术文章与问题答疑）
- **qq群**：1130438692

提问题或功能建议，欢迎在公众号留言。提交 Issue 前建议先查阅 [MCP 工具说明](docs/MCP工具说明.md) 与已知限制。

<div align="center">

<sub>小程序工作台 · 登录、独立启动、CDP 调试与离线解密的一体化工作台</sub>

</div>
