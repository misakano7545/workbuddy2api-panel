# 请求日志 IP 归属地数据

使用 `ip2region_v4.xdb` 为面板请求事件补充离线 IPv4 归属地，不向外部服务发送客户端 IP。

在「配置 → 日志 → 离线 IP 归属地」点击「下载并启用」，无需再保存配置。
留空使用 [ip2region 官方源](https://raw.githubusercontent.com/lionsoul2014/ip2region/master/data/ip2region_v4.xdb)；
自定义地址仅本次使用，须为可信的公网 HTTPS 直链，不经代理、不跟随跳转，限 64 MiB、3 分钟。

- 数据格式：ip2region IPv4 XDB，向量索引、4 字节指针。
- 记录字段：`国家|省份|城市|运营商|国家代码`。
- 展示格式：`国家·城市`；缺城市时仅显示国家。
- 隐藏情况：未知、`Reserved`、私网、环回、链路本地、无效地址及 IPv6（含 IPv4-mapped IPv6）。

程序不内嵌数据，也不自动下载或更新。数据保存在 `state_file` 同目录下的
`geodata/ip2region_v4.xdb`，重启直接读取。更新失败沿用旧库，移除后只显示原始 IP。
归属地在读取请求记录时计算，已有记录也生效，不写回 JSONL。

保留上游完整许可于 `ip2region.LICENSE`。六个平台 ZIP 包附带该许可与本说明；
Docker 镜像将两者放在 `/usr/share/licenses/ip2region/`。
