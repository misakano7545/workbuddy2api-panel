# X-Device-Token 外部供给与接入（社区方案）

WorkBuddy 5.13.x 桌面端在登录、刷新、对话等第一方请求都带 `X-Device-Token`（`v3:...`，
1.2–1.3 KB）。本仓库**不内置、不下载、不分发**官方 `native/turing-sdk` / Node / Wine，
也不伪造令牌：令牌由外部供给器调官方 SDK 生成，按下面的方式交给网关。

> 仅用于个人自用、本人合法授权的账号。令牌是设备凭据：不要提交、截图或贴到公开 issue。
> 真机 `v3:` 令牌约 1218–1250 字节，仓库上限 4096 字节（只接受单行可见 ASCII）。

## 1. 供给器脚本

`scripts/device-token/generate.cjs` 用官方 SDK 生成一枚令牌并（原子）写文件，
或直接 `PUT` 到面板 API。每次运行只取一枚，外部每 3–4 分钟执行一次（官方约 5 分钟刷新）。

```bash
# 写文件（网关侧配 upstream.device_token_file 指向它）
node scripts/device-token/generate.cjs \
  --sdk /path/to/resources/app.asar.unpacked/native/turing-sdk \
  --out /var/lib/workbuddy/device-token.txt

# 写到文件同时推送到面板（按号推送加 --uid；不加为全局）
node scripts/device-token/generate.cjs --sdk <sdk> --out <file> \
  --push http://127.0.0.1:7863 --api-key <面板 api_key> --uid <uid> --ttl 600
```

参数：`--channel 109144`（CN 默认）、`--product WorkBuddy`、`--version 5.13.2`、
`--timeout-ms 15000`。也可以用环境变量 `WB_TURING_SDK_DIR` 等。脚本只打印令牌长度，不打印正文。

### Windows（最简单）

1. 找到已安装的官方 WorkBuddy 的 `resources\app.asar.unpacked\native\turing-sdk`
   （`index.cjs` + `build/Release/TuringShieldSDK.dll`）。
2. 不装 Node 也能用桌面端自带的 Electron 以 Node 模式跑：
   ```powershell
   $env:ELECTRON_RUN_AS_NODE = "1"
   & "C:\path\to\WorkBuddy-app.exe" scripts\device-token\generate.cjs `
     --sdk "C:\path\to\resources\app.asar.unpacked\native\turing-sdk" `
     --out "C:\workbuddy\device-token.txt" --push http://127.0.0.1:7863 --api-key <key>
   ```
3. 任务计划程序每 3 分钟跑一次；网关如果在另一台机器，用 `--push` 免共享文件。

### Linux + Wine（无 Windows 主机）

1. `sudo apt-get install -y --no-install-recommends wine64`。
2. 拷贝官方 Windows 版 `native/turing-sdk` 目录和 Windows 版 `node.exe`（Node 22）到
   `/opt/turing-linux/`。
3. 用 `wine64 node.exe generate.cjs ...`，**stdout/stderr 重定向到临时文件**再读
   （wineserver 可能继承管道句柄导致调用方永久卡住；systemd 写 journal 不受影响）。
4. systemd timer 示例（每 3 分钟）：
   ```ini
   # /etc/systemd/system/wb-device-token.service
   [Service]
   Type=oneshot
   ExecStart=/usr/bin/wine64 /opt/turing-linux/node.exe /opt/turing-linux/generate.cjs \
     --sdk Z:\\opt\\turing-linux\\turing-sdk --out Z:\\var\\lib\\workbuddy\\device-token.txt \
     --push http://127.0.0.1:7863 --api-key <key>
   ```
   `wb-device-token.timer`：`OnBootSec=15s`、`OnUnitActiveSec=180s`、`Unit=wb-device-token.service`。
   注意容器需要 `SYS_PTRACE` 只在使用 Frida 换设备画像的进阶方案时需要；本脚本不需要。

### Docker / NAS

挂载**目录**而不是单文件（宿主机 `mv` 原子替换会让单文件 bind mount 脱钩）：
`-v /host/turing-token:/app/turing-token:ro`，网关填容器内路径 `/app/turing-token/device-token.txt`。
宿主机更新后最多 5 秒热读到（或 `POST /panel/api/device_token/refresh` 立即刷新）。

## 2. 网关侧接入

三种方式（可叠加，按下面优先级解析）：

1. **按号推送**：`PUT /panel/api/accounts/{uid}/device_token`
2. **`upstream.device_token_file`**：普通文件，或**按号目录**（`<dir>/<uid>.txt` → `<dir>/<uid>`，
   缺号严格不回退，避免串号；登录发起阶段读 `default.txt`）
3. **全局推送**：`PUT /panel/api/device_token`
4. 账号凭证文件里的 `device_token`
5. **`upstream.device_token`** 静态全局兜底（启用按号推送且无全局推送时，未推送的 uid 不回退本项）

`upstream.device_token_file` / `device_token` / `device_token_intl` 面板保存配置即热生效，无需重启。

### 面板推送 API（Bearer 面板 `api_key`）

```bash
# 全局推送（ttl_seconds 可选 0..86400，0 = 不设硬过期）
curl -fsS -X PUT "http://127.0.0.1:7863/panel/api/device_token" \
  -H "Authorization: Bearer <key>" -H "Content-Type: application/json" \
  -d '{"token":"v3:...","ttl_seconds":600}'

# 按号推送（多号各自独立令牌，推荐）
curl -fsS -X PUT "http://127.0.0.1:7863/panel/api/accounts/<uid>/device_token" \
  -H "Authorization: Bearer <key>" -H "Content-Type: application/json" \
  -d '{"token":"v3:..."}'

# 脱敏状态（只有前缀/长度/来源/过期，不回显正文）
curl -fsS "http://127.0.0.1:7863/panel/api/device_token" -H "Authorization: Bearer <key>"

# 立即重读文件并淘汰过期推送
curl -fsS -X POST "http://127.0.0.1:7863/panel/api/device_token/refresh" -H "Authorization: Bearer <key>"

# 清除全局 / 清除某号 / 清除全部
curl -fsS -X DELETE "http://127.0.0.1:7863/panel/api/device_token" -H "Authorization: Bearer <key>"
curl -fsS -X DELETE "http://127.0.0.1:7863/panel/api/accounts/<uid>/device_token" -H "Authorization: Bearer <key>"
curl -fsS -X DELETE "http://127.0.0.1:7863/panel/api/device_token?all=1" -H "Authorization: Bearer <key>"
```

推送令牌只驻留内存、不落盘；删除账号会自动清理该号推送。最多 2048 个按号条目。

### 国际版开关

`upstream.device_token_intl`（默认 `false`）只让 CN 账号（以及 CN 登录站点）携带该头；
国际版共用同一设备令牌会让多个号被关联。需要时设为 `true` 或环境变量 `WB2A_DEVICE_TOKEN_INTL=1`。

### 关键一步：重新登录 CN 号

已经创建/已被吊销的旧会话，事后补令牌不会恢复。确认文件或推送已就绪后，对 CN 号重新
OAuth 扫码登录一次；登录 `auth/state`、`auth/token` 会带上令牌并把该值写进账号文件。
（登录只读 `CODEBUDDY_LOGIN_DEVICE_TOKEN(_FILE)` 与全局/默认来源，不读按号推送。）

## 3. 多号隔离提醒

- 全局单文件/全局推送 = 所有 CN 号共用同一台设备令牌，上游会把这些号关联成同一设备。
  多号建议用**按号目录**或**按号推送**。
- 但同一台机器跑同一套官方 SDK 只能生成同一设备的令牌；要让每个号有不同设备画像，
  需要不同机器，或用社区更重的方案（`ithtelab/workbuddy-manager` 的 Frida 替换设备画像，
  需 Windows / Wine + 官方 DLL）。本仓不打包这类运行时。
- 社区参考：`niyouqianma/workbuddy2api-hub`（MIT，`docs/DEVICE-TOKEN.md`）、
  `yreidev/workbuddy2api-panel`（AGPL，`docs/device-token.md`）、
  `cv-superding/WorkBuddy-Switch2api`（MIT，`device_token.rs`，实测令牌长度）。
