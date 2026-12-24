# ADR-0017：性能基准与单实例高吞吐优化

- **状态**：已采纳
- **日期**：2026-12-24

## 决策

保持单二进制、单实例、SQLite（ADR-0005）与 `synchronous(FULL)` 掉电安全语义不变，先建立统一压测基准，再按瓶颈逐项优化存储、防重放与出站投递/提交吞吐：

### 1. 压测基准入口（`make bench`）

- 复用端到端测试的多节点边车与内存参考站点启动代码，通过外部可观察的本地接口、适配接口与 S2S 端点构造 Go 基准测试，不修改生产代码路径。
- 固定覆盖三个场景并统一报告吞吐率与 `p50-ms`、`p99-ms`：
  - `BenchmarkHotRoomEndToEnd`：三节点拓扑下镜像方批量提交 → 持有方定序 → 投递至全部镜像方。
  - `BenchmarkMultiRoomFanout`：四节点、12 房间拓扑下持有方跨房间多对端扇出投递。
  - `BenchmarkInboundSignedRequests`：并发入站签名请求（RFC 9421 + 摘要 + 防重放）。
- CI 在独立工作流 `.github/workflows/benchmark.yml` 中运行并记录趋势，不作为 `CI OK` 合并门禁。

### 基线记录（优化前，linux/amd64 Docker 容器，Intel i7-10700）

| 场景 | 吞吐 | p50 延迟 | p99 延迟 |
|---|---|---|---|
| `BenchmarkHotRoomEndToEnd`（3 节点单热点房间） | 43.02 msgs/s | 185.5 ms | 514.4 ms |
| `BenchmarkMultiRoomFanout`（4 节点 12 房间扇出） | 182.9 deliveries/s（60.97 msgs/s） | 112.8 ms | 235.1 ms |
| `BenchmarkInboundSignedRequests`（并发入站签名请求） | 717.7 req/s | 17.99 ms | 75.35 ms |

### 2. 已实施的优化

1. **组提交、读写分离与语句缓存**：落盘期间到达的写入排队等待，随后合并进同一事务一次 fsync；没有并发时逐个提交，不引入等待窗口。每个写入用 `SAVEPOINT` 隔离，单个失败只回滚自己。写入走单一连接，读取走 8 个 `query_only` 连接。每个连接缓存预编译语句，免去每次执行都重新解析 SQL。
2. **内存分桶防重放**：nonce 按签名 `expires` 分桶保留在内存；拒绝 `created` 不晚于进程启动那一秒的签名，返回可重试的 `SIGNATURE_EXPIRED` 由对端重签（ADR-0002）。
3. **投递跨房间合并与有界流水线**：同一对端多个房间的到期事件合并进单次 `POST /_kizuna/v1/events/deliver`；每对端最多 4 个在途请求，同一房间最多一个。瞬态与草稿扇出最多 8 路并发。
4. **批量提交**：`POST /_kizuna/v1/submit/batch`（能力 `core.batch_submit`，由边车声明，与站点无关），不同房间并行、同房间按序，单条拒绝不影响同批其他事件；未协商的对端继续使用单条提交。提交队列改为按房间独立退避。

### 优化结果（同一台 4 核 Intel Xeon 2.10GHz 主机，优化前后各自中位数）

| 场景 | 优化前 | 优化后 | p50 延迟 |
|---|---|---|---|
| `BenchmarkHotRoomEndToEnd` | 147 msgs/s | 426 msgs/s | 61 → 26 ms |
| `BenchmarkMultiRoomFanout` | 494 deliveries/s | 1039 deliveries/s | 44 → 23 ms |
| `BenchmarkInboundSignedRequests` | 1682 req/s | 8744 req/s | 2.1 → 0.32 ms |

基准在单机回环网络上运行，合并投递与批量提交省下的往返时延在真实网络中更明显。

## 放弃的备选

- **关闭 `synchronous(FULL)` 换取吞吐**：掉电后可能出现序号复用与联邦历史分叉，违背房间归属制一致性底线。
- **引入外部数据库或消息队列**：破坏单二进制、低运维成本的部署边界（ADR-0005）。

## 影响

- 所有性能优化必须以 `make bench` 相对基线的可量化数据验收，并保留完整端到端与竞态测试通过。
