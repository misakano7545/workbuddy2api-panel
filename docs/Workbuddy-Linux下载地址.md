# WorkBuddy Linux 安装包下载地址

官方不挂 Linux 直链（历史版本页、官网下载页都没有），只能从各站点的更新接口取，或按构建号套 CDN 路径。以下均为 2026-12-28 实测。

## 国内版（workbuddy.cn）

更新接口（平台名只认这三个，`version` 传任意旧值都回最新）：

```
https://www.workbuddy.cn/v2/update?platform=workbuddy-linux-x64-deb&version=1.0.0&x-machine-id=default
```

返回（当前最新）：

| 字段 | 值 |
| --- | --- |
| version | `5.11.8.45417984` |
| url | `https://download.codebuddy.cn/workbuddy/saas/linux-x64-deb/WorkBuddy-linux-x64-deb-5.11.8.45417984-2cb2a2cb.deb` |
| sha256hash | `916d1a8e08f33b0b6376d6fe99d30fe3e15ba680a03f7ebe50237ee8d7576a22` |

- 大小 450,449,560 B；`Package: workbuddy`，装到 `/opt/WorkBuddy`，`endpoint https://www.workbuddy.cn`，CLI `@genie/agent-cli 2.176.0`。
- 其余同版本平台：`workbuddy-linux-arm64-deb`（sha256 `1981b6665fcc1d1a356c438c54236c1d0e4559b40f5430da48da166e74113e3a`）、`workbuddy-linux-x64-rpm`；`workbuddy-linux-x64-appimage` 报 `no upgrade config`。

```bash
curl -L -o WorkBuddy-linux-x64-deb-5.11.8.45417984-cn.deb \
  "https://download.codebuddy.cn/workbuddy/saas/linux-x64-deb/WorkBuddy-linux-x64-deb-5.11.8.45417984-2cb2a2cb.deb"
```

## 国际版（workbuddy.ai）

更新接口回的版本滞后且 URL 已失效（永远 5.5.2.37849279，`download.workbuddystatic-intl.com/.../linux-x64-deb/` 上对象 404，`sha256hash` 为空）：

```
https://www.workbuddy.ai/v2/update?platform=workbuddy-linux-x64-deb&version=1.0.0&x-machine-id=default
  → 5.5.2.37849279  https://download.workbuddystatic-intl.com/workbuddy/saas/linux-x64-deb/WorkBuddy-linux-x64-deb-5.5.2.37849279-910352f0.deb  （404）
```

真实对象在 `download.codebuddy.ai`，目录和文件名都去掉 `-deb`/`-rpm` 后缀；`<version>-<build hash>` 用同一构建的 macOS / Windows 更新接口标识（同一次构建共用 hash）：

```
https://www.workbuddy.ai/v2/update?platform=workbuddy-darwin-arm64&version=1.0.0&x-machine-id=default
  → 5.13.4.47406245 …WorkBuddy-darwin-arm64-5.13.4.47406245-82cc282b.zip
```

套出来的直链（下载前先 HEAD 验证 200）：

| 平台 | 直链 | 大小 |
| --- | --- | --- |
| linux-x64 deb | `https://download.codebuddy.ai/workbuddy/saas/linux-x64/WorkBuddy-linux-x64-5.13.4.47406245-82cc282b.deb` | 440,387,680 B |
| linux-arm64 deb | `https://download.codebuddy.ai/workbuddy/saas/linux-arm64/WorkBuddy-linux-arm64-5.13.4.47406245-82cc282b.deb` | 409,143,872 B |
| linux-x64 rpm | `https://download.codebuddy.ai/workbuddy/saas/linux-x64/WorkBuddy-linux-x64-5.13.4.47406245-82cc282b.rpm` | 394,352,904 B |

- 国际版不发布 sha256；`WorkBuddy-linux-x64-5.13.4.47406245-82cc282b.deb` 实测 sha256 `21eca9a1a2a0cc08b8f32907faf4465f5a44be2c35c242cdcd3aa661cc2920e2`（本机下载后计算）。
- `Package: workbuddyai`，装到 `/opt/WorkBuddy AI`，`isOversea: true`，`endpoint https://www.workbuddy.ai`，CLI `@genie/agent-cli 2.185.0`（比国内版 Linux 5.11.8 还新）。
- 该 CDN 直连慢且会断流，用 `aria2c -x16 -s16 -k1M --continue=true` 分片续传。

```bash
aria2c -x16 -s16 -k1M --continue=true \
  -o WorkBuddy-linux-x64-5.13.4.47406245-82cc282b-global.deb \
  "https://download.codebuddy.ai/workbuddy/saas/linux-x64/WorkBuddy-linux-x64-5.13.4.47406245-82cc282b.deb"
```

## 说明

- 方法来源：国际版 CDN 路径修正来自社区项目 `zhumingzu/workbuddy-ai-linux`（非官方；仓库不托管二进制）。
- 官方 Linux 包都带 `resources/app.asar.unpacked/native/turing-sdk/index.cjs`，但只在 darwin/win32 加载原生模块，Linux 上 `binding=null`，官方客户端会发 `X-Device-Token-Error` 而不发 `X-Device-Token`。
- 这些包没有在本机安装或运行过，请求头层面只按社区抓包（`cv-superding/WorkBuddy-Switch2api#18`，国内版 5.11.8）对齐过。
