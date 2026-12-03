# DoH 外网监控

管理员入口：`/admin/doh-monitor`。页面每分钟更新，提供最新 TCP、TLS、DoH 首包、总耗时，以及 1/6/24 小时趋势和近期失败/缺测。过 10 分钟没有新数据会显示过期。DoH 首包包含网络往返与服务端处理，不等于 DNS 服务端内部耗时。

采集仍由独立外网节点负责。把 `deploy/doh_monitor_publish.py` 放到采集节点，探测结束后从 `probe-YYYY-MM-DD.jsonl` 发布最近 24 小时的数据。脚本只上报时间、节点标签、状态和耗时，不上报租户地址、DNS 包、节点 IP 或详细错误。访问看板只需原有管理员权限；采集密钥仅能写入快照。

在 `aegis-apid` 的私有环境文件设定 `AEGIS_DOH_MONITOR_KEY`，使用至少 40 个字符的随机密钥，并在采集端使用权限 0600 的密钥文件。重启 apid 加载环境；不需要重启 dnsd。上报必须直连 apid 的 HTTPS 管理端口（证书作正常验证）。可用 `--origin` 指定源站 IPv4 同时保留 HTTPS 主机名。未配置密钥时上报关闭，页面显示未配置。

```sh
python3 /path/to/doh_monitor_publish.py \
  --data-dir /path/to/probe-history \
  --url https://dns.example.com:8443/api/v1/monitor/doh \
  --key-file /path/to/monitor.key
```

同一轮重试是幂等的，较旧的快照不能覆盖更新的结果。后台只展示采集历史，不请求探测节点或重启任何服务；采集告警继续由原有调度器处理。