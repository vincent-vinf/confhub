# 多日长稳测试（WebSocket）

使用 `tests/load/run.py --soak`，在独立 Compose 项目、环回端口和独立 PostgreSQL 命名卷中，跑单个多日负载点。使用真实 Go SDK，每个常驻客户端一个 WebSocket 和一份订阅。短连接会话另用标签，不计入常驻客户端数。不针对已有生产实例，也不模拟 NATS SDK 的轮询负载。

```bash
# 建议先做同连接规模的短跑
python3 tests/load/run.py --soak --scenarios mixed --connections 2000 \
  --mixed-get-rate 5 --duration 90 --warmup 10 --sample-interval 5 \
  --require-all-pass --report-dir test-results/soak-smoke

# 72 小时连续测量。可增加 --image 指定事先构建并验证的本地 ConfHub 镜像。
python3 tests/load/run.py --soak --scenarios mixed --connections 2000 \
  --mixed-get-rate 5 --duration 259200 --warmup 30 --sample-interval 30 \
  --soak-seed 20261208 --soak-publish-rate 1 --soak-rollback-every 8 \
  --soak-churn 8 --require-all-pass --report-dir test-results/soak-72h
```

在远端应由有 Docker 权限的非 root 测试用户运行，使用能在 SSH 断开后继续运行的 systemd transient service。建议 `LimitNOFILE=65536`，服务终止超时至少 120 秒，运行上限比测量时长长。启动后用 `systemctl status <unit>`、`journalctl -u <unit>` 和下述 JSONL 查看进展。手动停止用 `systemctl stop <unit>`；不要删除报告目录，或操作与本次 `environment.json` 不同的 Compose 项目。

## 业务流量

- 常驻客户端均匀订阅 10 份配置，约 10% 携带灰度标签。读写并非均匀：60% 的目标选择集中到两个热点配置，剩余请求可落在任意配置上，计划发起时间带有可复现的抖动。
- 约 20% 的写操作修改 beta，其余走主版本发布。符合条件的主版本写操作按 `1/N` 概率调用真实 `/rollback` 接口，复制上一个保留主版本。回滚生成新版本，推送按配置和新版本关联并验证正文，不把相同的旧正文误认为新通知。
- 写入无响应、结果不确定或返回 HTTP 409 时，压测器先读回配置核对版本和内容。读回失败则暂停该配置的写入；结果不确定且仍读到旧版本时，会保留待确认状态，观察最多一个 HTTP 超时周期内是否提交。不会自动重放原发布或回滚；测量结束时仍未完成读回的配置不能判定为已收敛。
- 拉取混合普通和灰度读，并保留少量固定配置的基准读。独立短会话周期随机进出、轮换实例和配置；这测试客户端开关会话，不模拟强制杀节点或主机故障。随机种子固定 workload 选择，不保证服务并发交错完全一致。

## 数据与判定

| 文件 | 数据 |
| --- | --- |
| `environment.json` | 镜像 ID、环境及随机种子、资源上限、测试项目 |
| `<测量点>/clients.jsonl` | UTC 时间戳、常驻 SDK 初始成功数、按标签查询的当前在线数、读/写量、通知、回滚、短会话及 Go 堆/GC |
| `<测量点>/resources.jsonl` | 实例/数据库/生成器 CPU、内存、容器重启/OOM、宿主机负载与剩余空间 |
| `<测量点>/load.json` / `summary.json` | 完成或中断后的最终阈值和清理结果 |

`clients.jsonl` 和 `load.json` 的 `publication_recovery` 记录成功刷新状态（`refreshed`）、按唯一正文确认提交（`confirmed_committed`）、读到匹配的回滚结果（`matched_rollbacks`）、读回失败（`read_errors`）和因读回未完成而未发送的写入（`skipped_writes`）。匹配的回滚不能证明由本次调用提交，故只刷新状态，不归入已确认提交或通知覆盖率。即使确认写入已提交，原始请求错误仍计入写入错误率。

初始订阅数不是在线数；后者来自按页查询的 TTL 在线记录。如果查询失败，样本记录错误，不将其当作 0。延迟用固定空间直方图估算；推送在 30 秒内关联，迟到视为窗口缺失。长稳模式使用 GET/写/通知 P99 预算 1s/3s/5s 和 1% 错误或漏推预算，并检查异常快照、最终收敛和资源重启。报告目录所在文件系统少于 5 GiB 可用空间会触发停止；Docker 日志轮转。在线普查额外要求至少 95% 的测量样本查询成功，且至少 99% 的成功样本达到计划连接数的 99%。短跑通过不代表 72 小时通过，只有整个测量结束、已检查 `summary.json` 才能给出最终结论。

## Prometheus（可选）

宿主机用 Node Exporter 记录 CPU、内存、文件系统和网络；不需要启动具有宿主机特权的 cAdvisor。实例和数据库的容器数据由运行器从本机 Docker API 记录。可用 `tests/load/soak_exporter.py` 把 JSONL 的最新样本加入 Prometheus。采集、存储及报告彼此独立，重启采集端不应重启负载；JSONL 仍是原始证据。

建议 Node Exporter、JSONL exporter 和 Prometheus 全部仅监听 `127.0.0.1`，按 30 秒抓取，Prometheus 数据保留 10 天并限制磁盘用量。远程查看时通过 SSH 端口转发访问 Prometheus 的 `/graph` 和 `/targets`，不要开放监控端口。检查 `up` 和 `confhub_soak_sample_age_seconds`，避免把过期的在线数当作当前状态。

| 查询 | 含义 |
| --- | --- |
| `confhub_soak_online_clients` | 当前普查到的常驻订阅数 |
| `confhub_soak_notification_p99_seconds{scope="all"}` | 累计下发到 SDK 回调延迟 P99（秒） |
| `confhub_soak_rollback_success_total` | 成功回滚次数 |
| `rate(confhub_soak_container_cpu_usage_seconds_total[5m])` | 各容器消耗的 CPU 核数 |
| `confhub_soak_container_working_set_bytes` | 各容器工作集；用此项看 PostgreSQL 内存 |
| `node_memory_MemAvailable_bytes` | 宿主机可用内存 |
