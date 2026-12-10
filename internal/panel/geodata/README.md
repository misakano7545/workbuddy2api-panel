# 请求日志 IP 归属地数据

使用 `ip2region_v4.xdb` 为面板请求事件补充离线 IPv4 归属地，不向外部服务发送客户端 IP。

数据原样复制自相邻仓库 `codex2api/admin/geodata/ip2region_v4.xdb`，
其来源为 `kiro2cc-proxy/assets/ip2region_v4.xdb`；上游项目为
https://github.com/lionsoul2014/ip2region 。

- 数据大小：11,114,380 字节。
- 数据 SHA-256：`6307a9696f5711f84bcb8b25f07894de68a64a0ed4a1cc7e990562dd3084f210`。
- 数据格式：XDB v3、IPv4、向量索引、4 字节指针。
- 记录字段：`国家|省份|城市|运营商|国家代码`。
- 展示格式：`国家·城市`；缺城市时仅显示国家。
- 隐藏情况：未知、`Reserved`、私网、环回、链路本地、无效地址及 IPv6（含 IPv4-mapped IPv6）。

数据通过 `go:embed` 编入程序，不自动下载或更新；归属地只附加在日志接口响应中，不写回 JSONL。

保留上游完整许可于 `ip2region.LICENSE`。六个平台 ZIP 包附带该许可与本说明；
Docker 镜像将两者放在 `/usr/share/licenses/ip2region/`。
单独分发包含此数据库的可执行文件时，也应随附许可与来源说明。
